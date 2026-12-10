package assemble

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type memAudit struct {
	mu sync.Mutex
	ev []audit.Event
}

func (m *memAudit) Record(_ context.Context, e audit.Event) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.ev = append(m.ev, e)
	return nil
}
func (m *memAudit) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

func TestPolicySpec_AuditRecordsEveryEvaluation(t *testing.T) {
	tenant := core.TenantID("shop-1")
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Tools: []string{"read_file", "web_fetch"}}
	id, err := core.NewIdentity(tenant, prof, "p-1", core.TrustOwner, core.OriginDirect, "c-1", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := policy.ParseSpec([]byte("version: 2\ntools:\n  read_file:\n    paths: {args: [path]}\n  web_fetch: {decision: allow}\n"))
	if err != nil {
		t.Fatal(err)
	}
	log := &memAudit{}
	h := &PolicySpecHook{
		Tenant: tenant, TenantDir: t.TempDir(), Audit: log,
		Profiles: map[core.ProfileID]ProfileSpec{"owner": {Spec: spec}},
	}
	run := func(def core.ToolDef, args string, tainted bool) ext.Verdict {
		v, err := h.Check(context.Background(), ext.Event{
			Stage: ext.StagePreTool, Identity: id, Profile: prof, Tainted: tainted,
			ToolDef: &def, ToolCall: &core.ToolCall{ID: "1", Name: def.Name, Args: []byte(args)},
		})
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	secretArg := "TOP-SECRET-VALUE"
	vAllow := run(core.ToolDef{Name: "read_file", Effect: core.EffectRead}, `{"path":"a.txt","note":"`+secretArg+`"}`, false)
	vDeny := run(core.ToolDef{Name: "read_file", Effect: core.EffectRead}, `{"path":"../x"}`, false)
	vHITL := run(core.ToolDef{Name: "web_fetch", Effect: core.EffectExternal}, `{"url":"https://example.com"}`, true)
	if vAllow.Decision != core.Allow || vDeny.Decision != core.Deny || vHITL.Decision != core.HITL {
		t.Fatalf("verdicts: %v %v %v", vAllow, vDeny, vHITL)
	}
	if len(log.ev) != 3 {
		t.Fatalf("want one audit event per evaluation, got %d", len(log.ev))
	}
	want := []struct {
		d      core.Decision
		reason string
		tool   string
	}{
		{core.Allow, policy.ReasonToolRule, "read_file"},
		{core.Deny, policy.ReasonPathOutside, "read_file"},
		{core.HITL, policy.ReasonTaint, "web_fetch"},
	}
	hash, _ := hitl.ArgsHash(core.ToolCall{Name: "read_file", Args: []byte(`{"path":"a.txt","note":"` + secretArg + `"}`)})
	for i, w := range want {
		e := log.ev[i]
		if e.Stage != "policy.evaluate" || e.Decision != w.d || e.Tool != w.tool ||
			e.Identity.Tenant != tenant || e.Identity.Profile != "owner" ||
			!strings.HasPrefix(e.Reason, w.reason+" args_hash=") {
			t.Errorf("event %d: %+v", i, e)
		}
		if strings.Contains(e.Reason, secretArg) || strings.Contains(e.Reason, "a.txt") || strings.Contains(e.Reason, "..") {
			t.Errorf("raw args leaked into audit: %q", e.Reason)
		}
	}
	if !strings.HasSuffix(log.ev[0].Reason, "args_hash="+hash) {
		t.Errorf("args_hash is not the hitl canonical hash: %q", log.ev[0].Reason)
	}
	// An invalid policy.yaml denies every tool and is audited too; no file means the default spec.
	h.Profiles["owner"] = ProfileSpec{Err: "bad"}
	if v := run(core.ToolDef{Name: "read_file", Effect: core.EffectRead}, `{}`, false); v.Decision != core.Deny || len(log.ev) != 4 ||
		!strings.HasPrefix(log.ev[3].Reason, policy.ReasonInvalidSpec) {
		t.Fatalf("invalid spec: %v %d", v, len(log.ev))
	}
	h.Profiles["owner"] = ProfileSpec{}
	if v := run(core.ToolDef{Name: "read_file", Effect: core.EffectRead}, `{}`, false); v.Decision != core.Allow || len(log.ev) != 5 {
		t.Fatalf("absent spec must allow and still audit: %v %d", v, len(log.ev))
	}
}
