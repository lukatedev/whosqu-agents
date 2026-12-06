package limits

import (
	"container/list"
	"context"
	"errors"
	"sync"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var ErrBusy = errors.New("model concurrency queue is full")

type waiter struct {
	ready   chan struct{}
	queue   *list.List
	element *list.Element
}

type tenantQueue struct {
	id       core.TenantID
	active   int
	priority list.List
	regular  list.List
	rotation *list.Element
}

func (q *tenantQueue) waiting() int { return q.priority.Len() + q.regular.Len() }

type Fair struct {
	mu                  sync.Mutex
	slots, share        int
	maxWait, tenantWait int
	active, waiting     int
	tenants             map[core.TenantID]*tenantQueue
	rotation            list.List
}

func NewFair(slots, maxWait, tenantWait int) *Fair {
	slots = max(1, slots)
	maxWait = max(0, maxWait)
	tenantWait = min(max(0, tenantWait), (maxWait+1)/2)
	return &Fair{slots: slots, share: slots/2 + slots%2, maxWait: maxWait, tenantWait: tenantWait, tenants: make(map[core.TenantID]*tenantQueue)}
}

func (f *Fair) Acquire(ctx context.Context, id core.Identity) (func(), error) {
	if !id.Valid() {
		return nil, core.ErrInvalidIdentity
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	q := f.tenants[id.Tenant]
	if q == nil {
		q = &tenantQueue{id: id.Tenant}
	}
	if f.active < f.slots && q.active < f.share && q.waiting() == 0 {
		f.tenants[id.Tenant] = q
		q.active++
		f.active++
		f.mu.Unlock()
		return f.release(q), nil
	}
	if q.waiting() >= f.tenantWait || f.waiting >= f.maxWait {
		f.mu.Unlock()
		return nil, ErrBusy
	}
	f.tenants[id.Tenant] = q
	w := &waiter{ready: make(chan struct{}), queue: &q.regular}
	if id.EffectiveTrust() >= core.TrustStaff {
		w.queue = &q.priority
	}
	w.element = w.queue.PushBack(w)
	f.waiting++
	if q.active < f.share && q.rotation == nil {
		q.rotation = f.rotation.PushBack(q)
	}
	f.mu.Unlock()

	select {
	case <-w.ready:
		return f.release(q), nil
	case <-ctx.Done():
		f.mu.Lock()
		if w.element != nil {
			f.remove(q, w)
		} else {
			q.active--
			f.active--
		}
		f.advance(q)
		f.mu.Unlock()
		return nil, ctx.Err()
	}
}

func (f *Fair) remove(q *tenantQueue, w *waiter) {
	w.queue.Remove(w.element)
	w.element = nil
	f.waiting--
	if q.waiting() == 0 && q.rotation != nil {
		f.rotation.Remove(q.rotation)
		q.rotation = nil
	}
}

func (f *Fair) advance(q *tenantQueue) {
	if q.waiting() > 0 && q.active < f.share && q.rotation == nil {
		q.rotation = f.rotation.PushBack(q)
	}
	if q.waiting() == 0 && q.active == 0 {
		delete(f.tenants, q.id)
	}
	for f.active < f.slots && f.rotation.Len() > 0 {
		next := f.rotation.Front()
		tenant := next.Value.(*tenantQueue)
		f.rotation.Remove(next)
		tenant.rotation = nil
		e := tenant.priority.Front()
		if e == nil {
			e = tenant.regular.Front()
		}
		w := e.Value.(*waiter)
		f.remove(tenant, w)
		tenant.active++
		f.active++
		if tenant.active < f.share && tenant.waiting() > 0 {
			tenant.rotation = f.rotation.PushBack(tenant)
		}
		close(w.ready)
	}
}

func (f *Fair) release(q *tenantQueue) func() {
	return sync.OnceFunc(func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		q.active--
		f.active--
		f.advance(q)
	})
}
