package loop_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// failingBuild fails the Nth Build call (1-based) and delegates everything else.
type failingBuild struct {
	contextmgr.Manager
	failOn int32
	n      atomic.Int32
}

func (f *failingBuild) Build(ctx context.Context, id core.Identity, budget int) (contextmgr.Prompt, error) {
	if f.n.Add(1) == f.failOn {
		return contextmgr.Prompt{}, errors.New("transient build failure")
	}
	return f.Manager.Build(ctx, id, budget)
}

func ownerSetup(t *testing.T, tenant core.TenantID, tool *funcTool) (core.Identity, core.Profile, contextmgr.Manager, *testRegistry, hooks.Runner, loop.Journal, audit.Logger) {
	t.Helper()
	ctx := context.Background()
	db := openTestDB(t)
	prof := core.Profile{
		ID: "owner", TenantID: tenant, Kind: core.ProfileOwner,
		Channels: []string{"whatsmeow"}, Models: []string{"gemini/gemini-2.5-flash"},
		Tools: []string{tool.def.Name},
	}
	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{Channel: "whatsmeow", Account: "a1", ChatID: "c1"}, prof.ID, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := sess.Open(ctx, conv, "in-1")
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, conv, tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	mgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Append(ctx, id, core.Message{Role: core.RoleUser, Parts: []core.Part{{Text: "go", Trust: core.TrustOwner}}}, false); err != nil {
		t.Fatal(err)
	}
	reg := newTestRegistry(tool)
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": prof})
	if err != nil {
		t.Fatal(err)
	}
	aud := newTestAudit(t, db, tenant)
	j := loop.NewJournal(db)
	return id, prof, mgr, reg, hooks.NewChain(time.Second, pol), j, aud
}

// Regression (go review #1): real providers return Parts with zero Trust. A clean
// owner turn must not be tainted by them, so consecutive EffectExternal calls run
// without HITL.
func TestLoop_ZeroTrustModelPartsDoNotTaintCleanOwnerTurn(t *testing.T) {
	ctx := context.Background()
	tool := &funcTool{def: core.ToolDef{Name: "send_email", Effect: core.EffectExternal, MinTrust: core.TrustOwner}}
	id, prof, mgr, reg, hk, j, aud := ownerSetup(t, "shop-zt", tool)

	var step atomic.Int32
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		n := step.Add(1)
		var p core.Part
		switch n {
		case 1, 2:
			p = core.Part{ToolCall: &core.ToolCall{ID: "zt-" + string(rune('0'+n)), Name: "send_email", Args: json.RawMessage(`{}`)}} // zero Trust
		default:
			p = core.Part{Text: "done"} // zero Trust
		}
		return ext.ModelResponse{Model: "gemini/gemini-2.5-flash", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{p}}}, nil
	}
	r, err := loop.New(loop.Config{Context: mgr, Gateway: gw, Tools: reg, Hooks: hk, Audit: aud, Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	res, err := r.Run(ctx, loop.Turn{Identity: id, Profile: prof})
	if err != nil {
		t.Fatalf("clean owner turn with zero-Trust model parts: %v", err)
	}
	if tool.calls.Load() != 2 {
		t.Fatalf("external tool ran %d times, want 2 (no HITL on a clean owner turn)", tool.calls.Load())
	}
	if len(res.Reply.Parts) == 0 || res.Reply.Parts[0].Text != "done" {
		t.Fatalf("unexpected reply: %+v", res.Reply)
	}
}

// Regression (sfh review #1): a Build error while resuming pending tool calls must
// fail closed (tainted), so an EffectExternal call does not run without HITL.
func TestLoop_BuildErrorOnResumeFailsClosed(t *testing.T) {
	ctx := context.Background()
	tool := &funcTool{def: core.ToolDef{Name: "send_email", Effect: core.EffectExternal, MinTrust: core.TrustOwner}}
	id, prof, mgr, reg, hk, j, aud := ownerSetup(t, "shop-bf", tool)

	var step atomic.Int32
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		var p core.Part
		if step.Add(1) == 1 {
			p = core.Part{ToolCall: &core.ToolCall{ID: "bf-1", Name: "send_email", Args: json.RawMessage(`{}`)}, Trust: core.TrustOwner}
		} else {
			p = core.Part{Text: "done", Trust: core.TrustOwner}
		}
		return ext.ModelResponse{Model: "gemini/gemini-2.5-flash", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{p}}}, nil
	}
	// Build call 1 feeds the model; call 2 is the pending-tool taint check.
	r, err := loop.New(loop.Config{Context: &failingBuild{Manager: mgr, failOn: 2}, Gateway: gw, Tools: reg, Hooks: hk, Audit: aud, Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, loop.Turn{Identity: id, Profile: prof}); err != nil {
		t.Fatalf("run: %v", err)
	}
	if tool.calls.Load() != 0 {
		t.Fatalf("external tool ran %d times after a failed taint check, want 0", tool.calls.Load())
	}
}

// Regression (go review #12): the loop owns the request tool slice; mutating it
// must never reach the registry's cached slice.
func TestLoop_RequestToolMutationDoesNotReachRegistryCache(t *testing.T) {
	ctx := context.Background()
	tool := &funcTool{def: core.ToolDef{Name: "kb_search", Effect: core.EffectRead, MinTrust: core.TrustUntrusted}}
	id, prof, mgr, reg, hk, j, aud := ownerSetup(t, "shop-mut", tool)
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if len(req.Tools) == 0 {
			t.Error("no tools in request")
		} else {
			req.Tools[0].Name = "mutated"
			req.Tools[0].Effect = core.EffectExternal
		}
		return ext.ModelResponse{Model: "gemini/gemini-2.5-flash", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "ok"}}}}, nil
	}
	r, err := loop.New(loop.Config{Context: mgr, Gateway: gw, Tools: reg, Hooks: hk, Audit: aud, Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, loop.Turn{Identity: id, Profile: prof}); err != nil {
		t.Fatal(err)
	}
	reg.mu.RLock()
	defer reg.mu.RUnlock()
	cached := reg.cached[prof.ID]
	if len(cached) != 1 || cached[0].Name != "kb_search" || cached[0].Effect != core.EffectRead {
		t.Fatalf("registry cache was mutated through the request slice: %+v", cached)
	}
}
