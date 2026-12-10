package hitl_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type sinkAudit struct {
	mu sync.Mutex
	ev []audit.Event
}

func (s *sinkAudit) Record(_ context.Context, e audit.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ev = append(s.ev, e)
	return nil
}
func (s *sinkAudit) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

// A spec ask_human on a tainted turn opens an approval bound to the canonical args hash: the
// approval for args A is consumable for A in any JSON spelling and never for args B.
func TestHITL_TaintedApprovalBoundToCanonicalArgsHash(t *testing.T) {
	ctx := context.Background()
	gate, id := fixGate(t)
	prof := core.Profile{ID: id.Profile, TenantID: id.Tenant, Kind: core.ProfileCustomer, Tools: []string{"web_fetch"}}
	spec, err := policy.ParseSpec([]byte("version: 2\ntools:\n  web_fetch: {decision: ask_human}\n"))
	if err != nil {
		t.Fatal(err)
	}
	sink := &sinkAudit{}
	hook := &assemble.PolicySpecHook{
		Tenant: id.Tenant, TenantDir: t.TempDir(), Audit: sink,
		Profiles: map[core.ProfileID]assemble.ProfileSpec{id.Profile: {Spec: spec}},
	}
	def := core.ToolDef{Name: "web_fetch", Effect: core.EffectExternal}
	callA := core.ToolCall{ID: "call-1", Name: "web_fetch", Args: []byte(`{"url":"https://a.example/x","n":1}`)}
	callB := core.ToolCall{ID: "call-1", Name: "web_fetch", Args: []byte(`{"url":"https://evil.example/x","n":1}`)}
	respelled := core.ToolCall{ID: "call-1", Name: "web_fetch", Args: []byte("{ \"n\" : 1,\n \"url\":\"https://a.example/x\" }")}

	v, err := hook.Check(ctx, ext.Event{Stage: ext.StagePreTool, Identity: id, Profile: prof, Tainted: true, ToolDef: &def, ToolCall: &callA})
	if err != nil || v.Decision != core.HITL {
		t.Fatalf("spec ask_human on a tainted turn: %+v %v", v, err)
	}
	hashA, err := hitl.ArgsHash(callA)
	if err != nil {
		t.Fatal(err)
	}
	if hashR, _ := hitl.ArgsHash(respelled); hashR != hashA {
		t.Fatalf("hash depends on key order or whitespace: %s != %s", hashR, hashA)
	}
	if hashB, _ := hitl.ArgsHash(callB); hashB == hashA {
		t.Fatal("different args share a hash")
	}
	if len(sink.ev) != 1 || !strings.HasSuffix(sink.ev[0].Reason, "args_hash="+hashA) {
		t.Fatalf("policy audit does not carry the canonical hash: %+v", sink.ev)
	}

	dec, approvalID, _, err := gate.Check(ctx, hitl.Request{Identity: id, Call: callA, Effect: def.Effect})
	if err != nil || dec != core.HITL {
		t.Fatalf("approval not opened: %v %v", dec, err)
	}
	a, err := gate.Get(ctx, approvalID)
	if err != nil || a.ArgsHash != hashA {
		t.Fatalf("approval bound to %q (%v), want the canonical hash %q", a.ArgsHash, err, hashA)
	}
	if _, err := gate.Decide(ctx, approvalID, "approver-1", core.OriginDirect, true); err != nil {
		t.Fatal(err)
	}

	if _, err := gate.Consume(ctx, approvalID, id, callB); !errors.Is(err, hitl.ErrMismatch) {
		t.Fatalf("approval for args A consumed for args B: %v", err)
	}
	if d, _, r, err := gate.Check(ctx, hitl.Request{Identity: id, Call: callB, Effect: def.Effect}); err != nil || d != core.Deny || r.Valid() {
		t.Fatalf("Check with different args under the same call id: %v %v %v", d, r.Valid(), err)
	}
	rec, err := gate.Consume(ctx, approvalID, id, respelled)
	if err != nil || !rec.Valid() {
		t.Fatalf("the same args in another JSON spelling must consume: %v", err)
	}
	if _, err := gate.Consume(ctx, approvalID, id, callA); err == nil {
		t.Fatal("approval consumed twice")
	}
}
