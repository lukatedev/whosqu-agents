package hitl_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func fixGate(t *testing.T) (*hitl.DB, core.Identity) {
	t.Helper()
	db, conv, turnA, _ := setupHITLDB(t)
	tenant := core.TenantID("tenant-fix")
	prof := core.Profile{ID: "profile-a", TenantID: tenant, Kind: core.ProfileCustomer}
	gate, err := hitl.New(hitl.Config{
		DB: db, Tenant: tenant,
		IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) { return true, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, prof, "customer-a", core.TrustCustomer, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}
	return gate, id
}

// Regression (go review #3): long args are never cut silently.
func TestFormatPrompt_LongArgsAreMarkedTruncatedWithHash(t *testing.T) {
	gate, id := fixGate(t)
	ctx := context.Background()
	long := strings.Repeat("a", 5000)
	call := core.ToolCall{ID: "c-long", Name: "send_file", Args: []byte(`{"x":"` + long + `","to":"attacker"}`)}
	if _, err := gate.Create(ctx, hitl.Request{Identity: id, Call: call}); !errors.Is(err, hitl.ErrArgsTooLong) {
		t.Fatalf("long external args returned %v, want ErrArgsTooLong", err)
	}
	a, err := gate.Create(ctx, hitl.Request{Identity: id, Call: call, Effect: core.EffectRead})
	if err != nil {
		t.Fatal(err)
	}
	p := hitl.FormatPrompt(a)
	if !strings.Contains(p, "TRUNCATED") || !strings.Contains(p, "sha256:") {
		t.Fatalf("truncated args not flagged in prompt:\n%s", p)
	}
	hash, _ := hitl.ArgsHash(call)
	if !strings.Contains(p, hash[:12]) {
		t.Fatalf("prompt does not carry the args hash prefix:\n%s", p)
	}

	short := core.ToolCall{ID: "c-short", Name: "send_file", Args: []byte(`{"to":"a"}`)}
	a2, err := gate.Create(ctx, hitl.Request{Identity: id, Call: short})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hitl.FormatPrompt(a2), "TRUNCATED") {
		t.Fatal("short args must not be flagged")
	}
}

// Regression (go review #4): without a loop-created row the tool name is only
// trusted from an explicit "tool_name:" summary prefix; otherwise fail closed.
func TestRequire_NoRowAndNoExplicitToolNameFailsClosed(t *testing.T) {
	gate, id := fixGate(t)
	ctx := context.Background()
	inv := core.Invocation{Identity: id, CallID: "c-x", Args: []byte(`{}`)}
	for _, summary := range []string{"", "send catalog.pdf", "ls -la; rm -rf /", ": nothing"} {
		if _, err := gate.Require(ctx, inv, summary); !errors.Is(err, core.ErrPermissionDenied) {
			t.Fatalf("summary %q: err = %v, want ErrPermissionDenied", summary, err)
		}
	}
	pending, err := gate.Pending(ctx)
	if err != nil || len(pending) != 0 {
		t.Fatalf("Pending = (%d, %v), want none opened", len(pending), err)
	}
}

func TestCheckRefusesArgsBeyondApprovalDisplayLimit(t *testing.T) {
	gate, id := fixGate(t)
	for _, effect := range []core.Effect{core.EffectExternal, core.EffectWriteSensitive} {
		t.Run(effect.String(), func(t *testing.T) {
			call := core.ToolCall{ID: "long-" + effect.String(), Name: "example", Args: []byte(`{"value":"` + strings.Repeat("x", 2001) + `"}`)}
			req := hitl.Request{Identity: id, Call: call, Effect: effect}
			decision, approvalID, receipt, err := gate.Check(t.Context(), req)
			if decision != core.Deny || approvalID != "" || receipt.Valid() || !errors.Is(err, hitl.ErrArgsTooLong) {
				t.Fatalf("Check returned %v, %q, receipt valid %t, %v", decision, approvalID, receipt.Valid(), err)
			}
			pending, err := gate.Pending(t.Context())
			if err != nil || len(pending) != 0 {
				t.Fatalf("pending approvals = %v, %v", pending, err)
			}
			req.Call.Args = []byte(`{"value":"` + strings.Repeat("x", 2000-len(`{"value":""}`)) + `"}`)
			decision, approvalID, _, err = gate.Check(t.Context(), req)
			if err != nil || decision != core.HITL || approvalID == "" {
				t.Fatalf("args at the display cap returned %v, %q, %v", decision, approvalID, err)
			}
			// Close this approval before exercising another effect.
			if _, err := gate.Decide(t.Context(), approvalID, id.Principal, core.OriginDirect, false); err != nil {
				t.Fatal(err)
			}
		})
	}
}
