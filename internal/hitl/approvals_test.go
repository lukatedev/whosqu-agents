package hitl_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func setupHITLDB(t *testing.T) (*sql.DB, core.ConversationID, core.TurnID, core.TurnID) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow", Account: "acct-1", ChatID: "chat-a",
	}, "profile-a", "customer-a")
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}
	turn1, err := sess.Open(ctx, conv, "inbox-1")
	if err != nil {
		t.Fatalf("Open turn1: %v", err)
	}
	turn2, err := sess.Open(ctx, conv, "inbox-2")
	if err != nil {
		t.Fatalf("Open turn2: %v", err)
	}
	return db, conv, turn1.ID, turn2.ID
}

// TestHITL_RejectsGroupApprovalAndBindsFullOrigin verifies Security Test #20:
//   - Trigger an approval from Profile A / Customer A.
//   - Attempt `aprobar <CODE>` from an approver inside a group chat -> rejected/ignored.
//   - Assert rendered approval prompt contains Tenant, Profile, Principal, Tool, and redacted Args.
//   - Approve from direct chat, then attempt Consume from a different Profile or Turn -> ErrMismatch.
//   - Consume with the exact bound origin succeeds once and returns a valid sealed core.ApprovalReceipt.
func TestHITL_RejectsGroupApprovalAndBindsFullOrigin(t *testing.T) {
	ctx := context.Background()
	db, conv, turnA, turnB := setupHITLDB(t)
	tenant := core.TenantID("tenant-alpha")

	profA := core.Profile{ID: "profile-a", TenantID: tenant, Kind: core.ProfileCustomer}
	profB := core.Profile{ID: "profile-b", TenantID: tenant, Kind: core.ProfileCustomer}

	approver := core.PrincipalID("approver-1")
	gate, err := hitl.New(hitl.Config{
		DB:     db,
		Tenant: tenant,
		IsApprover: func(_ context.Context, _ core.ProfileID, p core.PrincipalID) (bool, error) {
			return p == approver, nil
		},
		IsOwner: func(_ context.Context, p core.PrincipalID) (bool, error) {
			return p == approver, nil
		},
		Redact: func(s string) string {
			return strings.ReplaceAll(s, "TOPSECRET_LITERAL", "[REDACTED]")
		},
	})
	if err != nil {
		t.Fatalf("hitl.New: %v", err)
	}

	idA, err := core.NewIdentity(tenant, profA, "customer-a", core.TrustCustomer, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}
	call := core.ToolCall{
		ID:   "call-1",
		Name: "send_file",
		Args: []byte(`{"path":"invoice.pdf","note":"call +573001112233 with TOPSECRET_LITERAL"}`),
	}

	approval, err := gate.Create(ctx, hitl.Request{Identity: idA, Call: call})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}

	// Assert rendered approval prompt contains Tenant, Profile, Principal, Tool, and redacted Args.
	prompt := hitl.FormatPrompt(approval)
	for _, want := range []string{string(tenant), string(profA.ID), "customer-a", "send_file", approval.ID} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("Security #20: prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Contains(prompt, "TOPSECRET_LITERAL") || strings.Contains(prompt, "+573001112233") {
		t.Fatalf("Security #20: prompt leaked unredacted secret or phone:\n%s", prompt)
	}

	// Attempt `aprobar <CODE>` from an allowlisted approver inside a GROUP chat -> MUST be rejected.
	_, handled, err := gate.DecideFromMessage(ctx, core.InboundMessage{
		Channel:  "whatsmeow",
		Account:  "acct-1",
		ChatID:   "1203630001@g.us",
		GroupID:  "1203630001@g.us",
		SenderID: string(approver),
		Text:     "aprobar " + approval.ID,
	}, approver)
	if !handled {
		t.Fatal("expected DecideFromMessage to recognize aprobar command")
	}
	if !errors.Is(err, hitl.ErrNotDirect) {
		t.Fatalf("Security #20 violation: group approval err = %v, want ErrNotDirect", err)
	}

	// Direct-chat approval succeeds.
	if _, err := gate.Decide(ctx, approval.ID, approver, core.OriginDirect, true); err != nil {
		t.Fatalf("direct Decide: %v", err)
	}

	// Attempt to Consume from a DIFFERENT Profile -> ErrMismatch.
	idDiffProfile, err := core.NewIdentity(tenant, profB, "customer-a", core.TrustCustomer, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Consume(ctx, approval.ID, idDiffProfile, call); !errors.Is(err, hitl.ErrMismatch) {
		t.Fatalf("Security #20 violation: Consume with different Profile err = %v, want ErrMismatch", err)
	}

	// Attempt to Consume from a DIFFERENT Turn -> ErrMismatch.
	idDiffTurn, err := core.NewIdentity(tenant, profA, "customer-a", core.TrustCustomer, core.OriginDirect, conv, turnB)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Consume(ctx, approval.ID, idDiffTurn, call); !errors.Is(err, hitl.ErrMismatch) {
		t.Fatalf("Security #20 violation: Consume with different Turn err = %v, want ErrMismatch", err)
	}

	// Attempt to Consume with a DIFFERENT Principal -> ErrMismatch.
	idDiffPrincipal, err := core.NewIdentity(tenant, profA, "customer-b", core.TrustCustomer, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Consume(ctx, approval.ID, idDiffPrincipal, call); !errors.Is(err, hitl.ErrMismatch) {
		t.Fatalf("Consume with different Principal err = %v, want ErrMismatch", err)
	}

	// Attempt to Consume with modified Args -> ErrMismatch.
	tamperedCall := call
	tamperedCall.Args = []byte(`{"path":"other.pdf"}`)
	if _, err := gate.Consume(ctx, approval.ID, idA, tamperedCall); !errors.Is(err, hitl.ErrMismatch) {
		t.Fatalf("Consume with tampered Args err = %v, want ErrMismatch", err)
	}

	// Consume with exact bound origin succeeds once and returns a valid sealed ApprovalReceipt.
	receipt, err := gate.Consume(ctx, approval.ID, idA, call)
	if err != nil {
		t.Fatalf("valid Consume: %v", err)
	}
	if !receipt.Valid() || receipt.Profile() != profA.ID || receipt.Turn() != turnA || receipt.Approver() != approver {
		t.Fatalf("invalid receipt: %+v", receipt)
	}

	// Second Consume must fail (single-use).
	if _, err := gate.Consume(ctx, approval.ID, idA, call); !errors.Is(err, hitl.ErrNotApproved) {
		t.Fatalf("second Consume err = %v, want ErrNotApproved", err)
	}
}

func TestHITL_ApprovalGateRequireAndDecideOwnerLiveCheck(t *testing.T) {
	ctx := context.Background()
	db, conv, turnA, _ := setupHITLDB(t)
	tenant := core.TenantID("tenant-beta")
	ownerProf := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}

	ownerActive := false
	gate, err := hitl.New(hitl.Config{
		DB:     db,
		Tenant: tenant,
		IsApprover: func(_ context.Context, _ core.ProfileID, p core.PrincipalID) (bool, error) {
			return p == "approver-1", nil
		},
		IsOwner: func(_ context.Context, p core.PrincipalID) (bool, error) {
			return ownerActive && p == "owner-1", nil
		},
		Now: func() time.Time { return time.Now() },
	})
	if err != nil {
		t.Fatal(err)
	}

	ownerID, err := core.NewIdentity(tenant, ownerProf, "owner-1", core.TrustOwner, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}

	// ext.ApprovalGate.Require creates pending approval and returns core.ErrApprovalRequired.
	inv := core.Invocation{
		Identity: ownerID,
		CallID:   "call-exec",
		Args:     []byte(`{"cmd":"ls"}`),
	}
	// The loop opens the approval first, carrying Execution from the ToolDef.
	def := core.ToolDef{Name: "pc_exec", Effect: core.EffectExternal, Execution: true}
	if _, err := gate.Create(ctx, hitl.Request{Identity: ownerID, Call: core.ToolCall{ID: inv.CallID, Name: def.Name, Args: inv.Args}, Effect: def.Effect, Execution: def.Execution}); err != nil {
		t.Fatal(err)
	}
	if _, err := gate.Require(ctx, inv, "pc_exec: ls"); !errors.Is(err, core.ErrApprovalRequired) {
		t.Fatalf("first Require err = %v, want ErrApprovalRequired", err)
	}
	pending, err := gate.Pending(ctx)
	if err != nil || len(pending) != 1 {
		t.Fatalf("Pending = (%d, %v), want 1", len(pending), err)
	}
	id := pending[0].ID

	// Generic Decide cannot approve execution tools.
	if _, err := gate.Decide(ctx, id, "approver-1", core.OriginDirect, true); !errors.Is(err, hitl.ErrNotApprover) {
		t.Fatalf("Decide on execution tool err = %v, want ErrNotApprover", err)
	}
	// DecideOwner fails while live IsOwner returns false.
	if _, err := gate.DecideOwner(ctx, id, "owner-1", core.OriginDirect, true); !errors.Is(err, hitl.ErrNotApprover) {
		t.Fatalf("DecideOwner while live IsOwner=false err = %v, want ErrNotApprover", err)
	}
	// DecideOwner rejects group origin even when IsOwner=true.
	ownerActive = true
	if _, err := gate.DecideOwner(ctx, id, "owner-1", core.OriginGroup, true); !errors.Is(err, hitl.ErrNotDirect) {
		t.Fatalf("DecideOwner in group err = %v, want ErrNotDirect", err)
	}
	// Direct DecideOwner succeeds when live IsOwner=true.
	if _, err := gate.DecideOwner(ctx, id, "owner-1", core.OriginDirect, true); err != nil {
		t.Fatalf("DecideOwner direct: %v", err)
	}

	// Second Require consumes approval and returns a valid sealed receipt.
	receipt, err := gate.Require(ctx, inv, "pc_exec: ls")
	if err != nil {
		t.Fatalf("second Require: %v", err)
	}
	if !receipt.Valid() {
		t.Fatal("expected valid ApprovalReceipt from ext.ApprovalGate.Require")
	}
}

func TestHITL_ExecutionComesFromToolDefNotToolName(t *testing.T) {
	ctx := context.Background()
	db, conv, turnA, _ := setupHITLDB(t)
	tenant := core.TenantID("tenant-beta")
	gate, err := hitl.New(hitl.Config{
		DB: db, Tenant: tenant,
		IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) { return true, nil },
		IsOwner:    func(context.Context, core.PrincipalID) (bool, error) { return true, nil },
		Now:        time.Now,
	})
	if err != nil {
		t.Fatal(err)
	}
	ownerProf := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}
	id, err := core.NewIdentity(tenant, ownerProf, "owner-1", core.TrustOwner, core.OriginDirect, conv, turnA)
	if err != nil {
		t.Fatal(err)
	}
	// A tool named like a legacy execution tool but not flagged is an ordinary tool.
	plain, err := gate.Create(ctx, hitl.Request{Identity: id, Call: core.ToolCall{ID: "c1", Name: "pc_exec", Args: []byte(`{}`)}})
	if err != nil {
		t.Fatal(err)
	}
	if plain.Request.Execution {
		t.Fatal("Execution inferred from tool name")
	}
	if _, err := gate.DecideOwner(ctx, plain.ID, "owner-1", core.OriginDirect, true); !errors.Is(err, hitl.ErrNotApprover) {
		t.Fatalf("DecideOwner on non-execution approval err = %v, want ErrNotApprover", err)
	}
	if _, err := gate.Decide(ctx, plain.ID, "approver-1", core.OriginDirect, true); err != nil {
		t.Fatalf("Decide non-execution: %v", err)
	}
	// A flagged tool, whatever its name, is execution: owner TTL, persisted, owner-only.
	exec, err := gate.Create(ctx, hitl.Request{Identity: id, Call: core.ToolCall{ID: "c2", Name: "custom_shell", Args: []byte(`{}`)}, Execution: true})
	if err != nil {
		t.Fatal(err)
	}
	if !exec.Request.Execution || exec.Request.TTL != hitl.OwnerTTL {
		t.Fatalf("execution approval = %+v, want Execution and OwnerTTL", exec.Request)
	}
	if _, err := gate.Decide(ctx, exec.ID, "approver-1", core.OriginDirect, true); !errors.Is(err, hitl.ErrNotApprover) {
		t.Fatalf("Decide on execution approval err = %v, want ErrNotApprover", err)
	}
	if _, err := gate.DecideOwner(ctx, exec.ID, "owner-1", core.OriginDirect, true); err != nil {
		t.Fatalf("DecideOwner execution: %v", err)
	}
}

func TestHITL_ParseCommandAcceptsFlattenedButtonReply(t *testing.T) {
	for text, want := range map[string]bool{
		"Aprobar (aprobar AB12)": true,
		"Denegar (denegar AB12)": false,
	} {
		code, approve, ok := hitl.ParseCommand(text)
		if !ok || code != "AB12" || approve != want {
			t.Fatalf("%q: %q %v %v", text, code, approve, ok)
		}
	}
	for _, text := range []string{"Aprobar (AB12)", "Sí (1)", "aprobar (x) y", "(aprobar AB12) extra"} {
		if _, _, ok := hitl.ParseCommand(text); ok {
			t.Fatalf("%q parsed as a command", text)
		}
	}
}
