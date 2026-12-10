package events_test

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func ev(tenant, kind, reason string) bus.Event {
	return bus.Event{Kind: kind, Identity: core.Identity{Tenant: core.TenantID(tenant)}, Reason: reason}
}

func next(t *testing.T, s *events.Subscription) events.Event {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	e, err := s.Next(ctx)
	if err != nil {
		t.Fatalf("Next: %v", err)
	}
	return e
}

func mustSub(t *testing.T, h *events.Hub, f events.Filter, last string) *events.Subscription {
	t.Helper()
	s, err := h.Subscribe(f, last)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestHub_IDsCarryEpochAndIncrease(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{Epoch: "boot1"})
	s := mustSub(t, h, events.Filter{}, "")
	src.Publish(ev("a", bus.AgentStatus, "paused"))
	src.Publish(ev("a", bus.AgentStatus, "resumed"))
	if id := next(t, s).ID; id != "boot1-1" {
		t.Fatalf("first id = %q", id)
	}
	if id := next(t, s).ID; id != "boot1-2" {
		t.Fatalf("second id = %q", id)
	}
}

func TestHub_FilterIsolatesTenantsAndKinds(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{})
	own := mustSub(t, h, events.Filter{Tenant: "a"}, "")
	narrow := mustSub(t, h, events.Filter{Kinds: map[string]struct{}{bus.BudgetWarning: {}}}, "")
	src.Publish(ev("b", bus.MessageInbound, ""))
	src.Publish(ev("a", bus.MessageInbound, ""))
	src.Publish(ev("a", bus.BudgetWarning, "threshold_80"))
	if e := next(t, own); e.Tenant != "a" || e.Kind != bus.MessageInbound {
		t.Fatalf("own got %+v", e)
	}
	if e := next(t, own); e.Kind != bus.BudgetWarning {
		t.Fatalf("own got %+v", e)
	}
	if e := next(t, narrow); e.Kind != bus.BudgetWarning {
		t.Fatalf("narrow got %+v", e)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if e, err := own.Next(ctx); err == nil {
		t.Fatalf("own saw foreign or extra event %+v", e)
	}
}

func TestHub_ReplaysMissedEventsInOrderForOwnTenantOnly(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{Epoch: "e"})
	for i, tn := range []string{"a", "b", "a", "b", "a"} {
		src.Publish(ev(tn, bus.MessageInbound, strconv.Itoa(i)))
	}
	s := mustSub(t, h, events.Filter{Tenant: "a"}, "e-1")
	if e := next(t, s); e.ID != "e-3" {
		t.Fatalf("got %+v", e)
	}
	if e := next(t, s); e.ID != "e-5" {
		t.Fatalf("got %+v", e)
	}
	all := mustSub(t, h, events.Filter{}, "e-2")
	for _, want := range []string{"e-3", "e-4", "e-5"} {
		if e := next(t, all); e.ID != want {
			t.Fatalf("all got %q want %q", e.ID, want)
		}
	}
}

func TestHub_NoisyTenantDoesNotEvictAnotherTenantsHistory(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{Epoch: "e", TenantRing: 8})
	src.Publish(ev("quiet", bus.ApprovalPending, ""))
	for range 100 {
		src.Publish(ev("noisy", bus.MessageInbound, ""))
	}
	s := mustSub(t, h, events.Filter{Tenant: "quiet"}, "e-0")
	if e := next(t, s); e.Kind != bus.ApprovalPending || e.ID != "e-1" {
		t.Fatalf("quiet history lost: %+v", e)
	}
	noisy := mustSub(t, h, events.Filter{Tenant: "noisy"}, "e-1")
	if e := next(t, noisy); e.Kind != events.StreamReset {
		t.Fatalf("noisy tenant with evicted history got %+v, want reset", e)
	}
}

func TestHub_ResetOnForeignEpochMalformedFutureOrEvictedID(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{Epoch: "e", TenantRing: 4})
	for range 10 {
		src.Publish(ev("a", bus.MessageInbound, ""))
	}
	for _, last := range []string{"other-3", "garbage", "e-", "-3", "e-x", "e-99", "e-1"} {
		s := mustSub(t, h, events.Filter{Tenant: "a"}, last)
		e := next(t, s)
		if e.Kind != events.StreamReset || e.ID != "" {
			t.Errorf("last=%q: got %+v, want id-less stream.reset", last, e)
		}
	}
	ok := mustSub(t, h, events.Filter{Tenant: "a"}, "e-6")
	if e := next(t, ok); e.ID != "e-7" {
		t.Fatalf("resumable id got %+v", e)
	}
}

func TestHub_SlowSubscriberOverflowYieldsGapAndKeepsNewest(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{SubscriberRing: 4})
	s := mustSub(t, h, events.Filter{}, "")
	for i := range 10 {
		src.Publish(ev("a", bus.MessageInbound, strconv.Itoa(i)))
	}
	g := next(t, s)
	if g.Kind != events.StreamGap || g.Ref != "6" || g.ID != "" {
		t.Fatalf("gap = %+v", g)
	}
	for i := 6; i < 10; i++ {
		if e := next(t, s); e.Reason != strconv.Itoa(i) {
			t.Fatalf("got %+v want reason %d", e, i)
		}
	}
}

func TestHub_SlowClientDoesNotBlockPublish(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{})
	for range 4 {
		mustSub(t, h, events.Filter{}, "") // never read
	}
	done := make(chan struct{})
	go func() {
		for range 50000 {
			src.Publish(ev("a", bus.MessageInbound, ""))
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("Publish blocked behind unread subscribers")
	}
}

func TestHub_StreamCaps(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{MaxStreams: 3, MaxPerOwner: 2})
	a1 := mustSub(t, h, events.Filter{Owner: "tok-a"}, "")
	mustSub(t, h, events.Filter{Owner: "tok-a"}, "")
	if _, err := h.Subscribe(events.Filter{Owner: "tok-a"}, ""); !errors.Is(err, events.ErrTooManyOwnerStreams) {
		t.Fatalf("third stream of one token err = %v", err)
	}
	mustSub(t, h, events.Filter{Owner: "tok-b"}, "")
	if _, err := h.Subscribe(events.Filter{Owner: "tok-c"}, ""); !errors.Is(err, events.ErrTooManyStreams) {
		t.Fatalf("over global cap err = %v", err)
	}
	a1.Close()
	a1.Close() // idempotent: must not release a second slot
	if _, err := h.Subscribe(events.Filter{Owner: "tok-c"}, ""); err != nil {
		t.Fatalf("slot not released: %v", err)
	}
	if _, err := h.Subscribe(events.Filter{Owner: "tok-d"}, ""); !errors.Is(err, events.ErrTooManyStreams) {
		t.Fatalf("double Close freed an extra slot: %v", err)
	}
}

func TestHub_CloseEndsAllStreamsAndRefusesNew(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var src bus.Events
		h := events.NewHub(&src, events.Options{})
		var wg sync.WaitGroup
		errs := make(chan error, 3)
		for range 3 {
			s, err := h.Subscribe(events.Filter{}, "")
			if err != nil {
				t.Fatal(err)
			}
			wg.Go(func() {
				_, err := s.Next(context.Background())
				errs <- err
			})
		}
		synctest.Wait()
		h.Close()
		h.Close() // idempotent
		wg.Wait()
		for range 3 {
			if err := <-errs; !errors.Is(err, events.ErrClosed) {
				t.Fatalf("Next after Hub.Close = %v", err)
			}
		}
		if _, err := h.Subscribe(events.Filter{}, ""); !errors.Is(err, events.ErrClosed) {
			t.Fatalf("Subscribe after Close = %v", err)
		}
		src.Publish(ev("a", bus.AgentStatus, "")) // must be a no-op, not a panic
	})
}

func TestSubscription_NextHonoursContextAndCloseWithoutLeaks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var src bus.Events
		h := events.NewHub(&src, events.Options{})
		s, err := h.Subscribe(events.Filter{}, "")
		if err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		got := make(chan error, 1)
		go func() { _, err := s.Next(ctx); got <- err }()
		synctest.Wait()
		time.Sleep(6 * time.Second)
		if err := <-got; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Next = %v, want deadline exceeded", err)
		}
		go func() { _, err := s.Next(context.Background()); got <- err }()
		synctest.Wait()
		s.Close()
		s.Close()
		if err := <-got; !errors.Is(err, events.ErrClosed) {
			t.Fatalf("Next after Close = %v", err)
		}
		if h.Streams() != 0 {
			t.Fatalf("streams = %d", h.Streams())
		}
	})
}

func TestHub_NoGoroutineLeakAfterCloseAndHubClose(t *testing.T) {
	baseLeaks, _ := goroutineLeaks()
	var src bus.Events
	h := events.NewHub(&src, events.Options{})
	var wg sync.WaitGroup
	for i := range 8 {
		s, err := h.Subscribe(events.Filter{Owner: fmt.Sprint("t", i)}, "")
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() { _, _ = s.Next(context.Background()) })
		if i%2 == 0 {
			s.Close()
		}
	}
	src.Publish(ev("a", bus.AgentStatus, ""))
	h.Close()
	wg.Wait()
	requireNoLeaks(t, baseLeaks)
}

func TestHub_RaceConcurrentPublishSubscribeClose(t *testing.T) {
	var src bus.Events
	h := events.NewHub(&src, events.Options{SubscriberRing: 8, MaxStreams: 1000, MaxPerOwner: 1000})
	var wg sync.WaitGroup
	for i := range 4 {
		wg.Go(func() {
			for range 500 {
				src.Publish(ev(fmt.Sprint("t", i), bus.MessageInbound, ""))
			}
		})
		wg.Go(func() {
			for range 50 {
				s, err := h.Subscribe(events.Filter{Owner: "o"}, "x-1")
				if err != nil {
					return
				}
				ctx, cancel := context.WithTimeout(context.Background(), time.Millisecond)
				_, _ = s.Next(ctx)
				cancel()
				s.Close()
			}
		})
	}
	wg.Wait()
	h.Close()
	if strings.Contains(h.Epoch(), "-") {
		t.Fatal("epoch must not contain '-'")
	}
}
