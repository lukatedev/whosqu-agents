// Package events turns the engine's in-process bus into a replayable, bounded
// event stream for admin clients. The Hub owns no goroutines: it runs on the
// publisher's goroutine and every buffer is bounded, so a slow or stuck
// consumer can neither block Publish nor grow memory.
package events

import (
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Synthetic kinds produced by the stream itself, never by the engine.
const (
	// StreamGap tells a client that Ref events were dropped because it read too slowly.
	StreamGap = "stream.gap"
	// StreamReset tells a client its Last-Event-ID cannot be honoured: refetch state.
	StreamReset = "stream.reset"
)

// Defaults; Options overrides them (tests use small values).
const (
	DefaultTenantRing     = 256
	DefaultSubscriberRing = 128
	DefaultMaxStreams     = 64
	DefaultMaxPerOwner    = 4
)

var (
	// ErrClosed is returned by a closed Hub or Subscription.
	ErrClosed = errors.New("events: closed")
	// ErrTooManyStreams reports that the global stream cap is reached.
	ErrTooManyStreams = errors.New("events: too many streams")
	// ErrTooManyOwnerStreams reports that one owner (token) holds too many streams.
	ErrTooManyOwnerStreams = errors.New("events: too many streams for this token")
)

// Event is one streamed event. It carries identifiers and short codes only.
type Event struct {
	ID           string // "<epoch>-<seq>"; empty for synthetic stream kinds
	Kind         string
	Tenant       core.TenantID
	Profile      core.ProfileID
	Channel      string
	Account      string
	Conversation string
	Reason       string
	Ref          string
	At           time.Time
}

// Filter selects events for one subscriber. The zero value matches everything.
type Filter struct {
	// Tenant restricts the stream to one tenant; empty matches every tenant.
	Tenant core.TenantID
	// Kinds is an allow-list; nil matches every kind. Synthetic stream kinds
	// are never filtered.
	Kinds map[string]struct{}
	// Owner identifies the caller for the per-owner stream cap; empty is uncapped.
	Owner string
}

func (f Filter) match(ev Event) bool {
	if f.Tenant != "" && ev.Tenant != f.Tenant {
		return false
	}
	if f.Kinds != nil {
		if _, ok := f.Kinds[ev.Kind]; !ok {
			return false
		}
	}
	return true
}

// Options tunes a Hub. Zero fields take the defaults.
type Options struct {
	Epoch          string // must not contain '-'; default derives from the boot time
	Now            func() time.Time
	TenantRing     int
	SubscriberRing int
	MaxStreams     int
	MaxPerOwner    int
}

type rec struct {
	seq uint64
	ev  Event
}

// ring is a bounded FIFO of the most recent events of one tenant.
type ring struct {
	buf     []rec
	start   int
	n       int
	evicted uint64 // seq of the newest event dropped from this ring
}

func (r *ring) push(x rec, capacity int) {
	if len(r.buf) < capacity {
		r.buf = append(r.buf, x)
		r.n++
		return
	}
	if r.n == capacity {
		r.evicted = r.buf[r.start].seq
		r.buf[r.start] = x
		r.start = (r.start + 1) % capacity
		return
	}
	r.buf[(r.start+r.n)%capacity] = x
	r.n++
}

func (r *ring) each(f func(rec)) {
	for i := range r.n {
		f(r.buf[(r.start+i)%len(r.buf)])
	}
}

// Hub fans bus events out to subscribers with ids and bounded replay.
type Hub struct {
	opts  Options
	epoch string

	mu       sync.Mutex
	closed   bool
	seq      uint64
	rings    map[core.TenantID]*ring
	subs     map[*Subscription]struct{}
	perOwner map[string]int
}

// NewHub subscribes once to src (nil is allowed for tests that call Ingest).
func NewHub(src *bus.Events, o Options) *Hub {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.TenantRing <= 0 {
		o.TenantRing = DefaultTenantRing
	}
	if o.SubscriberRing <= 0 {
		o.SubscriberRing = DefaultSubscriberRing
	}
	if o.MaxStreams <= 0 {
		o.MaxStreams = DefaultMaxStreams
	}
	if o.MaxPerOwner <= 0 {
		o.MaxPerOwner = DefaultMaxPerOwner
	}
	if o.Epoch == "" || strings.Contains(o.Epoch, "-") {
		o.Epoch = strconv.FormatInt(o.Now().UnixNano(), 36)
	}
	h := &Hub{
		opts:     o,
		epoch:    o.Epoch,
		rings:    map[core.TenantID]*ring{},
		subs:     map[*Subscription]struct{}{},
		perOwner: map[string]int{},
	}
	if src != nil {
		src.Subscribe(h.Ingest)
	}
	return h
}

// Epoch returns the boot epoch used in event ids.
func (h *Hub) Epoch() string { return h.epoch }

// Ingest records one bus event and hands it to matching subscribers. It never
// blocks: each subscriber buffer is bounded and drops its oldest entry.
func (h *Hub) Ingest(be bus.Event) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return
	}
	h.seq++
	ev := Event{
		ID:           h.epoch + "-" + strconv.FormatUint(h.seq, 10),
		Kind:         be.Kind,
		Tenant:       be.Identity.Tenant,
		Profile:      be.Identity.Profile,
		Channel:      be.Channel,
		Account:      be.Account,
		Conversation: be.Conversation,
		Reason:       be.Reason,
		Ref:          be.Ref,
		At:           h.opts.Now().UTC(),
	}
	r := h.rings[ev.Tenant]
	if r == nil {
		r = &ring{}
		h.rings[ev.Tenant] = r
	}
	x := rec{seq: h.seq, ev: ev}
	r.push(x, h.opts.TenantRing)
	for s := range h.subs {
		if s.filter.match(ev) {
			s.push(x)
		}
	}
}

// parseID splits "<epoch>-<seq>".
func parseID(id string) (epoch string, seq uint64, ok bool) {
	i := strings.LastIndexByte(id, '-')
	if i <= 0 || i == len(id)-1 {
		return "", 0, false
	}
	n, err := strconv.ParseUint(id[i+1:], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return id[:i], n, true
}

// Subscribe registers a stream. A non-empty lastID replays what the client
// missed from the per-tenant rings; when that is impossible (other epoch,
// malformed, or already evicted) the first event is StreamReset.
func (h *Hub) Subscribe(f Filter, lastID string) (*Subscription, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed {
		return nil, ErrClosed
	}
	if len(h.subs) >= h.opts.MaxStreams {
		return nil, ErrTooManyStreams
	}
	if f.Owner != "" && h.perOwner[f.Owner] >= h.opts.MaxPerOwner {
		return nil, ErrTooManyOwnerStreams
	}
	s := &Subscription{
		hub:    h,
		filter: f,
		max:    h.opts.SubscriberRing,
		notify: make(chan struct{}, 1),
		done:   make(chan struct{}),
		now:    h.opts.Now,
	}
	if lastID != "" {
		h.replay(s, lastID)
	}
	h.subs[s] = struct{}{}
	if f.Owner != "" {
		h.perOwner[f.Owner]++
	}
	return s, nil
}

// replay fills s from the rings. Caller holds h.mu.
func (h *Hub) replay(s *Subscription, lastID string) {
	epoch, last, ok := parseID(lastID)
	if !ok || epoch != h.epoch || last > h.seq {
		s.reset = true
		return
	}
	var rings []*ring
	if s.filter.Tenant != "" {
		if r := h.rings[s.filter.Tenant]; r != nil {
			rings = append(rings, r)
		}
	} else {
		for _, r := range h.rings {
			rings = append(rings, r)
		}
	}
	// An evicted event newer than the client's position was lost for good. This is
	// conservative: it ignores whether the lost event would have matched the kinds.
	var missed []rec
	for _, r := range rings {
		if r.evicted > last {
			s.reset = true
			return
		}
		r.each(func(x rec) {
			if x.seq > last && s.filter.match(x.ev) {
				missed = append(missed, x)
			}
		})
	}
	slices.SortFunc(missed, func(a, b rec) int {
		switch {
		case a.seq < b.seq:
			return -1
		case a.seq > b.seq:
			return 1
		}
		return 0
	})
	for _, x := range missed {
		s.push(x)
	}
}

// Streams returns the number of open subscriptions.
func (h *Hub) Streams() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

// Close ends every stream and refuses new ones. It is idempotent.
func (h *Hub) Close() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	subs := slices.Collect(func(yield func(*Subscription) bool) {
		for s := range h.subs {
			if !yield(s) {
				return
			}
		}
	})
	h.subs = map[*Subscription]struct{}{}
	h.perOwner = map[string]int{}
	h.rings = map[core.TenantID]*ring{}
	h.mu.Unlock()
	for _, s := range subs {
		s.end()
	}
}

func (h *Hub) remove(s *Subscription) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := h.subs[s]; !ok {
		return
	}
	delete(h.subs, s)
	if s.filter.Owner != "" {
		if h.perOwner[s.filter.Owner] <= 1 {
			delete(h.perOwner, s.filter.Owner)
		} else {
			h.perOwner[s.filter.Owner]--
		}
	}
}
