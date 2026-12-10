package push

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math/rand/v2"
	"sync"
	"sync/atomic"
	"time"
)

const (
	coalesceWindow = 10 * time.Second
	maxRetries     = 3
)

type Options struct {
	Targets  func(context.Context, Event) ([]Target, error)
	Registry Registry
	Gone     func(context.Context, string)
	Log      *slog.Logger
	Queue    int
	Workers  int
}

type Dispatcher struct {
	opts    Options
	queue   chan Event
	dropped atomic.Uint64

	mu        sync.Mutex
	recent    map[deliveryKey]time.Time
	nextSweep time.Time
}

type deliveryKey struct {
	deviceID string
	kind     string
	agent    string
}

func New(opts Options) *Dispatcher {
	if opts.Queue <= 0 {
		opts.Queue = 256
	}
	if opts.Workers <= 0 {
		opts.Workers = 4
	}
	if opts.Registry == nil {
		opts.Registry = DefaultRegistry()
	} else {
		opts.Registry = maps.Clone(opts.Registry)
	}
	return &Dispatcher{
		opts:   opts,
		queue:  make(chan Event, opts.Queue),
		recent: make(map[deliveryKey]time.Time),
	}
}

// Enqueue accepts supported event kinds without waiting for a worker.
func (d *Dispatcher) Enqueue(event Event) {
	switch event.Kind {
	case "approval.pending", "handoff.started", "handoff.message", "channel.degraded", "budget.warning":
	default:
		return
	}
	select {
	case d.queue <- event:
	default:
		d.dropped.Add(1)
	}
}

func (d *Dispatcher) Dropped() uint64 { return d.dropped.Load() }

// Run serves the queue until cancellation. Call it once per dispatcher.
func (d *Dispatcher) Run(ctx context.Context) {
	var workers sync.WaitGroup
	for range d.opts.Workers {
		workers.Go(func() {
			for ctx.Err() == nil {
				select {
				case <-ctx.Done():
					return
				case event := <-d.queue:
					if ctx.Err() == nil {
						d.dispatch(ctx, event)
					}
				}
			}
		})
	}
	workers.Wait()
}

func (d *Dispatcher) dispatch(ctx context.Context, event Event) {
	if d.opts.Targets == nil {
		return
	}
	targets, err := d.opts.Targets(ctx, event)
	if err != nil {
		d.warn(ctx, "push target lookup failed")
		return
	}
	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		if d.claim(deliveryKey{target.DeviceID, event.Kind, event.Agent}) {
			d.deliver(ctx, target, event)
		}
	}
}

func (d *Dispatcher) claim(key deliveryKey) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	now := time.Now()
	if !now.Before(d.nextSweep) {
		for key, expires := range d.recent {
			if !now.Before(expires) {
				delete(d.recent, key)
			}
		}
		d.nextSweep = now.Add(coalesceWindow)
	}
	if now.Before(d.recent[key]) {
		return false
	}
	d.recent[key] = now.Add(coalesceWindow)
	return true
}

func (d *Dispatcher) deliver(ctx context.Context, target Target, event Event) {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := d.opts.Registry.Notify(ctx, target, event)
		if err == nil || ctx.Err() != nil {
			return
		}
		var status *HTTPError
		if errors.As(err, &status) && (status.Status == 404 || status.Status == 410) {
			if d.opts.Gone != nil {
				d.opts.Gone(ctx, target.DeviceID)
			}
			return
		}
		delay, retry := retryDelay(err, status, attempt)
		if !retry || attempt == maxRetries {
			d.warn(ctx, "push delivery failed")
			return
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
	}
}

func retryDelay(err error, status *HTTPError, attempt int) (time.Duration, bool) {
	var network *networkError
	var timeout interface{ Timeout() bool }
	if status != nil {
		if status.Status != 429 && (status.Status < 500 || status.Status >= 600) {
			return 0, false
		}
	} else if !errors.As(err, &network) && !errors.As(err, &timeout) && !errors.Is(err, context.DeadlineExceeded) {
		return 0, false
	}
	base := 250 * time.Millisecond << attempt
	delay := base + rand.N(base)
	if status != nil {
		delay = max(delay, min(status.RetryAfter, maxRetryAfter))
	}
	return delay, true
}

func (d *Dispatcher) warn(ctx context.Context, message string) {
	if d.opts.Log != nil {
		// Callback and adapter errors may include endpoint capabilities.
		d.opts.Log.WarnContext(ctx, message)
	}
}
