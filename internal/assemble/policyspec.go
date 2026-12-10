package assemble

import (
	"context"
	"fmt"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// AuditStagePolicyEvaluate is the audit stage of every PolicySpec evaluation.
const AuditStagePolicyEvaluate = "policy.evaluate"

// ProfileSpec is the PolicySpec state of one profile. A non-empty Err (invalid policy.yaml)
// makes the profile deny every tool; a nil Spec with no Err is the permissive default.
type ProfileSpec struct {
	Spec *policy.Spec
	Err  string
}

// PolicySpecHook evaluates profiles/<p>/policy.yaml at StagePreTool and records every
// evaluation in the hash-chained audit log (tool, args hash, decision, reason; never raw args).
type PolicySpecHook struct {
	Tenant    core.TenantID
	TenantDir string
	Profiles  map[core.ProfileID]ProfileSpec
	Audit     audit.Logger
}

var _ ext.Hook = (*PolicySpecHook)(nil)

func (h *PolicySpecHook) Name() string { return "policy_spec" }

func (h *PolicySpecHook) Stages() []ext.HookStage { return []ext.HookStage{ext.StagePreTool} }

func (h *PolicySpecHook) Check(ctx context.Context, ev ext.Event) (ext.Verdict, error) {
	deny := func(reason string) (ext.Verdict, error) {
		return ext.Verdict{Decision: core.Deny, Reason: reason}, nil
	}
	if ev.Stage != ext.StagePreTool || ev.ToolDef == nil || ev.ToolCall == nil || ev.Identity.Tenant != h.Tenant {
		return deny("policy spec: tool not allowed")
	}
	ps, ok := h.Profiles[ev.Identity.Profile]
	if !ok {
		return deny("policy spec: unknown profile")
	}
	if ps.Err == "" && ps.Spec == nil {
		return ext.Verdict{Decision: core.Allow}, nil // no policy.yaml: nothing to evaluate
	}
	var (
		dec    policy.Decision
		reason string
	)
	if ps.Err != "" {
		dec, reason = policy.DecisionDeny, policy.ReasonInvalidSpec
	} else {
		tainted := ev.Tainted || ev.Identity.EffectiveTrust() == core.TrustUntrusted
		dec, reason = policy.Evaluate(ctx, ps.Spec, policy.Env{TenantDir: h.TenantDir}, ev.Identity, ev.Profile, *ev.ToolDef, *ev.ToolCall, tainted)
	}
	hash, herr := hitl.ArgsHash(*ev.ToolCall)
	if herr != nil {
		hash = "invalid"
		dec, reason = policy.DecisionDeny, policy.ReasonBadArgs
	}
	cd := core.Deny
	switch dec {
	case policy.DecisionAllow:
		cd = core.Allow
	case policy.DecisionAskHuman:
		cd = core.HITL
	}
	if h.Audit == nil {
		return deny("policy spec: audit unavailable")
	}
	if err := h.Audit.Record(ctx, audit.Event{
		Identity: ev.Identity,
		Stage:    AuditStagePolicyEvaluate,
		Tool:     ev.ToolDef.Name,
		Decision: cd,
		Reason:   fmt.Sprintf("%s args_hash=%s", reason, hash),
	}); err != nil {
		return deny("policy spec: audit failed")
	}
	return ext.Verdict{Decision: cd, Reason: reason}, nil
}
