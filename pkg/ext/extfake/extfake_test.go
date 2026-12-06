package extfake_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestFakeTenantSecretResolver_EnforcesIsolationAndPurpose(t *testing.T) {
	r := extfake.NewTenantSecretResolver()
	r.SetOperatorSecret("gemini_key", "op-secret")
	r.SetTenantSecret("tenant-a", "mcp_token", "a-mcp-secret")
	r.SetTenantSecret("tenant-b", "mcp_token", "b-mcp-secret")

	ctx := context.Background()

	// Operator secret allowed ONLY for PurposeProviderBuiltin.
	got, err := r.SecretFor(ctx, "tenant-a", ext.PurposeProviderBuiltin, "gemini_key")
	if err != nil || got != "op-secret" {
		t.Fatalf("PurposeProviderBuiltin = (%q, %v), want (op-secret, nil)", got, err)
	}
	for _, purpose := range []ext.SecretPurpose{ext.PurposeProviderCustom, ext.PurposeChannel, ext.PurposeMCP} {
		if _, err := r.SecretFor(ctx, "tenant-a", purpose, "gemini_key"); !errors.Is(err, core.ErrNotFound) {
			t.Fatalf("purpose %q unexpectedly resolved operator secret: err=%v", purpose, err)
		}
	}

	// Tenant secrets stay isolated per tenant.
	gotA, err := r.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "mcp_token")
	if err != nil || gotA != "a-mcp-secret" {
		t.Fatalf("tenant-a mcp_token = (%q, %v), want (a-mcp-secret, nil)", gotA, err)
	}
	gotB, err := r.SecretFor(ctx, "tenant-b", ext.PurposeMCP, "mcp_token")
	if err != nil || gotB != "b-mcp-secret" {
		t.Fatalf("tenant-b mcp_token = (%q, %v), want (b-mcp-secret, nil)", gotB, err)
	}
	if _, err := r.SecretFor(ctx, "tenant-c", ext.PurposeMCP, "mcp_token"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("tenant-c resolved foreign secret: err=%v", err)
	}
}

func TestFakeApprovalGate_FailClosedAndSealsReceipt(t *testing.T) {
	ctx := context.Background()
	gate := extfake.NewApprovalGate()

	prof := core.Profile{ID: "owner", TenantID: "tenant-a", Kind: core.ProfileOwner}
	id, err := core.NewIdentity("tenant-a", prof, "owner-1", core.TrustOwner, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	inv := core.Invocation{
		Identity: id,
		CallID:   "call-1",
		Args:     json.RawMessage(`{"path":"catalog.pdf"}`),
	}

	// Default fail-closed.
	if _, err := gate.Require(ctx, inv, "send catalog.pdf"); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("default gate err = %v, want ErrPermissionDenied", err)
	}

	// When approved, receipt must be valid and seal OutboundMessage.
	gate.SetAllowAll(true, "owner-1")
	receipt, err := gate.Require(ctx, inv, "send catalog.pdf")
	if err != nil {
		t.Fatalf("Require approved: %v", err)
	}
	if !receipt.Valid() {
		t.Fatalf("returned receipt must be Valid()")
	}
	msg := core.SealApproved(core.OutboundMessage{TenantID: "tenant-a", Text: "ok"}, receipt, receipt.CallID(), receipt.ArgsHash())
	if !msg.IsApproved() {
		t.Fatalf("SealApproved with fake receipt must approve message")
	}
}

func TestFakeOutboxProgress_ConcurrentRaceSafe(t *testing.T) {
	ctx := context.Background()
	p := extfake.NewOutboxProgress()

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(piece int) {
			defer wg.Done()
			if err := p.Mark(ctx, "tenant-a", 42, piece, "plat-id"); err != nil {
				t.Errorf("Mark(%d): %v", piece, err)
			}
			id, ok, err := p.Done(ctx, "tenant-a", 42, piece)
			if err != nil || !ok || id != "plat-id" {
				t.Errorf("Done(%d) = (%q, %v, %v), want (plat-id, true, nil)", piece, id, ok, err)
			}
		}(i)
	}
	wg.Wait()

	// Different tenant must not see tenant-a progress.
	if _, ok, err := p.Done(ctx, "tenant-b", 42, 0); err != nil || ok {
		t.Fatalf("tenant-b saw tenant-a outbox progress: ok=%v err=%v", ok, err)
	}
}

func TestFakeGatewayAndHook_FailClosedDefaults(t *testing.T) {
	ctx := context.Background()
	gw := extfake.NewGateway()
	if _, err := gw.Generate(ctx, ext.ModelRequest{}); err == nil {
		t.Fatalf("unconfigured Gateway.Generate must return error")
	}
	if _, err := gw.Embed(ctx, ext.EmbedRequest{}); err == nil {
		t.Fatalf("unconfigured Gateway.Embed must return error")
	}

	hk := extfake.NewHook("deny-default", ext.StagePreTool)
	v, err := hk.Check(ctx, ext.Event{Stage: ext.StagePreTool})
	if err != nil {
		t.Fatalf("Hook.Check: %v", err)
	}
	if v.Decision != core.Deny {
		t.Fatalf("default hook decision = %v, want Deny", v.Decision)
	}
}
