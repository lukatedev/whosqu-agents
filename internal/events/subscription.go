package events

import (
	"context"
	"strconv"
	"sync"
	"time"
)

// Subscription is one consumer's bounded view of the stream.
type Subscription struct {
	hub    *Hub
	filter Filter
	max    int
	now    func() time.Time

	notify chan struct{}
	done   chan struct{}

	mu      sync.Mutex
	closed  bool
	reset   bool
	dropped int
	buf     []rec // circular, at most max entries
	head, n int
}

// push enqueues x, dropping the oldest entry when full. It never blocks.
func (s *Subscription) push(x rec) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	switch {
	case s.n < s.max:
		if len(s.buf) < s.max {
			s.buf = append(s.buf, x)
		} else {
			s.buf[(s.head+s.n)%s.max] = x
		}
		s.n++
	default:
		s.buf[s.head] = x // overwrite the oldest
		s.head = (s.head + 1) % s.max
		s.dropped++
	}
	s.mu.Unlock()
	select {
	case s.notify <- struct{}{}:
	default:
	}
}

// Next blocks until an event, a synthetic StreamReset/StreamGap, ctx
// cancellation (ctx.Err()) or closure (ErrClosed).
func (s *Subscription) Next(ctx context.Context) (Event, error) {
	for {
		s.mu.Lock()
		switch {
		case s.closed:
			s.mu.Unlock()
			return Event{}, ErrClosed
		case s.reset:
			s.reset = false
			s.mu.Unlock()
			return Event{Kind: StreamReset, Reason: "refetch", At: s.now().UTC()}, nil
		case s.dropped > 0:
			n := s.dropped
			s.dropped = 0
			s.mu.Unlock()
			return Event{Kind: StreamGap, Reason: "overflow", Ref: strconv.Itoa(n), At: s.now().UTC()}, nil
		case s.n > 0:
			x := s.buf[s.head]
			s.buf[s.head] = rec{}
			s.head = (s.head + 1) % s.max
			s.n--
			s.mu.Unlock()
			return x.ev, nil
		}
		s.mu.Unlock()
		select {
		case <-s.notify:
		case <-s.done:
			return Event{}, ErrClosed
		case <-ctx.Done():
			return Event{}, ctx.Err()
		}
	}
}

// end marks the subscription closed and wakes Next. Idempotent.
func (s *Subscription) end() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.buf, s.head, s.n = nil, 0, 0
	close(s.done)
	s.mu.Unlock()
}

// Close releases the stream's slot. It is idempotent and safe to call
// concurrently with Next and with Hub.Close.
func (s *Subscription) Close() {
	s.end()
	s.hub.remove(s)
}
