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
	// Quotas persists call counts; required when any rule sets max_calls_per_turn or
	// max_calls_per_hour (missing store denies with quota.unavailable).
	Quotas *QuotaStore
	// TurnCost returns the settled spend of a turn in micro-USD. Nil or ok=false means the cost
	// is unknown: a rule with max_cost_micro_usd_per_turn then denies with quota.cost (fail
	// closed). The engine reads the in-memory budget.TurnSpend fed by the gateway on settlement.
	TurnCost func(ctx context.Context, turn core.TurnID) (micro int64, ok bool)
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
	spec := ps.Spec
	if ps.Err == "" && spec == nil {
		spec = policy.DefaultSpec() // no policy.yaml: still evaluated and audited
	}
	var (
		dec    policy.Decision
		reason string
	)
	if ps.Err != "" {
		dec, reason = policy.DecisionDeny, policy.ReasonInvalidSpec
	} else {
		tainted := ev.Tainted || ev.Identity.EffectiveTrust() == core.TrustUntrusted
		dec, reason = policy.Evaluate(ctx, spec, policy.Env{TenantDir: h.TenantDir}, ev.Identity, ev.Profile, *ev.ToolDef, *ev.ToolCall, tainted)
	}
	if ps.Err == "" && dec != policy.DecisionDeny {
		if r := h.checkQuotas(ctx, spec, ev); r != "" {
			dec, reason = policy.DecisionDeny, r
		}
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

// checkQuotas enforces rule.Quotas (state lives here so policy.Evaluate stays pure). It returns
// a quota.* reason to deny, or "" when the call is within limits or the rule sets none.
func (h *PolicySpecHook) checkQuotas(ctx context.Context, spec *policy.Spec, ev ext.Event) string {
	rule, ok := spec.RuleFor(ev.ToolDef.Name)
	if !ok || rule.Quotas == nil {
		return ""
	}
	q := *rule.Quotas
	if q.MaxCostMicroUSDPerTurn > 0 {
		if h.TurnCost == nil || ev.Identity.Turn == "" {
			return policy.ReasonQuotaCost
		}
		spent, known := h.TurnCost(ctx, ev.Identity.Turn)
		if !known || spent >= q.MaxCostMicroUSDPerTurn {
			return policy.ReasonQuotaCost
		}
	}
	if q.MaxCallsPerTurn == 0 && q.MaxCallsPerHour == 0 {
		return ""
	}
	if ev.Identity.Turn == "" || ev.ToolCall.ID == "" {
		return policy.ReasonQuotaUnavailable
	}
	reason, err := h.Quotas.Admit(ctx, ev.Identity.Profile, ev.ToolDef.Name, ev.Identity.Turn, ev.ToolCall.ID, q)
	if err != nil {
		return policy.ReasonQuotaUnavailable
	}
	return reason
}
