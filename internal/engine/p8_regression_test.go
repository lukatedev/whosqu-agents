package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const p8Agent = `name: Test Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    channels: [fake]
  owner:
    kind: owner
    channels: [fake]
`

const p8Routes = `routes:
  - match: default
    profile: customer
`

func p8Runtime(t *testing.T, conf string, configure func(*Options)) (*Engine, *runtime) {
	t.Helper()
	home, id := setupEngineFixture(t, p8Agent, conf)
	opts := Options{Home: home, Offline: true}
	if configure != nil {
		configure(&opts)
	}
	e, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	rt, release, err := e.acquireRuntime(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return e, rt
}

func p8Message(text string) core.InboundMessage {
	return core.InboundMessage{Channel: "fake", Account: "main", ChatID: "customer", SenderID: "customer", PlatformID: "item-1", Text: text}
}

func TestP8ConsentFailsClosedOnReadAndSendErrors(t *testing.T) {
	hook := &captureOutboundHook{denyAll: true}
	_, rt := p8Runtime(t, p8Routes+"consent:\n  enabled: true\n  version: synthetic-v1\n", func(o *Options) {
		o.Hooks = []ext.Hook{hook}
	})
	ctx := t.Context()
	msg := p8Message("acepto")
	item := bus.Item{ID: "p8-consent", Message: msg}
	if retry, err := rt.handle(ctx, item); !retry || !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("failed acknowledgment: retry=%v error=%v", retry, err)
	}
	match, err := rt.router.Route(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	consent, err := rt.router.Consent(ctx, match.Principal)
	if err != nil || !consent.At.IsZero() {
		t.Fatalf("consent recorded despite rejected acknowledgment: %+v, %v", consent, err)
	}
	hook.denyAll = false
	if retry, err := rt.handle(ctx, item); retry || err != nil {
		t.Fatalf("consent retry failed: retry=%v error=%v", retry, err)
	}
	consent, err = rt.router.Consent(ctx, match.Principal)
	if err != nil || consent.Version != "synthetic-v1" {
		t.Fatalf("retry did not record consent: %+v, %v", consent, err)
	}
	if _, err := rt.db.ExecContext(ctx, `UPDATE contacts SET consent_at = 'invalid' WHERE id = ?`, match.Principal); err != nil {
		t.Fatal(err)
	}
	item.Message.Text = "help"
	if retry, err := rt.handle(ctx, item); !retry || err == nil {
		t.Fatalf("invalid consent read passed gate: retry=%v error=%v", retry, err)
	}
	var turns int
	if err := rt.db.QueryRowContext(ctx, "SELECT count(*) FROM turns").Scan(&turns); err != nil || turns != 0 {
		t.Fatalf("consent gate opened a turn: %d, %v", turns, err)
	}
}

func TestP8CancelledInboxWorkReleasesClaims(t *testing.T) {
	_, rt := p8Runtime(t, p8Routes, nil)
	if _, err := rt.inbox.Put(t.Context(), p8Message("hello")); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 1, time.Hour)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim = %v, %v", items, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	rt.processItem(ctx, items[0], []string{items[0].ID})
	items, err = rt.inbox.Claim(t.Context(), 1, time.Hour)
	if err != nil || len(items) != 1 || items[0].Attempts != 1 {
		t.Fatalf("cancelled work was not released: %v, %v", items, err)
	}
}

func TestP8NewRuntimeRecoversPreviouslyClaimedQueues(t *testing.T) {
	home, id := setupEngineFixture(t, p8Agent, p8Routes)
	e, err := New(t.Context(), Options{Home: home, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	db, release, err := e.Store().Tenant(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	in := bus.New(db)
	if _, err := in.Put(t.Context(), p8Message("hello")); err != nil {
		t.Fatal(err)
	}
	if items, err := in.Claim(t.Context(), 1, time.Hour); err != nil || len(items) != 1 {
		t.Fatalf("inbox claim %v: %v", items, err)
	}
	out, err := outbox.New(db, id)
	if err != nil {
		t.Fatal(err)
	}
	if err := out.Enqueue(t.Context(), core.OutboundMessage{TenantID: id, Channel: "fake", Account: "main", ChatID: "customer", Text: "hello", IdempotencyKey: "test"}); err != nil {
		t.Fatal(err)
	}
	if items, err := out.Claim(t.Context(), 1, time.Hour); err != nil || len(items) != 1 {
		t.Fatalf("outbox claim %v: %v", items, err)
	}
	rt, rel, err := e.acquireRuntime(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if items, err := rt.inbox.Claim(t.Context(), 1, time.Hour); err != nil || len(items) != 1 {
		t.Fatalf("abandoned inbox claim not recovered: %v, %v", items, err)
	}
	if items, err := rt.outbox.Claim(t.Context(), 1, time.Hour); err != nil || len(items) != 1 {
		t.Fatalf("abandoned outbox claim not recovered: %v, %v", items, err)
	}
}

type p8SelectiveHook struct{}

func (p8SelectiveHook) Name() string            { return "fixture-first-destination" }
func (p8SelectiveHook) Stages() []ext.HookStage { return []ext.HookStage{ext.StagePreOutbound} }
func (p8SelectiveHook) Check(_ context.Context, event ext.Event) (ext.Verdict, error) {
	if event.Outbound.ChatID == "denied" {
		return ext.Verdict{Decision: core.Deny, Reason: "test deny"}, nil
	}
	return ext.Verdict{Decision: core.Allow}, nil
}

func TestP8AlertContinuesAfterFirstDestinationFails(t *testing.T) {
	_, rt := p8Runtime(t, p8Routes+`alerts:
  destinations:
    - {channel: fake, account: main, chat: denied}
    - {channel: fake, account: main, chat: accepted}
`, func(o *Options) { o.Hooks = []ext.Hook{p8SelectiveHook{}} })
	if err := rt.SendAlert(t.Context(), "synthetic", "test"); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("missing first destination failure: %v", err)
	}
	items, err := rt.outbox.ClaimAlerts(t.Context(), 5, time.Minute)
	if err != nil || len(items) != 1 || items[0].Message.ChatID != "accepted" {
		t.Fatalf("later destination was skipped: %v %v", items, err)
	}
}

type p8Channel struct {
	spyChannel
	sends atomic.Int32
	run   func(context.Context, ext.Handler) error
	send  func(context.Context, core.OutboundMessage) (string, error)
}

func (c *p8Channel) Run(ctx context.Context, h ext.Handler) error { return c.run(ctx, h) }
func (c *p8Channel) Send(ctx context.Context, msg core.OutboundMessage) (string, error) {
	c.sends.Add(1)
	if c.send != nil {
		return c.send(ctx, msg)
	}
	return "fixture-platform-id", nil
}

func installP8Channel(e *Engine, rt *runtime, ch *p8Channel) {
	e.mapsMu.Lock()
	defer e.mapsMu.Unlock()
	e.chans[channelKey{rt.tenant, ch.Name(), ch.Account()}] = &liveChannel{ch: ch}
}

func TestP8OutboxSendDeadlineAndExpiredLease(t *testing.T) {
	e, rt := p8Runtime(t, p8Routes, nil)
	ch := &p8Channel{spyChannel: spyChannel{kind: "fake", account: "main"}, send: func(ctx context.Context, _ core.OutboundMessage) (string, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > outboxSendTimeout {
			t.Fatalf("send not bounded: %v, %v", deadline, ok)
		}
		<-ctx.Done()
		return "", ctx.Err()
	}}
	installP8Channel(e, rt, ch)
	item := outbox.Item{ID: 123, Message: core.OutboundMessage{TenantID: rt.tenant, Channel: "fake", Account: "main"}}
	rt.deliverOutboxItem(t.Context(), item, time.Now().Add(-time.Second), false)
	if ch.sends.Load() != 0 {
		t.Fatal("stale lease sent")
	}
	rt.deliverOutboxItem(t.Context(), item, time.Now().Add(5100*time.Millisecond), false)
	if ch.sends.Load() != 1 {
		t.Fatal("active lease did not send")
	}
}

func TestP8ReloadRebuildsBridgeWhenGuardDependenciesChange(t *testing.T) {
	const runtime = `channels:
  - {type: wa-bridge, account: main}
alerts:
  destinations:
    - {channel: wa-bridge, account: main, chat: old}
consent:
  version: v1
`
	home, id := setupEngineFixture(t, p8Agent, runtime)
	factory := &spyChannelFactory{kind: "wa-bridge"}
	e, err := New(t.Context(), Options{Home: home, ChannelFactories: []ext.ChannelFactory{factory}})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	dir, _ := home.TenantDir(id)
	for _, update := range []string{
		runtime + "\n",
		"channels:\n  - {type: wa-bridge, account: main}\nalerts:\n  destinations:\n    - {channel: wa-bridge, account: main, chat: new}\nconsent:\n  version: v1\n",
		"channels:\n  - {type: wa-bridge, account: main}\nalerts:\n  destinations:\n    - {channel: wa-bridge, account: main, chat: new}\nconsent:\n  version: v2\n",
	} {
		if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(update), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := e.Reload(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	if n := factory.built.Load(); n != 3 {
		t.Fatalf("bridge rebuilt %d times, want exactly 3 builds", n)
	}
}

func TestP8ReceiverRestartsAfterCleanExit(t *testing.T) {
	e, rt := p8Runtime(t, p8Routes, nil)
	started := make(chan struct{}, 2)
	var calls atomic.Int32
	ch := &p8Channel{spyChannel: spyChannel{kind: "fake", account: "main"}, run: func(ctx context.Context, _ ext.Handler) error {
		started <- struct{}{}
		if calls.Add(1) == 1 {
			return nil
		}
		<-ctx.Done()
		return ctx.Err()
	}}
	lc := &liveChannel{ch: ch}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	e.startChannelReceiver(ctx, rt.tenant, lc)
	defer stopLiveChannel(lc)
	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Fatal("receiver did not restart")
		}
	}
	e.statusMu.Lock()
	errString := e.chanErr[channelKey{rt.tenant, "fake", "main"}]
	e.statusMu.Unlock()
	if errString != "" {
		t.Fatalf("receiver error still set: %s", errString)
	}
}

func TestP8RetentionRunsOnMaintenanceStart(t *testing.T) {
	_, rt := p8Runtime(t, p8Routes, nil)
	if _, err := rt.db.ExecContext(t.Context(), `INSERT INTO audit_log(at,stage,decision) VALUES(1,'test','allow')`); err != nil {
		t.Fatal(err)
	}
	rt.wg.Go(rt.maintenanceLoop)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var n int
		if err := rt.db.QueryRowContext(t.Context(), `SELECT count(*) FROM audit_log WHERE stage='test'`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("old audit row remained after startup")
}

func TestP8ReminderRejectsCorruptOrOrphanedJobs(t *testing.T) {
	_, rt := p8Runtime(t, p8Routes, nil)
	for _, payload := range []string{"{", `{"message":""}`, `{"message":"test"}`} {
		err := rt.runReminderJob(t.Context(), core.Identity{Conversation: "missing", Profile: "owner"}, scheduler.Job{Payload: []byte(payload)})
		if !errors.Is(err, scheduler.ErrPermanent) {
			t.Fatalf("reminder %q error = %v", payload, err)
		}
	}
}

func TestP8MissingApprovalMarksWaitingTurnFailed(t *testing.T) {
	_, rt := p8Runtime(t, p8Routes, nil)
	ctx := t.Context()
	conv, err := rt.sessions.Conversation(ctx, p8Message("hello"), "customer", "fixture-user")
	if err != nil {
		t.Fatal(err)
	}
	turn, err := rt.sessions.OpenScheduled(ctx, conv)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.sessions.SetState(ctx, turn.ID, session.WaitingApproval, "missing"); err != nil {
		t.Fatal(err)
	}
	if err := rt.resumeWaiting(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := rt.db.QueryRowContext(ctx, `SELECT state FROM turns WHERE id=?`, turn.ID).Scan(&state); err != nil || state != string(session.Failed) {
		t.Fatalf("unresumable turn state=%s err=%v", state, err)
	}
}

func TestP8PollBindingRetriesWithoutResending(t *testing.T) {
	e, rt := p8Runtime(t, p8Routes, nil)
	ch := &p8Channel{spyChannel: spyChannel{kind: "fake", account: "main"}}
	installP8Channel(e, rt, ch)
	key := "fixture-poll"
	msg := core.OutboundMessage{TenantID: rt.tenant, Channel: "fake", Account: "main", ChatID: "owner", Text: "question",
		IdempotencyKey: key, Poll: &core.Poll{Question: "question", Options: []string{"yes", "no"}, SelectableMax: 1}}
	ctx := t.Context()
	if err := rt.outbox.Enqueue(ctx, msg); err != nil {
		t.Fatal(err)
	}
	rt.flushOutbox(ctx)
	var state string
	if err := rt.db.QueryRowContext(ctx, `SELECT state FROM outbox WHERE idempotency_key=?`, key).Scan(&state); err != nil || state != "pending" {
		t.Fatalf("poll marked delivered before binding, state=%s err=%v", state, err)
	}
	if err := recordPoll(ctx, rt.db, key, pollRecord{Key: key, Channel: "fake", Account: "main", ChatID: "owner", Options: []string{"yes", "no"}}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.db.ExecContext(ctx, `UPDATE outbox SET next_attempt_at=0 WHERE idempotency_key=?`, key); err != nil {
		t.Fatal(err)
	}
	rt.flushOutbox(ctx)
	if err := rt.db.QueryRowContext(ctx, `SELECT state FROM outbox WHERE idempotency_key=?`, key).Scan(&state); err != nil || state != "sent" {
		t.Fatalf("poll retry did not complete, state=%s err=%v", state, err)
	}
	rec, err := loadPoll(ctx, rt.db, "fixture-platform-id")
	if err != nil || rec == nil || rec.Key != key || ch.sends.Load() != 1 {
		t.Fatalf("binding retry record=%+v, sends=%d err=%v", rec, ch.sends.Load(), err)
	}
}
