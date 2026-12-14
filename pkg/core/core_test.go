package core_test

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestCoreIdentity_ClampsTrustToProfileKind(t *testing.T) {
	cases := []struct {
		name     string
		kind     core.ProfileKind
		rawTrust core.Trust
		want     core.Trust
	}{
		{
			name:     "owner on public profile clamped to customer",
			kind:     core.ProfilePublic,
			rawTrust: core.TrustOwner,
			want:     core.TrustCustomer,
		},
		{
			name:     "system on public profile clamped to customer",
			kind:     core.ProfilePublic,
			rawTrust: core.TrustSystem,
			want:     core.TrustCustomer,
		},
		{
			name:     "stranger on public profile stays untrusted",
			kind:     core.ProfilePublic,
			rawTrust: core.TrustUntrusted,
			want:     core.TrustUntrusted,
		},
		{
			name:     "staff on customer profile clamped to customer",
			kind:     core.ProfileCustomer,
			rawTrust: core.TrustStaff,
			want:     core.TrustCustomer,
		},
		{
			name:     "owner on staff profile clamped to staff",
			kind:     core.ProfileStaff,
			rawTrust: core.TrustOwner,
			want:     core.TrustStaff,
		},
		{
			name:     "staff on staff profile stays staff",
			kind:     core.ProfileStaff,
			rawTrust: core.TrustStaff,
			want:     core.TrustStaff,
		},
		{
			name:     "owner on owner profile stays owner",
			kind:     core.ProfileOwner,
			rawTrust: core.TrustOwner,
			want:     core.TrustOwner,
		},
		{
			name:     "system on owner profile clamped to owner",
			kind:     core.ProfileOwner,
			rawTrust: core.TrustSystem,
			want:     core.TrustOwner,
		},
		{
			name:     "out-of-range raw trust on owner profile clamped to owner",
			kind:     core.ProfileOwner,
			rawTrust: core.Trust(99),
			want:     core.TrustOwner,
		},
		{
			name:     "empty profile kind fails closed to untrusted",
			kind:     "",
			rawTrust: core.TrustOwner,
			want:     core.TrustUntrusted,
		},
		{
			name:     "unknown profile kind fails closed to untrusted",
			kind:     core.ProfileKind("superuser"),
			rawTrust: core.TrustSystem,
			want:     core.TrustUntrusted,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prof := core.Profile{
				ID:       "p1",
				TenantID: "tenant-a",
				Kind:     tc.kind,
			}
			id, err := core.NewIdentity("tenant-a", prof, "user-1", tc.rawTrust, core.OriginDirect, "conv-1", "turn-1")
			if err != nil {
				t.Fatalf("NewIdentity returned unexpected error: %v", err)
			}
			if id.Trust != tc.want {
				t.Fatalf("Trust = %v (%d), want %v (%d)", id.Trust, id.Trust, tc.want, tc.want)
			}
			if id.EffectiveTrust() != tc.want {
				t.Fatalf("EffectiveTrust() = %v, want %v", id.EffectiveTrust(), tc.want)
			}
		})
	}

	// Reject mismatched tenant, invalid tenant ID, empty profile/principal, or bad origin.
	badCases := []struct {
		name      string
		tenant    core.TenantID
		prof      core.Profile
		principal core.PrincipalID
		origin    core.TurnOrigin
	}{
		{"empty tenant", "", core.Profile{ID: "p1", TenantID: ""}, "u1", core.OriginDirect},
		{"uppercase tenant", "TenantA", core.Profile{ID: "p1", TenantID: "TenantA"}, "u1", core.OriginDirect},
		{"traversal tenant", "../etc", core.Profile{ID: "p1", TenantID: "../etc"}, "u1", core.OriginDirect},
		{"tenant mismatch", "tenant-a", core.Profile{ID: "p1", TenantID: "tenant-b"}, "u1", core.OriginDirect},
		{"empty profile id", "tenant-a", core.Profile{ID: "", TenantID: "tenant-a"}, "u1", core.OriginDirect},
		{"empty principal", "tenant-a", core.Profile{ID: "p1", TenantID: "tenant-a"}, "", core.OriginDirect},
		{"empty origin", "tenant-a", core.Profile{ID: "p1", TenantID: "tenant-a"}, "u1", core.TurnOrigin("")},
		{"invalid origin", "tenant-a", core.Profile{ID: "p1", TenantID: "tenant-a"}, "u1", core.TurnOrigin("bogus")},
	}
	for _, tc := range badCases {
		t.Run("reject_"+tc.name, func(t *testing.T) {
			_, err := core.NewIdentity(tc.tenant, tc.prof, tc.principal, core.TrustOwner, tc.origin, "c1", "t1")
			if !errors.Is(err, core.ErrInvalidIdentity) {
				t.Fatalf("err = %v, want ErrInvalidIdentity", err)
			}
		})
	}
}

func TestCoreEffectAndDecision_FailClosedZeroValues(t *testing.T) {
	var zeroEffect core.Effect
	if zeroEffect != core.EffectExternal {
		t.Fatalf("zero Effect = %v, want EffectExternal (most restricted)", zeroEffect)
	}
	if !zeroEffect.RequiresApprovalWhenTainted() {
		t.Fatalf("zero Effect must require approval when tainted")
	}
	if zeroEffect.Parallelizable() {
		t.Fatalf("zero Effect must not be parallelizable")
	}
	if core.EffectWriteSensitive.RequiresApprovalWhenTainted() != true {
		t.Fatalf("EffectWriteSensitive must require approval when tainted")
	}
	if core.EffectWriteInternal.RequiresApprovalWhenTainted() != false {
		t.Fatalf("EffectWriteInternal should not require approval solely from effect class")
	}
	if core.EffectRead.Parallelizable() != true {
		t.Fatalf("EffectRead should be parallelizable")
	}
	if unknownEff := core.Effect(99); !unknownEff.RequiresApprovalWhenTainted() || unknownEff.Parallelizable() {
		t.Fatalf("out-of-range Effect must fail closed")
	}

	var zeroDecision core.Decision
	if zeroDecision != core.Deny {
		t.Fatalf("zero Decision = %v, want Deny", zeroDecision)
	}
	if zeroDecision.Allowed() {
		t.Fatalf("zero Decision must not be allowed")
	}
	if unknownDec := core.Decision(99); unknownDec.Allowed() || unknownDec.String() != "deny" {
		t.Fatalf("out-of-range Decision must fail closed to deny")
	}

	var zeroTrust core.Trust
	if zeroTrust != core.TrustUntrusted {
		t.Fatalf("zero Trust = %v, want TrustUntrusted", zeroTrust)
	}
	var zeroKind core.ProfileKind
	if core.ProfileMaxTrust(zeroKind) != core.TrustUntrusted {
		t.Fatalf("zero ProfileKind max trust = %v, want TrustUntrusted", core.ProfileMaxTrust(zeroKind))
	}

	// Parsing invalid strings must fail closed.
	if eff, err := core.ParseEffect("write"); err == nil || eff != core.EffectExternal {
		t.Fatalf("ParseEffect(legacy write) = (%v, %v), want (EffectExternal, err)", eff, err)
	}
	if dec, err := core.ParseDecision("permit"); err == nil || dec != core.Deny {
		t.Fatalf("ParseDecision(bogus) = (%v, %v), want (Deny, err)", dec, err)
	}
	if tr, err := core.ParseTrust("guest"); err == nil || tr != core.TrustUntrusted {
		t.Fatalf("ParseTrust(legacy guest) = (%v, %v), want (TrustUntrusted, err)", tr, err)
	}
}

func TestOutbound_CannotSetApprovedWithoutReceipt(t *testing.T) {
	// Zero value must be unapproved.
	msg := core.OutboundMessage{
		IdempotencyKey: "k1",
		Channel:        "fake",
		Account:        "acct1",
		ChatID:         "chat1",
		TenantID:       "tenant-a",
		Text:           "hello",
	}
	if msg.IsApproved() {
		t.Fatalf("new OutboundMessage must not be approved")
	}

	// JSON unmarshaling an "approved": true field cannot bypass the unexported seal.
	var fromJSON core.OutboundMessage
	if err := json.Unmarshal([]byte(`{"TenantID":"tenant-a","Text":"hi","approved":true,"Approved":true}`), &fromJSON); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if fromJSON.IsApproved() {
		t.Fatalf("JSON unmarshaling must not set OutboundMessage.approved")
	}

	// Zero ApprovalReceipt cannot approve.
	if sealed := core.SealApproved(msg, core.ApprovalReceipt{}, "call-1", "h"); sealed.IsApproved() {
		t.Fatalf("zero ApprovalReceipt must not approve OutboundMessage")
	}

	// A receipt forged through JSON cannot approve: its fields are unexported.
	var forged core.ApprovalReceipt
	if err := json.Unmarshal([]byte(`{"ApprovalID":"apr-1","Tenant":"tenant-a","Profile":"owner","Principal":"owner-1","Turn":"turn-1","CallID":"call-1","ArgsHash":"deadbeef","Approver":"owner-1"}`), &forged); err != nil {
		t.Fatalf("unmarshal forged receipt: %v", err)
	}
	if forged.Valid() {
		t.Fatalf("forged ApprovalReceipt must not report Valid()")
	}
	if sealed := core.SealApproved(msg, forged, "call-1", "deadbeef"); sealed.IsApproved() {
		t.Fatalf("forged ApprovalReceipt must not approve OutboundMessage")
	}

	// Valid receipt for tenant-b must NOT approve a message for tenant-a.
	profB := core.Profile{ID: "owner", TenantID: "tenant-b", Kind: core.ProfileOwner}
	idB, err := core.NewIdentity("tenant-b", profB, "owner-b", core.TrustOwner, core.OriginDirect, "conv-b", "turn-b")
	if err != nil {
		t.Fatalf("NewIdentity tenant-b: %v", err)
	}
	receiptB, err := core.NewApprovalReceipt("apr-b", idB, "call-b", "hash-b", "owner-b", time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalReceipt tenant-b: %v", err)
	}
	if sealed := core.SealApproved(msg, receiptB, "call-b", "hash-b"); sealed.IsApproved() {
		t.Fatalf("foreign tenant receipt must not approve OutboundMessage")
	}

	// Valid receipt for tenant-a approves the message.
	profA := core.Profile{ID: "owner", TenantID: "tenant-a", Kind: core.ProfileOwner}
	idA, err := core.NewIdentity("tenant-a", profA, "owner-a", core.TrustOwner, core.OriginDirect, "conv-a", "turn-a")
	if err != nil {
		t.Fatalf("NewIdentity tenant-a: %v", err)
	}
	receiptA, err := core.NewApprovalReceipt("apr-a", idA, "call-a", "hash-a", "owner-a", time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalReceipt tenant-a: %v", err)
	}
	approved := core.SealApproved(msg, receiptA, "call-a", "hash-a")
	if !approved.IsApproved() {
		t.Fatalf("valid matching ApprovalReceipt must approve OutboundMessage")
	}

	// Re-sealing an already approved message with an invalid receipt must fail closed back to false.
	if revoked := core.SealApproved(approved, core.ApprovalReceipt{}, "call-a", "hash-a"); revoked.IsApproved() {
		t.Fatalf("SealApproved with invalid receipt must clear approved flag")
	}
}

func TestIdentity_RelativeTaintAndSenderDir(t *testing.T) {
	ownerProf := core.Profile{ID: "owner", TenantID: "shop-1", Kind: core.ProfileOwner}
	ownerID, err := core.NewIdentity("shop-1", ownerProf, "owner-1", core.TrustOwner, core.OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatalf("NewIdentity owner: %v", err)
	}

	staffProf := core.Profile{ID: "staff", TenantID: "shop-1", Kind: core.ProfileStaff}
	staffID, err := core.NewIdentity("shop-1", staffProf, "staff-1", core.TrustStaff, core.OriginDirect, "c2", "t2")
	if err != nil {
		t.Fatalf("NewIdentity staff: %v", err)
	}

	// Relative taint checks.
	if !ownerID.Taints(core.TrustUntrusted) || !ownerID.Taints(core.TrustCustomer) || !ownerID.Taints(core.TrustStaff) {
		t.Fatalf("untrusted, customer, and staff content must taint owner turns")
	}
	if ownerID.Taints(core.TrustOwner) || ownerID.Taints(core.TrustSystem) {
		t.Fatalf("owner and system content must not taint owner turns")
	}
	if !staffID.Taints(core.TrustUntrusted) || !staffID.Taints(core.TrustCustomer) {
		t.Fatalf("untrusted and customer content must taint staff turns")
	}
	if staffID.Taints(core.TrustStaff) || staffID.Taints(core.TrustOwner) || staffID.Taints(core.TrustSystem) {
		t.Fatalf("staff, owner, and system content must not taint staff turns")
	}

	// SenderDir binds Tenant + Profile + Principal without concatenation ambiguity.
	d1 := core.SenderDir("a", "bc", "d")
	d2 := core.SenderDir("ab", "c", "d")
	d3 := core.SenderDir("a", "bc", "d")
	if d1 == d2 {
		t.Fatalf("SenderDir collided across ambiguous boundary: %q", d1)
	}
	if d1 != d3 || len(d1) != 32 {
		t.Fatalf("SenderDir stability/length check failed: %q vs %q", d1, d3)
	}
}

func TestToolDef_CloneIsolatesSchema(t *testing.T) {
	orig := core.ToolDef{
		Name:   "lookup",
		Schema: json.RawMessage(`{"type":"object"}`),
		Effect: core.EffectRead,
	}
	cp := orig.Clone()
	cp.Schema[0] = '['
	if string(orig.Schema) != `{"type":"object"}` {
		t.Fatalf("mutating cloned ToolDef.Schema mutated original: %s", orig.Schema)
	}
}

// TestToolDef_ExecutionFlagDefaultsFalseAndSurvivesClone pins the additive
// Execution field: ordinary tools are not host-execution tools by default.
func TestToolDef_ExecutionFlagDefaultsFalseAndSurvivesClone(t *testing.T) {
	var zero core.ToolDef
	if zero.Execution {
		t.Fatal("zero ToolDef must not be an execution tool")
	}
	if !(core.ToolDef{Name: "x", Execution: true}).Clone().Execution {
		t.Fatal("Clone dropped Execution")
	}
}

func TestOutboundMessage_InteractiveZeroValueAndJSON(t *testing.T) {
	var zero core.OutboundMessage
	if zero.Interactive != nil {
		t.Fatal("zero OutboundMessage must have nil Interactive")
	}
	msg := core.OutboundMessage{
		TenantID: "acme",
		Channel:  "cloudapi",
		Account:  "main",
		ChatID:   "573001112233",
		Interactive: &core.Interactive{
			Kind: "buttons",
			Body: "Choose one",
			Buttons: []core.InteractiveButton{
				{ID: "opt_1", Title: "Option 1"},
			},
		},
	}
	raw, err := json.Marshal(msg)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	var decoded core.OutboundMessage
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if decoded.Interactive == nil || decoded.Interactive.Kind != "buttons" || len(decoded.Interactive.Buttons) != 1 {
		t.Fatalf("unexpected decoded interactive: %+v", decoded.Interactive)
	}
}
