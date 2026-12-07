package engine

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// scriptProvider answers with the next scripted message and counts calls.
type scriptProvider struct {
	calls  *atomic.Int32
	script func(n int32) ext.ModelResponse
}

func (scriptProvider) Name() string { return "custom" }
func (p scriptProvider) Generate(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	r := p.script(p.calls.Add(1))
	r.Model = req.Models[0]
	r.Usage = core.Usage{InputTokens: 10, OutputTokens: 5}
	return r, nil
}

type scriptFactory struct{ p scriptProvider }

func (scriptFactory) Kind() string { return "custom" }
func (f scriptFactory) New(context.Context, ext.ProviderConfig) (ext.Provider, error) {
	return f.p, nil
}

func text(s string) ext.ModelResponse {
	return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: s}}}}
}

func askEngine(t *testing.T, script func(n int32) ext.ModelResponse) (*Engine, core.TenantID, *atomic.Int32) {
	t.Helper()
	agentYAML := `name: Handoff Shop
timezone: UTC
plan: development
profiles:
  customer:
    kind: public
    channels: [fake]
    models: [custom/tiny]
    tools: [escalate_human]
`
	runtimeYAML := `providers:
  custom:
    kind: custom
    secretref: CUSTOM_KEY
prices:
  custom/tiny: {input: 2, cached: 0.5, output: 10}
`
	home, tid := setupEngineFixture(t, agentYAML, runtimeYAML)
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret(tid, "CUSTOM_KEY", "synthetic-secret")
	calls := &atomic.Int32{}
	e, err := New(t.Context(), Options{Home: home, Offline: true, Secrets: resolver,
		ProviderFactories: []ext.ProviderFactory{scriptFactory{scriptProvider{calls, script}}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, tid, calls
}

func escalateCall() ext.ModelResponse {
	return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{ToolCall: &core.ToolCall{
		ID: "e1", Name: "escalate_human", Args: json.RawMessage(`{"reason":"pide una persona","summary":"quiere comprar"}`)}}}}}
}

// A customer asking for a person is handed over without an owner approval, and
// later messages are kept for the person instead of failing the conversation.
func TestAsk_EscalateHumanNeedsNoApprovalAndLaterMessagesAreHandled(t *testing.T) {
	e, tid, calls := askEngine(t, func(n int32) ext.ModelResponse {
		if n == 1 {
			return escalateCall()
		}
		return text("Una persona le escribirá por este chat.")
	})
	res, err := e.Ask(t.Context(), tid, "customer", "cliente-1", "quiero hablar con alguien")
	if err != nil {
		t.Fatalf("escalation must not fail the ask: %v", err)
	}
	if res.Status != "ok" || !res.Escalated || !strings.Contains(res.Reply, "persona") || len(res.ToolCalls) != 1 || res.ToolCalls[0] != "escalate_human" {
		t.Fatalf("escalation result: %+v", res)
	}
	before := calls.Load()
	res, err = e.Ask(t.Context(), tid, "customer", "cliente-1", "sigo aquí")
	if err != nil || res.Status != "handoff" || !res.Escalated || res.Reply != textHandoffActive {
		t.Fatalf("message during handoff: %+v err=%v", res, err)
	}
	if calls.Load() != before {
		t.Fatal("the model was called while a person holds the conversation")
	}
}

// A sender whose earlier turn still waits for the owner gets a normal holding
// reply (2xx, no model call on a transcript with an unanswered tool call).
func TestAsk_PendingApprovalIsAHoldingReplyNotAnError(t *testing.T) {
	e, tid, calls := askEngine(t, func(int32) ext.ModelResponse { return text("hola") })
	if res, err := e.Ask(t.Context(), tid, "customer", "cliente-2", "hola"); err != nil || res.Status != "ok" {
		t.Fatalf("first ask: %+v err=%v", res, err)
	}
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, err := rt.db.ExecContext(t.Context(), `UPDATE turns SET state = 'waiting_approval' WHERE conversation_id IN
		(SELECT id FROM conversations WHERE chat_id = 'cliente-2')`); err != nil {
		t.Fatal(err)
	}
	before := calls.Load()
	res, err := e.Ask(t.Context(), tid, "customer", "cliente-2", "¿y?")
	if err != nil || res.Status != "pending_approval" || res.Reply != textApprovalPending {
		t.Fatalf("message while an approval is pending: %+v err=%v", res, err)
	}
	if calls.Load() != before {
		t.Fatal("the model was called on a transcript with a pending approval")
	}
}

// A model that cannot finish its answer yields a safe fallback, not an error.
func TestAsk_TruncatedModelResponseGetsSafeFallback(t *testing.T) {
	e, tid, _ := askEngine(t, func(int32) ext.ModelResponse {
		r := text("La respuesta se corta a mita")
		r.Truncated = true
		return r
	})
	res, err := e.Ask(t.Context(), tid, "customer", "cliente-3", "hola")
	if err != nil || res.Reply != textTruncatedFallback || res.Status != "ok" {
		t.Fatalf("truncated: %+v err=%v", res, err)
	}
}

func TestReplyClaimsTeamFollowUp(t *testing.T) {
	if !replyClaimsTeamFollowUp("Ya les avisé para que una persona se ponga en contacto.") {
		t.Fatal("expected team follow-up claim to be detected")
	}
	if !replyClaimsTeamFollowUp("El equipo se comunicará con su negocio pronto.") {
		t.Fatal("expected team communication claim to be detected")
	}
	if replyClaimsTeamFollowUp("El pack Vitrina cuesta 590.000 COP.") {
		t.Fatal("unexpected detection on normal pricing reply")
	}
}

func TestEscalatorContactSummaryIncludesIdentity(t *testing.T) {
	e, tid, _ := askEngine(t, func(int32) ext.ModelResponse { return text("ok") })
	if _, err := e.Ask(t.Context(), tid, "customer", "573001112233@s.whatsapp.net", "hola"); err != nil {
		t.Fatal(err)
	}
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	esc := &runtimeEscalator{rt: rt}
	got := esc.contactSummary(t.Context(), "", "wa-bridge", "573001112233@s.whatsapp.net")
	if !strings.Contains(got, "573001112233@s.whatsapp.net") || !strings.Contains(got, "wa-bridge") {
		t.Fatalf("expected chat and channel in contact summary, got %q", got)
	}
}
