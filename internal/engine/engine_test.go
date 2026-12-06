package engine

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type toggleInboundHook struct {
	mu       sync.Mutex
	deny     bool
	calls    int
	lastText string
}

func (h *toggleInboundHook) Name() string { return "toggle_inbound" }
func (h *toggleInboundHook) Stages() []ext.HookStage {
	return []ext.HookStage{ext.StagePreInbound}
}
func (h *toggleInboundHook) Check(_ context.Context, ev ext.Event) (ext.Verdict, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.calls++
	if ev.Inbound != nil {
		h.lastText = ev.Inbound.Text
	}
	if h.deny {
		return ext.Verdict{Decision: core.Deny, Reason: "blocked after reload"}, nil
	}
	return ext.Verdict{Decision: core.Allow}, nil
}

type captureOutboundHook struct {
	mu      sync.Mutex
	seen    []core.OutboundMessage
	denyAll bool
}

func (h *captureOutboundHook) Name() string { return "capture_outbound" }
func (h *captureOutboundHook) Stages() []ext.HookStage {
	return []ext.HookStage{ext.StagePreOutbound}
}
func (h *captureOutboundHook) Check(_ context.Context, ev ext.Event) (ext.Verdict, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if ev.Outbound != nil {
		h.seen = append(h.seen, *ev.Outbound)
	}
	if h.denyAll {
		return ext.Verdict{Decision: core.Deny, Reason: "outbound blocked"}, nil
	}
	return ext.Verdict{Decision: core.Allow}, nil
}

type spyChannel struct {
	kind    string
	account string
	mu      sync.Mutex
	sent    []core.OutboundMessage
	outIDs  []int64
}

func (c *spyChannel) Name() string    { return c.kind }
func (c *spyChannel) Account() string { return c.account }
func (c *spyChannel) Run(ctx context.Context, _ ext.Handler) error {
	<-ctx.Done()
	return nil
}
func (c *spyChannel) Send(ctx context.Context, msg core.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.sent = append(c.sent, msg)
	if id, ok := channels.OutboxID(ctx); ok {
		c.outIDs = append(c.outIDs, id)
	}
	return "plat-msg-1", nil
}
func (c *spyChannel) Fetch(context.Context, core.Attachment) (io.ReadCloser, error) {
	return nil, errors.New("unsupported")
}

type spyChannelFactory struct {
	kind   string
	built  atomic.Int32
	lastCh *spyChannel
	mu     sync.Mutex
}

func (f *spyChannelFactory) Kind() string { return f.kind }
func (f *spyChannelFactory) New(_ context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	f.built.Add(1)
	ch := &spyChannel{kind: f.kind, account: cfg.Account}
	f.mu.Lock()
	f.lastCh = ch
	f.mu.Unlock()
	return ch, nil
}

func setupEngineFixture(t *testing.T, agentYAML, runtimeYAML string) (config.Home, core.TenantID) {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	tid := core.TenantID("shop")
	if err := home.InitTenant(tid, "customer"); err != nil {
		t.Fatal(err)
	}
	dir, _ := home.TenantDir(tid)
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(agentYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if runtimeYAML != "" {
		if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(runtimeYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return home, tid
}

// Named acceptance test: Engine.Reload updates config atomically without
// dropping unchanged wa-bridge connections, and dequeued inbox items re-check
// StagePreInbound against the reloaded policy/hooks before running the model.
func TestEngine_ReloadUpdatesConfigAndReChecksPreInboundOnDequeue(t *testing.T) {
	agentYAML := `name: Initial Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    channels: [fake]
    models: [fake/test]
`
	runtimeYAML := `paused: true
channels:
  - type: fake
    account: main
  - type: wa-bridge
    account: primary
    options:
      socket: /tmp/nonexistent-wa-bridge-test.sock
      risk_acceptance: "I accept that WhatsApp may ban this number for using an unofficial client"
routes:
  - match: default
    profile: customer
`
	home, tid := setupEngineFixture(t, agentYAML, runtimeYAML)
	preHook := &toggleInboundHook{}
	outHook := &captureOutboundHook{}
	fakeGW := &extfake.Gateway{
		GenerateFn: func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
			return ext.ModelResponse{
				Model:   "fake/test",
				Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "hello", Trust: core.TrustSystem}}},
			}, nil
		},
	}
	waFactory := &spyChannelFactory{kind: "wa-bridge"}
	fakeFactory := &spyChannelFactory{kind: "fake"}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng, err := New(ctx, Options{
		Home:                  home,
		Gateway:               fakeGW,
		Hooks:                 []ext.Hook{preHook, outHook},
		ChannelFactories:      []ext.ChannelFactory{waFactory, fakeFactory},
		Tick:                  20 * time.Millisecond,
		TolerateChannelErrors: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	if waFactory.built.Load() != 1 {
		t.Fatalf("expected wa-bridge to build once at startup, got %d", waFactory.built.Load())
	}

	// 1. Enqueue an inbound message while tenant is paused (passes initial PreInbound!).
	msg := core.InboundMessage{
		PlatformID: "m-1",
		Channel:    "fake",
		Account:    "main",
		ChatID:     "chat-1",
		SenderID:   "user-1",
		Text:       "queued while paused",
		SentAt:     time.Now().UTC(),
	}
	if err := eng.ReceiveDirect(ctx, tid, msg); err != nil {
		t.Fatal(err)
	}

	// Verify contacts.audit_hmac_salt was populated on contact creation!
	db, rel, err := eng.Store().Tenant(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	var saltLen int
	if err := db.QueryRowContext(ctx, `SELECT length(audit_hmac_salt) FROM contacts LIMIT 1`).Scan(&saltLen); err != nil || saltLen == 0 {
		rel()
		t.Fatalf("expected non-empty audit_hmac_salt on contact creation, got len=%d err=%v", saltLen, err)
	}
	rel()

	// 2. Update agent.yaml name and unpause in runtime.yaml, then Reload!
	dir, _ := home.TenantDir(tid)
	updatedAgent := strings.Replace(agentYAML, "Initial Shop", "Reloaded Shop", 1)
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(updatedAgent), 0o600); err != nil {
		t.Fatal(err)
	}
	updatedRuntime := strings.Replace(runtimeYAML, "paused: true", "paused: false", 1)
	if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(updatedRuntime), 0o600); err != nil {
		t.Fatal(err)
	}
	// Flip PreInbound hook to DENY before dequeue!
	preHook.mu.Lock()
	preHook.deny = true
	preHook.mu.Unlock()

	if err := eng.Reload(ctx, tid); err != nil {
		t.Fatal(err)
	}

	// Config snapshot updated atomically.
	tc, _, ok := eng.TenantSnapshot(tid)
	if !ok || tc.Tenant.Name != "Reloaded Shop" {
		t.Fatalf("reload did not update tenant name: got %q ok=%v", tc.Tenant.Name, ok)
	}
	// Unchanged wa-bridge channel was PRESERVED (built count is still 1, NOT dropped/rebuilt!).
	if waFactory.built.Load() != 1 {
		t.Fatalf("reload dropped/rebuilt unchanged wa-bridge channel: built=%d want 1", waFactory.built.Load())
	}

	// 3. Dequeue and process the previously queued inbox item -> PreInbound MUST be re-checked and DENY!
	rt, relRT, err := eng.acquireRuntime(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer relRT()
	items, err := rt.inbox.Claim(ctx, 10, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("expected 1 queued inbox item, got %d err=%v", len(items), err)
	}
	retry, err := rt.handle(ctx, items[0])
	if err != nil || retry {
		t.Fatalf("handle on denied dequeue returned retry=%v err=%v", retry, err)
	}
	// Because PreInbound denied on dequeue, ZERO outbound replies were queued!
	outHook.mu.Lock()
	sentCount := len(outHook.seen)
	outHook.mu.Unlock()
	if sentCount != 0 {
		t.Fatalf("expected 0 outbound messages when PreInbound denied on dequeue, got %d", sentCount)
	}
}

func TestEngine_ReplyHookFailClosedPreOutboundOutboxIDPollAndSendOwnerFile(t *testing.T) {
	agentYAML := `name: Wiring Shop
timezone: UTC
plan: starter
profiles:
  owner:
    kind: owner
    channels: [fake, cloudapi]
    models: [fake/test]
`
	runtimeYAML := `channels:
  - type: fake
    account: main
routes:
  - match: default
    profile: owner
owners:
  - platform: fake
    id: owner-1
alerts:
  destinations:
    - channel: fake
      account: main
      chat: owner-1
`
	home, tid := setupEngineFixture(t, agentYAML, runtimeYAML)
	outHook := &captureOutboundHook{}
	replyHookErr := errors.New("policy guard failure")
	var failReply atomic.Bool
	failReply.Store(true)

	fakeGW := &extfake.Gateway{
		GenerateFn: func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
			return ext.ModelResponse{
				Model:   "fake/test",
				Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "draft reply", Trust: core.TrustSystem}}},
			}, nil
		},
	}
	spyFac := &spyChannelFactory{kind: "fake"}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	eng, err := New(ctx, Options{
		Home:             home,
		Gateway:          fakeGW,
		Hooks:            []ext.Hook{outHook},
		ChannelFactories: []ext.ChannelFactory{spyFac},
		ReplyHooks: []ReplyHook{
			func(_ context.Context, _ core.Identity, reply string) (string, error) {
				if failReply.Load() {
					return "", replyHookErr
				}
				return reply, nil
			},
		},
		Tick: 20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer eng.Close()

	rt, rel, err := eng.acquireRuntime(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	// 1. Fail-closed ReplyHook: when ReplyHook returns error, reply is NOT sent.
	msg := core.InboundMessage{
		PlatformID: "p-1",
		Channel:    "fake",
		Account:    "main",
		ChatID:     "owner-1",
		SenderID:   "owner-1",
		Text:       "hello",
		SentAt:     time.Now().UTC(),
	}
	if err := rt.receive(ctx, msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(ctx, 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim failed: %d %v", len(items), err)
	}
	_, err = rt.handle(ctx, items[0])
	if !errors.Is(err, replyHookErr) {
		t.Fatalf("expected ReplyHook error to fail closed, got %v", err)
	}
	outHook.mu.Lock()
	if len(outHook.seen) != 0 {
		t.Fatalf("ReplyHook error still queued %d messages", len(outHook.seen))
	}
	outHook.mu.Unlock()

	// 2. Internal sends (alerts) pass through PreOutbound AND outbox worker attaches channels.WithOutboxID!
	if err := eng.AlertTest(ctx, tid, "smoke"); err != nil {
		t.Fatal(err)
	}
	outHook.mu.Lock()
	if len(outHook.seen) != 1 {
		t.Fatalf("expected alert to pass through PreOutbound, got %d", len(outHook.seen))
	}
	outHook.mu.Unlock()

	rt.flushOutbox(ctx)
	spyFac.mu.Lock()
	ch := spyFac.lastCh
	spyFac.mu.Unlock()
	ch.mu.Lock()
	if len(ch.sent) != 1 || len(ch.outIDs) != 1 || ch.outIDs[0] <= 0 {
		t.Fatalf("expected outbox worker to pass WithOutboxID, sent=%d outIDs=%v", len(ch.sent), ch.outIDs)
	}
	ch.mu.Unlock()

	// 3. Poll vote hash->option mapping AND poll expiry check!
	ownerID, err := core.NewIdentity(tid, rt.tCfg.Profiles["owner"].Profile, "owner-contact", core.TrustOwner, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// Active poll: SHA-256 hash of "Ejecutar" resolves cleanly.
	if err := recordPoll(ctx, rt.db, "poll-live", pollRecord{
		Key:       approvalPollPrefix + "app1",
		Channel:   "fake",
		Account:   "main",
		ChatID:    "owner-1",
		Owner:     "owner-contact",
		Options:   []string{"Ejecutar", "Cancelar"},
		ExpiresAt: time.Now().Add(time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	hash := sha256.Sum256([]byte("Ejecutar"))
	voteMsg := core.InboundMessage{
		Channel: "fake", Account: "main", ChatID: "owner-1",
		Vote: &core.PollVote{PollMessageID: "poll-live", Selected: []string{hex.EncodeToString(hash[:])}},
	}
	key, opt, err := rt.readOwnerVote(ctx, ownerID, voteMsg)
	if err != nil || key != approvalPollPrefix+"app1" || opt != "Ejecutar" {
		t.Fatalf("active poll vote mapping failed: key=%q opt=%q err=%v", key, opt, err)
	}
	// Expired poll MUST be rejected!
	if err := recordPoll(ctx, rt.db, "poll-expired", pollRecord{
		Key:       approvalPollPrefix + "app2",
		Channel:   "fake",
		Account:   "main",
		ChatID:    "owner-1",
		Owner:     "owner-contact",
		Options:   []string{"Ejecutar", "Cancelar"},
		ExpiresAt: time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatal(err)
	}
	voteMsg.Vote.PollMessageID = "poll-expired"
	key, opt, err = rt.readOwnerVote(ctx, ownerID, voteMsg)
	if err != nil || key != "" || opt != "" {
		t.Fatalf("expired poll vote should be rejected, got key=%q opt=%q err=%v", key, opt, err)
	}

	// 4. Root-confined SendOwnerFile rejects traversal and symlinks, accepts regular PNG inside allowedRoot.
	allowedRoot := t.TempDir()
	outsideFile := filepath.Join(t.TempDir(), "secret.png")
	pngBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0, 0, 0, 0}
	_ = os.WriteFile(outsideFile, pngBytes, 0o600)
	_ = os.Symlink(outsideFile, filepath.Join(allowedRoot, "escape.png"))
	if _, err := eng.SendOwnerFile(ctx, tid, allowedRoot, "escape.png", "bad"); err == nil {
		t.Fatal("SendOwnerFile allowed symlink escape")
	}
	if _, err := eng.SendOwnerFile(ctx, tid, allowedRoot, "../secret.png", "bad"); err == nil {
		t.Fatal("SendOwnerFile allowed .. traversal")
	}
	if err := os.WriteFile(filepath.Join(allowedRoot, "ok.png"), pngBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if key, err := eng.SendOwnerFile(ctx, tid, allowedRoot, "ok.png", "safe caption"); err != nil || key == "" {
		t.Fatalf("SendOwnerFile valid PNG failed: key=%q err=%v", key, err)
	}

	// 5. CloudAPI EnqueueTemplate pre-validates and TemplateState enforces template: prefix.
	if _, err := eng.EnqueueTemplate(ctx, tid, "acct", "573001112233", "k1", core.Template{Name: "INVALID NAME!", Language: "es_CO"}); err == nil {
		t.Fatal("EnqueueTemplate accepted invalid template name")
	}
	tKey, err := eng.EnqueueTemplate(ctx, tid, "acct", "573001112233", "order_ready", core.Template{Name: "order_ready", Language: "es_CO", Parameters: []string{"123"}})
	if err != nil || !strings.HasPrefix(tKey, TemplateKeyPrefix) {
		t.Fatalf("EnqueueTemplate failed: key=%q err=%v", tKey, err)
	}
	if _, err := TemplateState(ctx, rt.db, "not-a-template-key"); err == nil {
		t.Fatal("TemplateState accepted non-template: key")
	}
	st, err := TemplateState(ctx, rt.db, tKey)
	if err != nil || st.State != "pending" {
		t.Fatalf("TemplateState failed: %+v err=%v", st, err)
	}
}
