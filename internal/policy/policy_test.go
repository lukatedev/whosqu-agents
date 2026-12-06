package policy_test

import (
	"context"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestPolicy_FourClassEffectsAndRuleOfTwo(t *testing.T) {
	ctx := context.Background()
	tenant := core.TenantID("shop-1")
	ownerProf := core.Profile{
		ID:               "owner",
		TenantID:         tenant,
		Kind:             core.ProfileOwner,
		Channels:         []string{"whatsmeow"},
		Models:           []string{"gemini/gemini-2.5-flash"},
		Tools:            []string{"kb_search", "memory_propose", "send_file", "web_search", "mcp:crm:write_order"},
		UnattendedSearch: true, // MUST NOT exempt web_search when tainted (dropped in rewrite)
	}
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": ownerProf})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}
	ownerID, err := core.NewIdentity(tenant, ownerProf, "owner-1", core.TrustOwner, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name    string
		def     core.ToolDef
		tainted bool
		want    core.Decision
	}{
		{"read untainted", core.ToolDef{Name: "kb_search", Effect: core.EffectRead}, false, core.Allow},
		{"read tainted", core.ToolDef{Name: "kb_search", Effect: core.EffectRead}, true, core.Allow},
		{"write_internal untainted", core.ToolDef{Name: "memory_propose", Effect: core.EffectWriteInternal}, false, core.Allow},
		{"write_internal tainted", core.ToolDef{Name: "memory_propose", Effect: core.EffectWriteInternal}, true, core.Allow},
		{"write_sensitive untainted", core.ToolDef{Name: "send_file", Effect: core.EffectWriteSensitive}, false, core.Allow},
		{"write_sensitive tainted", core.ToolDef{Name: "send_file", Effect: core.EffectWriteSensitive}, true, core.HITL},
		{"mcp write_sensitive tainted", core.ToolDef{Name: "mcp:crm:write_order", Effect: core.EffectWriteSensitive}, true, core.HITL},
		{"external untainted", core.ToolDef{Name: "web_search", Effect: core.EffectExternal}, false, core.Allow},
		{"external tainted ignores UnattendedSearch", core.ToolDef{Name: "web_search", Effect: core.EffectExternal}, true, core.HITL},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			v, err := pol.Check(ctx, ext.Event{
				Stage:    ext.StagePreTool,
				Identity: ownerID,
				Profile:  ownerProf,
				Tainted:  tc.tainted,
				ToolDef:  &tc.def,
				ToolCall: &core.ToolCall{ID: "c1", Name: tc.def.Name, Args: []byte(`{}`)},
			})
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			if v.Decision != tc.want {
				t.Fatalf("got decision %v (%q), want %v", v.Decision, v.Reason, tc.want)
			}
		})
	}
}

func TestPolicy_EnforcesMCPPerToolACLAndUntrustedStranger(t *testing.T) {
	ctx := context.Background()
	tenant := core.TenantID("shop-2")
	pubProf := core.Profile{
		ID:       "public",
		TenantID: tenant,
		Kind:     core.ProfilePublic,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"mcp:crm:read_catalog", "web_fetch"},
	}
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"public": pubProf})
	if err != nil {
		t.Fatal(err)
	}
	strangerID, err := core.NewIdentity(tenant, pubProf, "stranger-1", core.TrustUntrusted, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}

	// Unlisted MCP tool on same server MUST be denied (per-tool ACL, no wildcard server grant).
	otherMCP := core.ToolDef{Name: "mcp:crm:delete_order", Effect: core.EffectExternal}
	v, err := pol.Check(ctx, ext.Event{
		Stage:    ext.StagePreTool,
		Identity: strangerID,
		Profile:  pubProf,
		ToolDef:  &otherMCP,
		ToolCall: &core.ToolCall{ID: "c1", Name: otherMCP.Name, Args: []byte(`{}`)},
	})
	if err != nil || v.Decision != core.Deny {
		t.Fatalf("unlisted MCP tool got (%+v, %v), want Deny", v, err)
	}

	// Stranger on ProfilePublic with EffectExternal tool requires HITL even if caller passed Tainted=false.
	extTool := core.ToolDef{Name: "web_fetch", Effect: core.EffectExternal}
	v, err = pol.Check(ctx, ext.Event{
		Stage:    ext.StagePreTool,
		Identity: strangerID,
		Profile:  pubProf,
		Tainted:  false,
		ToolDef:  &extTool,
		ToolCall: &core.ToolCall{ID: "c2", Name: extTool.Name, Args: []byte(`{}`)},
	})
	if err != nil || v.Decision != core.HITL {
		t.Fatalf("stranger external tool got (%+v, %v), want HITL", v, err)
	}
}
