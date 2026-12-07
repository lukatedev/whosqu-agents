package engine

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const activationConfig = `channels:
  - type: fake
    account: main
routes:
  - match: default
    profile: customer
`

func startLazyEngine(t *testing.T, home config.Home, id core.TenantID) (*Engine, *fake.Channel, context.Context) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	gw := &extfake.Gateway{GenerateFn: func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model:   "fake/model",
			Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "hello"}}},
		}, nil
	}}
	e, err := New(ctx, Options{Home: home, Gateway: gw, AgentIdle: 30 * time.Millisecond,
		Tick: time.Hour, RetryDelay: 40 * time.Millisecond})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- e.Run(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	select {
	case <-e.Ready():
	case <-ctx.Done():
		t.Fatal("engine did not become ready")
	}
	return e, e.channel(channelKey{tenant: id, kind: "fake", account: "main"}).(*fake.Channel), ctx
}

func activationMessage(id string) core.InboundMessage {
	return core.InboundMessage{PlatformID: id, Channel: "fake", Account: "main",
		ChatID: "chat-1", SenderID: "customer-1", Text: "Hello", SentAt: time.Now()}
}

func waitForIdleSlot(t *testing.T, ctx context.Context, s *slot) {
	t.Helper()
	tick := time.NewTicker(time.Millisecond)
	defer tick.Stop()
	for {
		s.mu.Lock()
		idle := s.rt == nil && s.evicting == nil
		s.mu.Unlock()
		if idle {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatal("runtime was not evicted")
		case <-tick.C:
		}
	}
}

func TestLazyTenantReopensWhenMessageArrivesDuringEviction(t *testing.T) {
	home, id := setupEngineFixture(t, parityAgent, activationConfig)
	e, ch, ctx := startLazyEngine(t, home, id)
	path, err := home.TenantDB(id)
	if err != nil {
		t.Fatal(err)
	}
	// Health and readiness do not create a database for a new tenant.
	if _, err := e.TenantPauseState(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("tenant DB before first message: %v", err)
	}
	if err := ch.Deliver(ctx, activationMessage("first")); err != nil {
		t.Fatal(err)
	}
	if err := ch.Deliver(ctx, activationMessage("")); err != nil {
		t.Fatal(err)
	}

	// Hold a lease while arranging to block teardown after the pumps stop.
	rt, release, err := e.acquireRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	closing := make(chan struct{})
	unblock := make(chan struct{})
	finishEviction := sync.OnceFunc(func() { close(unblock) })
	defer finishEviction()
	releaseDB := rt.release
	rt.release = func() {
		close(closing)
		<-unblock
		releaseDB()
	}

	if _, err := ch.WaitSent(ctx, 1); err != nil {
		t.Fatal(err)
	}
	release()
	select {
	case <-closing:
	case <-ctx.Done():
		t.Fatal("runtime teardown did not start")
	}

	short, cancel := context.WithTimeout(ctx, 20*time.Millisecond)
	defer cancel()
	if err := ch.Deliver(short, activationMessage("cancelled")); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("delivery while eviction is blocked = %v", err)
	}
	delivered := make(chan error, 1)
	go func() { delivered <- ch.Deliver(ctx, activationMessage("second")) }()
	select {
	case err := <-delivered:
		t.Fatalf("message completed before eviction: %v", err)
	case <-time.After(20 * time.Millisecond):
	}
	finishEviction()
	if err := <-delivered; err != nil {
		t.Fatal(err)
	}
	sent, err := ch.WaitSent(ctx, 2)
	if err != nil || sent[0].ReplyTo != "first" || sent[1].ReplyTo != "second" {
		t.Fatalf("replies = %+v, %v", sent, err)
	}
	waitForIdleSlot(t, ctx, e.agent(id))
	if err := ch.Deliver(ctx, activationMessage("first")); err != nil {
		t.Fatal(err)
	}
	waitForIdleSlot(t, ctx, e.agent(id))
	if count := len(ch.Sent()); count != 2 {
		t.Fatalf("duplicate platform message sent a reply after eviction: %d replies", count)
	}

	reopened, rel, err := e.acquireRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if reopened == rt {
		t.Fatal("evicted runtime was reused")
	}
	if n, err := reopened.audit.Verify(ctx); err != nil || n == 0 {
		t.Fatalf("audit verified %d records: %v", n, err)
	}
}

func TestLazyTenantRecoversClaimedInboxAndRetriesOutbox(t *testing.T) {
	home, id := setupEngineFixture(t, parityAgent, activationConfig)
	st, err := store.NewLRU(t.Context(), home, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	db, rel, err := st.Tenant(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	inbox := bus.New(db)
	if _, err := inbox.Put(t.Context(), activationMessage("before-restart")); err != nil {
		rel()
		t.Fatal(err)
	}
	items, err := inbox.Claim(t.Context(), 1, time.Hour)
	rel()
	if err != nil || len(items) != 1 {
		t.Fatalf("seed claimed item: %+v, %v", items, err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	e, ch, ctx := startLazyEngine(t, home, id)
	if _, err := ch.WaitSent(ctx, 1); err != nil {
		t.Fatal(err)
	}
	waitForIdleSlot(t, ctx, e.agent(id))
	ch.FailNext(errors.New("temporary send failure"))
	if err := ch.Deliver(ctx, activationMessage("retry")); err != nil {
		t.Fatal(err)
	}
	sent, err := ch.WaitSent(ctx, 2)
	if err != nil || sent[0].ReplyTo != "before-restart" || sent[1].ReplyTo != "retry" {
		t.Fatalf("replies = %+v, %v", sent, err)
	}
}

func TestLazyTenantWakesForScheduledWorkAfterEviction(t *testing.T) {
	home, id := setupEngineFixture(t, parityAgent, activationConfig)
	e, ch, ctx := startLazyEngine(t, home, id)
	if err := ch.Deliver(ctx, activationMessage("initial")); err != nil {
		t.Fatal(err)
	}
	if _, err := ch.WaitSent(ctx, 1); err != nil {
		t.Fatal(err)
	}
	rt, release, err := e.acquireRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var conv core.ConversationID
	var contact core.PrincipalID
	if err := rt.db.QueryRowContext(ctx, "SELECT id, principal_id FROM conversations WHERE chat_id = 'chat-1'").
		Scan(&conv, &contact); err != nil {
		t.Fatal(err)
	}
	identity, err := core.NewIdentity(id, rt.tCfg.Profiles["customer"].Profile, contact,
		core.TrustUntrusted, core.OriginDirect, conv, "")
	if err != nil {
		t.Fatal(err)
	}
	jobID, err := rt.scheduler.Add(ctx, identity, scheduler.Job{Kind: scheduler.KindReminder,
		NextRun: time.Now().Add(2 * time.Second), Payload: json.RawMessage(`{"message":"Reminder"}`)})
	if err != nil {
		t.Fatal(err)
	}
	release()
	waitForIdleSlot(t, ctx, e.agent(id))
	sent, err := ch.WaitSent(ctx, 2)
	if err != nil || sent[1].Text != "Reminder" {
		t.Fatalf("job %s replies = %+v, %v", jobID, sent, err)
	}
}
