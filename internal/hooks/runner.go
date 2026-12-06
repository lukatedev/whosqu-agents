package hooks

import (
	"context"
	"slices"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// DefaultTimeout bounds the execution of a single hook.
const DefaultTimeout = 5 * time.Second

// Chain is a fail-closed Runner over a fixed ordered list of hooks.
type Chain struct {
	timeout time.Duration
	hooks   []ext.Hook
}

var _ Runner = (*Chain)(nil)

// NewChain returns a Runner. A timeout <= 0 uses DefaultTimeout.
func NewChain(timeout time.Duration, h ...ext.Hook) *Chain {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Chain{timeout: timeout, hooks: slices.Clone(h)}
}

// Run implements Runner. Every hook receives a deep copy of ev via ev.Clone(),
// so a hook cannot mutate caller-owned slices or structs or affect later hooks.
// Execution stops immediately on the first Deny.
func (c *Chain) Run(ctx context.Context, ev ext.Event) ext.Verdict {
	if !ev.Stage.Valid() {
		return ext.Verdict{Decision: core.Deny, Reason: "unknown stage"}
	}
	if ctx == nil {
		return ext.Verdict{Decision: core.Deny, Reason: "nil context"}
	}
	if ctx.Err() != nil {
		return ext.Verdict{Decision: core.Deny, Reason: "cancelled"}
	}

	cur := ev.Clone()
	out := ext.Verdict{Decision: core.Allow, Taint: cur.Tainted}
	for _, h := range c.hooks {
		if h == nil {
			return ext.Verdict{Decision: core.Deny, Reason: "nil hook", Taint: out.Taint}
		}
		v, applies := c.one(ctx, h, cur.Clone())
		if !applies {
			continue
		}
		if v.Taint {
			out.Taint = true
			cur.Tainted = true
		}
		switch {
		case v.Decision == core.Allow:
		case v.Decision == core.HITL && cur.Stage == ext.StagePreTool:
			if out.Decision == core.Allow {
				out.Decision = core.HITL
				out.Reason = v.Reason
			}
		case v.Decision == core.HITL:
			return ext.Verdict{
				Decision: core.Deny,
				Reason:   "approval is only possible before a tool: " + v.Reason,
				Taint:    out.Taint,
			}
		default:
			return ext.Verdict{
				Decision: core.Deny,
				Reason:   v.Reason,
				Taint:    out.Taint,
			}
		}
	}
	if ctx.Err() != nil {
		return ext.Verdict{Decision: core.Deny, Reason: "cancelled", Taint: out.Taint}
	}
	return out
}

// one runs a single hook on its own deep-copied Event under the per-hook timeout.
// A hook that panics, returns an error, or exceeds the timeout fails closed to Deny
// without leaking raw error payloads.
func (c *Chain) one(ctx context.Context, h ext.Hook, ev ext.Event) (ext.Verdict, bool) {
	hookCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	type answer struct {
		v       ext.Verdict
		applies bool
	}
	done := make(chan answer, 1) // buffered so a late hook never leaks a blocked goroutine
	go func() {
		a := answer{v: ext.Verdict{Decision: core.Deny, Reason: "hook panicked"}, applies: true}
		defer func() {
			_ = recover()
			done <- a
		}()
		if !slices.Contains(h.Stages(), ev.Stage) {
			a.applies = false
			return
		}
		name := h.Name()
		v, err := h.Check(hookCtx, ev)
		if err != nil {
			v = ext.Verdict{Decision: core.Deny, Reason: "hook " + name + " failed"}
		} else if !v.Decision.Valid() {
			v = ext.Verdict{Decision: core.Deny, Reason: "hook " + name + " returned invalid decision", Taint: v.Taint}
		}
		a.v = v
	}()
	select {
	case a := <-done:
		if hookCtx.Err() != nil && a.applies {
			return ext.Verdict{Decision: core.Deny, Reason: "hook timed out or was cancelled"}, true
		}
		return a.v, a.applies
	case <-hookCtx.Done():
		return ext.Verdict{Decision: core.Deny, Reason: "hook timed out or was cancelled"}, true
	}
}
