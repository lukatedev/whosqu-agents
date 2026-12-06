package hooks_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestHooks_FailClosedOnErrorPanicTimeoutNilAndInvalidStage(t *testing.T) {
	ctx := context.Background()

	// Invalid stage denies.
	c := hooks.NewChain(time.Second)
	if v := c.Run(ctx, ext.Event{Stage: "bogus"}); v.Decision != core.Deny {
		t.Fatalf("unknown stage decision = %v, want Deny", v.Decision)
	}

	// Nil hook denies.
	cNil := hooks.NewChain(time.Second, nil)
	if v := cNil.Run(ctx, ext.Event{Stage: ext.StagePreInbound}); v.Decision != core.Deny {
		t.Fatalf("nil hook decision = %v, want Deny", v.Decision)
	}

	// Error hook denies and does not leak raw error text.
	errHook := extfake.NewHook("err-hook", ext.StagePreTool)
	errHook.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) {
		return ext.Verdict{Decision: core.Allow}, errors.New("secret-payload-leak")
	}
	v := hooks.NewChain(time.Second, errHook).Run(ctx, ext.Event{Stage: ext.StagePreTool})
	if v.Decision != core.Deny {
		t.Fatalf("error hook decision = %v, want Deny", v.Decision)
	}
	if v.Reason == "secret-payload-leak" {
		t.Fatalf("error hook leaked raw error text: %q", v.Reason)
	}

	// Panicking hook denies.
	panicHook := extfake.NewHook("panic-hook", ext.StagePreTool)
	panicHook.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) {
		panic("boom")
	}
	if v := hooks.NewChain(time.Second, panicHook).Run(ctx, ext.Event{Stage: ext.StagePreTool}); v.Decision != core.Deny {
		t.Fatalf("panicking hook decision = %v, want Deny", v.Decision)
	}

	// Slow hook exceeding timeout denies.
	slowHook := extfake.NewHook("slow-hook", ext.StagePreTool)
	slowHook.CheckFn = func(ctx context.Context, _ ext.Event) (ext.Verdict, error) {
		select {
		case <-ctx.Done():
			return ext.Verdict{Decision: core.Allow}, nil
		case <-time.After(time.Second):
			return ext.Verdict{Decision: core.Allow}, nil
		}
	}
	if v := hooks.NewChain(25*time.Millisecond, slowHook).Run(ctx, ext.Event{Stage: ext.StagePreTool}); v.Decision != core.Deny {
		t.Fatalf("timed out hook decision = %v, want Deny", v.Decision)
	}

	// Unknown decision value denies.
	badDecision := extfake.NewHook("bad-dec", ext.StagePreTool)
	badDecision.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) {
		return ext.Verdict{Decision: core.Decision(99)}, nil
	}
	if v := hooks.NewChain(time.Second, badDecision).Run(ctx, ext.Event{Stage: ext.StagePreTool}); v.Decision != core.Deny {
		t.Fatalf("unknown decision value = %v, want Deny", v.Decision)
	}
}

func TestHooks_DeepCopiesEventPreventingMutation(t *testing.T) {
	ctx := context.Background()

	mutator := extfake.NewHook("mutator", ext.StagePreTool)
	mutator.CheckFn = func(_ context.Context, ev ext.Event) (ext.Verdict, error) {
		ev.Profile.Tools[0] = "tampered_tool"
		ev.ToolCall.Name = "tampered_call"
		ev.ToolCall.Args[0] = 'X'
		ev.ToolDef.Schema[0] = 'Y'
		return ext.Verdict{Decision: core.Allow, Taint: true}, nil
	}

	var sawTool, sawCall, sawArgs, sawSchema string
	var sawTainted bool
	observer := extfake.NewHook("observer", ext.StagePreTool)
	observer.CheckFn = func(_ context.Context, ev ext.Event) (ext.Verdict, error) {
		sawTool = ev.Profile.Tools[0]
		sawCall = ev.ToolCall.Name
		sawArgs = string(ev.ToolCall.Args)
		sawSchema = string(ev.ToolDef.Schema)
		sawTainted = ev.Tainted
		return ext.Verdict{Decision: core.Allow}, nil
	}

	orig := ext.Event{
		Stage:   ext.StagePreTool,
		Profile: core.Profile{Tools: []string{"kb_search"}},
		ToolDef: &core.ToolDef{Name: "kb_search", Schema: []byte(`{"type":"object"}`)},
		ToolCall: &core.ToolCall{
			ID:   "c1",
			Name: "kb_search",
			Args: []byte(`{"q":"hello"}`),
		},
	}

	v := hooks.NewChain(time.Second, mutator, observer).Run(ctx, orig)
	if v.Decision != core.Allow || !v.Taint {
		t.Fatalf("verdict = %+v, want Allow + Taint=true", v)
	}
	// Caller's original Event must be untouched.
	if orig.Profile.Tools[0] != "kb_search" || orig.ToolCall.Name != "kb_search" ||
		string(orig.ToolCall.Args) != `{"q":"hello"}` || string(orig.ToolDef.Schema) != `{"type":"object"}` {
		t.Fatalf("caller Event was mutated: %+v", orig)
	}
	// Observer hook must also have seen the unmutated deep copy, with Taint propagated.
	if sawTool != "kb_search" || sawCall != "kb_search" || sawArgs != `{"q":"hello"}` || sawSchema != `{"type":"object"}` {
		t.Fatalf("second hook saw mutated Event: tool=%q call=%q args=%q schema=%q", sawTool, sawCall, sawArgs, sawSchema)
	}
	if !sawTainted {
		t.Fatal("second hook did not observe Taint propagated from first hook")
	}
}

func TestHooks_RejectsHITLOutsidePreTool(t *testing.T) {
	ctx := context.Background()
	hitlHook := extfake.NewHook("ask-hitl", ext.StagePreOutbound, ext.StagePreTool)
	hitlHook.DefaultVerdict = ext.Verdict{Decision: core.HITL, Reason: "needs approval"}

	c := hooks.NewChain(time.Second, hitlHook)
	if v := c.Run(ctx, ext.Event{Stage: ext.StagePreTool}); v.Decision != core.HITL {
		t.Fatalf("PreTool HITL = %v, want HITL", v.Decision)
	}
	if v := c.Run(ctx, ext.Event{Stage: ext.StagePreOutbound}); v.Decision != core.Deny {
		t.Fatalf("PreOutbound HITL = %v, want Deny", v.Decision)
	}
}
