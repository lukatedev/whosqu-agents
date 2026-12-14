package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const streamAgentYAML = `name: Stream Shop
timezone: UTC
plan: starter
profiles:
  owner:
    kind: owner
    channels: [fake]
    models: [fake/test]
    tools: [needs_approval, too_trusted]
`

const streamRuntimeYAML = `channels:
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

type approvalTool struct {
	name     string
	minTrust core.Trust
}

func (a approvalTool) Def() core.ToolDef {
	return core.ToolDef{Name: a.name, Description: "test tool", Schema: []byte(`{"type":"object"}`),
		Timeout: time.Second, Effect: core.EffectExternal, MinTrust: a.minTrust, AlwaysApprove: true}
}

func (approvalTool) Call(context.Context, core.Invocation) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

func streamRuntime(t *testing.T) (*Engine, core.TenantID, *runtime, *evLog) {
	t.Helper()
	return streamRuntimeWith(t, "needs_approval")
}

func streamRuntimeWith(t *testing.T, tool string) (*Engine, core.TenantID, *runtime, *evLog) {
	t.Helper()
	home, tid := setupEngineFixture(t, streamAgentYAML, streamRuntimeYAML)
	var calls atomic.Int32
	gw := &extfake.Gateway{GenerateFn: func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		part := core.Part{Text: "done", Trust: core.TrustSystem}
		if calls.Add(1) == 1 {
			part = core.Part{ToolCall: &core.ToolCall{ID: "call-1", Name: tool, Args: []byte(`{}`)}, Trust: core.TrustSystem}
		}
		return ext.ModelResponse{Model: "fake/test", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{part}}}, nil
	}}
	e, err := New(t.Context(), Options{
		Home:             home,
		Gateway:          gw,
		ExtraTools:       []core.Tool{approvalTool{"needs_approval", core.TrustCustomer}, approvalTool{"too_trusted", core.TrustSystem}},
		ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}},
		Tick:             20 * time.Millisecond,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	log := &evLog{}
	e.Events().Subscribe(func(ev bus.Event) {
		log.mu.Lock()
		log.all = append(log.all, ev)
		log.mu.Unlock()
	})
	return e, tid, rt, log
}

func (l *evLog) of(kind string) (out []bus.Event) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.all {
		if e.Kind == kind {
			out = append(out, e)
		}
	}
	return out
}

func requireContentFree(t *testing.T, ev bus.Event, secrets ...string) {
	t.Helper()
	flat := strings.Join([]string{ev.Channel, ev.Account, ev.Conversation, ev.Reason, ev.Ref, string(ev.Identity.Principal)}, "|")
	for _, s := range secrets {
		if strings.Contains(flat, s) {
			t.Fatalf("event %+v leaks %q", ev, s)
		}
	}
}

func TestStreamEvents_InboundOncePerNewMessageAndContentFree(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	msg := core.InboundMessage{PlatformID: "p-1", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "my secret question"}
	for range 2 { // a redelivery is a duplicate, not a new transition
		if err := rt.receive(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
	}
	got := log.of(bus.MessageInbound)
	if len(got) != 1 {
		t.Fatalf("message.inbound published %d times, want 1", len(got))
	}
	if got[0].Identity.Tenant != "shop" || got[0].Channel != "fake" || got[0].Account != "main" {
		t.Fatalf("event = %+v", got[0])
	}
	requireContentFree(t, got[0], "secret", "owner-1")
}

func TestStreamEvents_OutboundPublishedOnceWhenDelivered(t *testing.T) {
	e, tid, rt, log := streamRuntime(t)
	if err := e.AlertTest(t.Context(), tid, "smoke"); err != nil {
		t.Fatal(err)
	}
	if n := len(log.of(bus.MessageOutbound)); n != 0 {
		t.Fatalf("published before delivery: %d", n)
	}
	_, _ = rt.flushOutbox(t.Context())
	_, _ = rt.flushOutbox(t.Context())
	got := log.of(bus.MessageOutbound)
	if len(got) != 1 {
		t.Fatalf("message.outbound published %d times, want 1", len(got))
	}
	if got[0].Channel != "fake" || got[0].Account != "main" {
		t.Fatalf("event = %+v", got[0])
	}
	requireContentFree(t, got[0], "owner-1", "smoke")
}

func TestStreamEvents_AgentStatusOnlyOnEffectiveTransition(t *testing.T) {
	e, tid, _, log := streamRuntime(t)
	ctx := t.Context()
	steps := []struct {
		role   string
		paused bool
		want   []string
	}{
		{"studio", true, []string{"paused"}},
		{"studio", true, []string{"paused"}},             // already paused: nothing new
		{"client", true, []string{"paused"}},             // still paused by studio: nothing new
		{"studio", false, []string{"paused", "resumed"}}, // studio resume also clears the client pause
		{"studio", false, []string{"paused", "resumed"}},
	}
	for i, st := range steps {
		if err := e.SetTenantPause(ctx, tid, st.role, st.paused); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
		var reasons []string
		for _, ev := range log.of(bus.AgentStatus) {
			reasons = append(reasons, ev.Reason)
		}
		if strings.Join(reasons, ",") != strings.Join(st.want, ",") {
			t.Fatalf("step %d: agent.status reasons = %v, want %v", i, reasons, st.want)
		}
	}
}

func TestStreamEvents_GlobalPausePublishesPerTenantOnChangeOnly(t *testing.T) {
	e, tid, _, log := streamRuntime(t)
	for range 2 {
		if err := e.SetGlobalPause(t.Context(), true); err != nil {
			t.Fatal(err)
		}
	}
	got := log.of(bus.AgentStatus)
	if len(got) != 1 || got[0].Identity.Tenant != tid || got[0].Reason != "paused" {
		t.Fatalf("events = %+v", got)
	}
	if err := e.SetGlobalPause(t.Context(), false); err != nil {
		t.Fatal(err)
	}
	if got := log.of(bus.AgentStatus); len(got) != 2 || got[1].Reason != "resumed" {
		t.Fatalf("events = %+v", got)
	}
}

func TestStreamEvents_GlobalPauseSkipsTenantsAlreadyEffectivelyPaused(t *testing.T) {
	e, tid, _, log := streamRuntime(t)
	ctx := t.Context()
	if err := e.SetTenantPause(ctx, tid, "studio", true); err != nil {
		t.Fatal(err)
	}
	for _, paused := range []bool{true, false} {
		if err := e.SetGlobalPause(ctx, paused); err != nil {
			t.Fatal(err)
		}
	}
	// Individually paused: the global switch changed nothing effective.
	if got := log.of(bus.AgentStatus); len(got) != 1 || got[0].Reason != "paused" {
		t.Fatalf("events = %+v, want only the studio pause", got)
	}
	if err := e.SetTenantPause(ctx, tid, "studio", false); err != nil {
		t.Fatal(err)
	}
	if got := log.of(bus.AgentStatus); len(got) != 2 || got[1].Reason != "resumed" {
		t.Fatalf("events = %+v", got)
	}
}

func TestStreamEvents_GlobalPauseReturnsReadError(t *testing.T) {
	e, _, _, log := streamRuntime(t)
	_ = e.store.Engine().Close()
	if err := e.SetGlobalPause(t.Context(), true); err == nil {
		t.Fatal("SetGlobalPause swallowed a database failure")
	}
	if got := log.of(bus.AgentStatus); len(got) != 0 {
		t.Fatalf("published despite failure: %+v", got)
	}
}

func TestStreamEvents_BudgetWarningOncePerTenantDayThreshold(t *testing.T) {
	_, tid, rt, log := streamRuntime(t)
	rt.budgetNotifier("2026-12-10", 80)
	rt.budgetNotifier("2026-12-10", 80)
	rt.budgetNotifier("2026-12-10", 100)
	rt.budgetNotifier("2026-12-11", 80)
	got := log.of(bus.BudgetWarning)
	if len(got) != 3 {
		t.Fatalf("budget.warning published %d times, want 3: %+v", len(got), got)
	}
	if got[0].Reason != "threshold_80" || got[0].Ref != "2026-12-10" || got[0].Identity.Tenant != tid {
		t.Fatalf("first = %+v", got[0])
	}
	if got[1].Reason != "threshold_100" || got[2].Ref != "2026-12-11" {
		t.Fatalf("events = %+v", got)
	}
}

func TestBudgetWarnings_BoundedMemory(t *testing.T) {
	var b budgetWarnings
	for i := range 6000 {
		day := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).AddDate(0, 0, i/10).Format(time.DateOnly)
		b.first(core.TenantID("t"+string(rune('a'+i%10))), day, 80+i%7)
	}
	if len(b.seen) > 5000 {
		t.Fatalf("seen map grew to %d", len(b.seen))
	}
}

func TestStreamEvents_PolicyDeniedOnlyForPolicyRefusals(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	a := policyAudit{Logger: rt.audit, rt: rt}
	id := rt.systemIdentity()
	rec := func(d core.Decision, reason string) {
		t.Helper()
		if err := a.Record(t.Context(), audit.Event{Identity: id, Stage: "pre_tool", Tool: "send_secret_tool", Decision: d, Reason: reason}); err != nil {
			t.Fatal(err)
		}
	}
	rec(core.Allow, "denied by policy: not really")
	rec(core.Deny, "the action was not approved")
	if n := len(log.of(bus.PolicyDenied)); n != 0 {
		t.Fatalf("published %d for non-policy records", n)
	}
	rec(core.Deny, "denied by policy: trust too low")
	got := log.of(bus.PolicyDenied)
	if len(got) != 1 || got[0].Reason != "tool_policy" {
		t.Fatalf("events = %+v", got)
	}
	requireContentFree(t, got[0], "trust", "send_secret_tool")
}

// approvalFixture opens a conversation and turn for the owner so an approval
// can be created the way a suspended turn would.
func approvalFixture(t *testing.T, rt *runtime) (core.Identity, string) {
	t.Helper()
	ctx := t.Context()
	msg := core.InboundMessage{PlatformID: "seed", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "hi"}
	m, err := rt.router.Route(ctx, msg)
	if err != nil {
		t.Fatal(err)
	}
	pc := rt.tCfg.Profiles[m.Profile]
	conv, err := rt.sessions.Conversation(ctx, msg, pc.Profile.ID, m.Principal)
	if err != nil {
		t.Fatal(err)
	}
	turn, err := rt.sessions.Open(ctx, conv, "inbox-seed")
	if err != nil {
		t.Fatal(err)
	}
	id, err := m.Identity(pc.Profile, conv, turn.ID)
	if err != nil {
		t.Fatal(err)
	}
	_ = session.Running
	return id, string(turn.ID)
}

func TestStreamEvents_ApprovalPendingOncePerSuspendedTurn(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	msg := core.InboundMessage{PlatformID: "ask-1", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "do the thing"}
	if err := rt.receive(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: %d %v", len(items), err)
	}
	if _, err := rt.handle(t.Context(), items[0]); err != nil {
		t.Fatal(err)
	}
	got := log.of(bus.ApprovalPending)
	if len(got) != 1 || got[0].Ref == "" || got[0].Identity.Tenant != "shop" {
		t.Fatalf("approval.pending events = %+v (all kinds %v)", got, log.kinds())
	}
	requireContentFree(t, got[0], "do the thing", "owner-1")
}

func TestStreamEvents_PolicyDeniedFromTheRealTurnLoop(t *testing.T) {
	_, _, rt, log := streamRuntimeWith(t, "too_trusted")
	msg := core.InboundMessage{PlatformID: "ask-2", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "use it"}
	if err := rt.receive(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: %d %v", len(items), err)
	}
	if _, err := rt.handle(t.Context(), items[0]); err != nil {
		t.Fatal(err)
	}
	got := log.of(bus.PolicyDenied)
	if len(got) != 1 || got[0].Reason != "tool_unavailable" || got[0].Identity.Tenant != "shop" {
		t.Fatalf("policy.denied events = %+v (all kinds %v)", got, log.kinds())
	}
	requireContentFree(t, got[0], "too_trusted", "owner-1")
}

func TestStreamEvents_ApprovalResolvedFromChatDecision(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	id, _ := approvalFixture(t, rt)
	app, err := rt.approvals.Create(t.Context(), approvalRequest(id))
	if err != nil {
		t.Fatal(err)
	}
	msg := core.InboundMessage{PlatformID: "dec-1", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "aprobar " + app.ID}
	if err := rt.receive(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 5, time.Minute)
	if err != nil || len(items) == 0 {
		t.Fatalf("claim: %d %v", len(items), err)
	}
	for _, it := range items {
		if it.Message.PlatformID != "dec-1" {
			continue
		}
		if _, err := rt.handle(t.Context(), it); err != nil {
			t.Fatal(err)
		}
	}
	got := log.of(bus.ApprovalResolved)
	if len(got) != 1 || got[0].Reason != "approved" || got[0].Ref != app.ID {
		t.Fatalf("events = %+v", got)
	}
	requireContentFree(t, got[0], "owner-1")
}

func TestOwnerExecutive_ApprovalPromptCarriesExactCommandButtons(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	msg := core.InboundMessage{PlatformID: "ask-btn", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "do the thing"}
	if err := rt.receive(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: %d %v", len(items), err)
	}
	if _, err := rt.handle(t.Context(), items[0]); err != nil {
		t.Fatal(err)
	}
	pending := log.of(bus.ApprovalPending)
	if len(pending) != 1 {
		t.Fatalf("approval.pending = %+v", pending)
	}
	code := pending[0].Ref
	var payload string
	if err := rt.db.QueryRowContext(t.Context(), `SELECT payload_json FROM outbox WHERE idempotency_key = ?`, outbox.AlertPrefix+"approval:"+code+":0").Scan(&payload); err != nil {
		t.Fatal(err)
	}
	var out core.OutboundMessage
	if err := json.Unmarshal([]byte(payload), &out); err != nil {
		t.Fatal(err)
	}
	iv := out.Interactive
	if iv == nil || iv.Kind != channels.InteractiveButtons || len(iv.Buttons) != 2 ||
		iv.Buttons[0].ID != "aprobar "+code || iv.Buttons[1].ID != "denegar "+code || !strings.Contains(out.Text, "aprobar "+code) {
		t.Fatalf("approval prompt = %+v", out)
	}
	if err := channels.ValidateInteractive(iv); err != nil {
		t.Fatal(err)
	}
}

// Cloud API flattens a button reply to "Title (id)"; the id is the command,
// and the decision still goes through the origin-bound DecideFromMessage.
func TestOwnerExecutive_ApprovalButtonReplyDecidesInDirectChatOnly(t *testing.T) {
	_, _, rt, log := streamRuntime(t)
	id, _ := approvalFixture(t, rt)
	app, err := rt.approvals.Create(t.Context(), approvalRequest(id))
	if err != nil {
		t.Fatal(err)
	}
	group := core.InboundMessage{PlatformID: "btn-g", Channel: "fake", Account: "main", ChatID: "group-1", GroupID: "group-1", SenderID: "owner-1", Text: "Aprobar (aprobar " + app.ID + ")"}
	direct := core.InboundMessage{PlatformID: "btn-1", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1", Text: "Aprobar (aprobar " + app.ID + ")"}
	for _, msg := range []core.InboundMessage{group, direct} {
		if err := rt.receive(t.Context(), msg); err != nil {
			t.Fatal(err)
		}
		items, err := rt.inbox.Claim(t.Context(), 5, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		for _, it := range items {
			if it.Message.PlatformID != msg.PlatformID {
				continue
			}
			if _, err := rt.handle(t.Context(), it); err != nil {
				t.Fatal(err)
			}
		}
		got := log.of(bus.ApprovalResolved)
		if msg.GroupID != "" && len(got) != 0 {
			t.Fatalf("group button reply decided an approval: %+v", got)
		}
		if msg.GroupID == "" && (len(got) != 1 || got[0].Reason != "approved" || got[0].Ref != app.ID) {
			t.Fatalf("events = %+v", got)
		}
	}
}

var _ = context.Background
