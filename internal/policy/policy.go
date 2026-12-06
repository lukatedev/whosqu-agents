// Package policy implements the deny-by-default profile allowlist, 4-class Effect,
// 5-tier trust ceiling, and Rule-of-Two enforcement hook.
package policy

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// MCPPrefix marks per-tool MCP permissions ("mcp:<server>:<tool>").
const MCPPrefix = "mcp:"

// Policy is the fail-closed ext.Hook enforcing allowlists and Rule-of-Two for one tenant.
type Policy struct {
	tenant   core.TenantID
	profiles map[core.ProfileID]core.Profile
	shared   []string // models allowed to every profile
}

var _ ext.Hook = (*Policy)(nil)

// New returns the policy hook for tenant. profiles and sharedModels are cloned
// so subsequent caller mutations cannot alter enforcement state.
func New(tenant core.TenantID, profiles map[core.ProfileID]core.Profile, sharedModels ...string) (*Policy, error) {
	if !core.ValidTenantID(tenant) {
		return nil, core.ErrInvalidTenantID
	}
	copied := make(map[core.ProfileID]core.Profile, len(profiles))
	for id, p := range profiles {
		if id == "" || p.ID != id || p.TenantID != tenant || !p.Kind.Valid() {
			return nil, fmt.Errorf("policy: invalid profile %q: %w", id, core.ErrInvalidIdentity)
		}
		cp := p
		cp.Tools = slices.Clone(p.Tools)
		cp.Collections = slices.Clone(p.Collections)
		cp.Channels = slices.Clone(p.Channels)
		cp.Models = slices.Clone(p.Models)
		cp.Approvers = slices.Clone(p.Approvers)
		copied[id] = cp
	}
	return &Policy{
		tenant:   tenant,
		profiles: copied,
		shared:   slices.Clone(sharedModels),
	}, nil
}

// Name implements ext.Hook.
func (p *Policy) Name() string { return "policy" }

// Stages implements ext.Hook.
func (p *Policy) Stages() []ext.HookStage {
	return []ext.HookStage{
		ext.StagePreInbound,
		ext.StagePreModel,
		ext.StagePostModel,
		ext.StagePreTool,
		ext.StagePostTool,
		ext.StagePreOutbound,
	}
}

// AllowsCollection reports whether profile p may read knowledge collection name.
func AllowsCollection(p core.Profile, name string) bool {
	return name != "" && slices.Contains(p.Collections, name)
}

// AllowsTool reports whether profile p allowlists tool def by exact tool/permission name.
// MCP tools require exact per-tool ACL entries of the form "mcp:<server>:<tool>".
func AllowsTool(p core.Profile, def core.ToolDef) bool {
	if def.Name == "" {
		return false
	}
	perm := def.Permission
	if perm == "" {
		perm = def.Name
	}
	if strings.HasPrefix(perm, MCPPrefix) || strings.HasPrefix(def.Name, MCPPrefix) {
		if !validMCPToolPermission(perm) {
			return false
		}
		return slices.Contains(p.Tools, perm)
	}
	return slices.Contains(p.Tools, perm)
}

func validMCPToolPermission(s string) bool {
	rest, ok := strings.CutPrefix(s, MCPPrefix)
	if !ok {
		return false
	}
	srv, tool, ok := strings.Cut(rest, ":")
	return ok && srv != "" && tool != "" && !strings.Contains(srv, "*") && !strings.Contains(tool, "*")
}

// AllowsToolForIdentity enforces profile allowlist, 5-tier effective trust
// ceiling (clamped by ProfileKind), and TurnOrigin gates (subagent/job).
func AllowsToolForIdentity(id core.Identity, p core.Profile, def core.ToolDef) (bool, string) {
	if !id.Valid() || id.Tenant != p.TenantID || id.Profile != p.ID || id.ProfileKind != p.Kind {
		return false, "identity does not match profile"
	}
	if !AllowsTool(p, def) {
		return false, "tool not allowed"
	}
	if id.EffectiveTrust() < def.MinTrust {
		return false, "insufficient trust for tool"
	}
	if id.Origin == core.OriginSubagent && !def.AllowInSubagent {
		return false, "tool not allowed in subagent"
	}
	if id.Origin == core.OriginJob && !def.AllowInJob {
		return false, "tool not allowed in job"
	}
	return true, ""
}

// Check implements ext.Hook.
//
// Enforces:
//   - Strict tenant, profile, and ProfileKind trust ceiling validation.
//   - Channel, model, and exact tool/MCP allowlists.
//   - 4-class Effect taxonomy + Rule-of-Two: when a turn is tainted (including any
//     TrustUntrusted public stranger), both EffectExternal and EffectWriteSensitive
//     require human approval (HITL) with zero UnattendedSearch exemption.
func (p *Policy) Check(_ context.Context, ev ext.Event) (ext.Verdict, error) {
	deny := func(reason string) (ext.Verdict, error) {
		return ext.Verdict{Decision: core.Deny, Reason: reason}, nil
	}
	if !ev.Identity.Valid() {
		return deny("invalid identity")
	}
	if ev.Identity.Tenant != p.tenant {
		return deny("identity belongs to another tenant")
	}
	prof, ok := p.profiles[ev.Identity.Profile]
	if !ok || prof.TenantID != p.tenant || prof.Kind != ev.Identity.ProfileKind {
		return deny("unknown or mismatched profile")
	}

	switch ev.Stage {
	case ext.StagePreInbound:
		if ev.Inbound == nil || !slices.Contains(prof.Channels, ev.Inbound.Channel) {
			return deny("channel not allowed")
		}
		return ext.Verdict{Decision: core.Allow}, nil

	case ext.StagePreModel:
		if ev.ModelReq == nil || len(ev.ModelReq.Models) == 0 {
			return deny("model not allowed")
		}
		for _, m := range ev.ModelReq.Models {
			if m == "" || (!slices.Contains(prof.Models, m) && !slices.Contains(p.shared, m)) {
				return deny("model not allowed")
			}
		}
		return ext.Verdict{Decision: core.Allow}, nil

	case ext.StagePostModel:
		if ev.ModelRes == nil || ev.ModelRes.Model == "" ||
			(!slices.Contains(prof.Models, ev.ModelRes.Model) && !slices.Contains(p.shared, ev.ModelRes.Model)) {
			return deny("model not allowed")
		}
		return ext.Verdict{
			Decision: core.Allow,
			Taint:    len(ev.ModelRes.Sources) > 0,
		}, nil

	case ext.StagePreTool:
		if ev.ToolDef == nil || ev.ToolCall == nil || ev.ToolCall.Name != ev.ToolDef.Name {
			return deny("tool not allowed")
		}
		if ok, reason := AllowsToolForIdentity(ev.Identity, prof, *ev.ToolDef); !ok {
			return deny(reason)
		}
		if !ev.ToolDef.Effect.Valid() {
			return deny("invalid tool effect")
		}
		if ev.ToolDef.AlwaysApprove {
			return ext.Verdict{Decision: core.HITL, Reason: "tool always requires approval"}, nil
		}
		// Rule-of-Two: an untrusted stranger or any tainted turn cannot execute
		// EffectExternal or EffectWriteSensitive tools unattended.
		// UnattendedSearch exemption is explicitly dropped.
		tainted := ev.Tainted || ev.Identity.EffectiveTrust() == core.TrustUntrusted
		if tainted && ev.ToolDef.Effect.RequiresApprovalWhenTainted() {
			reason := "external effect with untrusted content in context"
			if ev.ToolDef.Effect == core.EffectWriteSensitive {
				reason = "sensitive write effect with untrusted content in context"
			}
			return ext.Verdict{Decision: core.HITL, Reason: reason, Taint: true}, nil
		}
		return ext.Verdict{Decision: core.Allow}, nil

	case ext.StagePostTool:
		if ev.ToolDef == nil || ev.ToolCall == nil || ev.ToolCall.Name != ev.ToolDef.Name {
			return deny("tool not allowed")
		}
		if ok, reason := AllowsToolForIdentity(ev.Identity, prof, *ev.ToolDef); !ok {
			return deny(reason)
		}
		taint := false
		if ev.ToolRes != nil && ev.Identity.Taints(ev.ToolRes.Trust) {
			taint = true
		}
		return ext.Verdict{Decision: core.Allow, Taint: taint}, nil

	case ext.StagePreOutbound:
		if ev.Outbound == nil || ev.Outbound.TenantID != p.tenant || !slices.Contains(prof.Channels, ev.Outbound.Channel) {
			return deny("outbound destination not allowed")
		}
		return ext.Verdict{Decision: core.Allow}, nil

	default:
		return ext.Verdict{}, errors.New("policy: unknown stage")
	}
}
