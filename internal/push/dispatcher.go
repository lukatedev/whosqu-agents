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
	dropLogEvery   = time.Minute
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
	// dropLogged is the unix-nano time of the last dropped-events log line.
	dropLogged atomic.Int64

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
	case "approval.pending", "handoff.started", "handoff.assigned", "handoff.message", "channel.degraded", "budget.warning", "payment.review", "payment.priority", "customer.priority":
	default:
		return
	}
	select {
	case d.queue <- event:
	default:
		n := d.dropped.Add(1)
		d.logDropped(n)
	}
}

// logDropped reports the running drop count at most once per dropLogEvery, so
// a saturated queue is visible without the log becoming the next flood.
func (d *Dispatcher) logDropped(total uint64) {
	if d.opts.Log == nil {
		return
	}
	now := time.Now().UnixNano()
	last := d.dropLogged.Load()
	if now-last < int64(dropLogEvery) || !d.dropLogged.CompareAndSwap(last, now) {
		return
	}
	d.opts.Log.Warn("push events dropped: queue full", "dropped_total", total)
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
		d.logFailure(ctx, "push target lookup failed", "", event, err)
		return
	}
	for _, target := range targets {
		if ctx.Err() != nil {
			return
		}
		key := deliveryKey{target.DeviceID, event.Kind, event.Agent}
		if d.claim(key) {
			if !d.deliver(ctx, target, event) {
				// A failed delivery must not suppress the next event for ten seconds.
				d.release(key)
			}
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

func (d *Dispatcher) release(key deliveryKey) {
	d.mu.Lock()
	delete(d.recent, key)
	d.mu.Unlock()
}

// deliver reports false only when delivery finally failed (not on success,
// shutdown or a retired device), so the caller can release the claim.
func (d *Dispatcher) deliver(ctx context.Context, target Target, event Event) bool {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		err := d.opts.Registry.Notify(ctx, target, event)
		if err == nil || ctx.Err() != nil {
			return true
		}
		var status *HTTPError
		if errors.As(err, &status) && (status.Status == 404 || status.Status == 410) {
			if d.opts.Gone != nil {
				d.opts.Gone(ctx, target.DeviceID)
			}
			return true
		}
		delay, retry := retryDelay(err, status, attempt)
		if !retry || attempt == maxRetries {
			d.logFailure(ctx, "push delivery failed", target.DeviceID, event, err)
			return false
		}
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return true
		case <-timer.C:
		}
	}
	return true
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

// ErrorClass reduces an error to a coarse, secret-free label: adapter and
// callback errors may carry endpoint capabilities, so the text is never logged.
func ErrorClass(err error) string {
	var status *HTTPError
	var network *networkError
	var timeout interface{ Timeout() bool }
	switch {
	case errors.As(err, &status):
		switch {
		case status.Status == 429:
			return "http_429"
		case status.Status >= 500:
			return "http_5xx"
		}
		return "http_4xx"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &timeout) && timeout.Timeout():
		return "timeout"
	case errors.As(err, &network):
		return "network"
	}
	return "other"
}

func (d *Dispatcher) logFailure(ctx context.Context, message, device string, event Event, err error) {
	if d.opts.Log != nil {
		d.opts.Log.WarnContext(ctx, message, "device", device, "kind", event.Kind, "agent", event.Agent, "class", ErrorClass(err))
	}
}
