package core

import (
	"testing"
	"time"
)

func testReceipt(t *testing.T, tenant TenantID) ApprovalReceipt {
	t.Helper()
	prof := Profile{ID: "owner", TenantID: tenant, Kind: ProfileOwner}
	id, err := NewIdentity(tenant, prof, "owner-1", TrustOwner, OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	r, err := NewApprovalReceipt("apr-1", id, "call-1", "hash-1", "owner-1", time.Now().UTC())
	if err != nil {
		t.Fatalf("NewApprovalReceipt: %v", err)
	}
	return r
}

func TestApprovalReceipt_AlteredTenantCopyRejected(t *testing.T) {
	r := testReceipt(t, "tenant-b")
	forged := r // copy, then retarget to another tenant
	forged.tenant = "tenant-a"
	if forged.Valid() {
		t.Fatalf("receipt with altered tenant must not be Valid()")
	}
	msg := OutboundMessage{TenantID: "tenant-a", Text: "x"}
	if SealApproved(msg, forged, "call-1", "hash-1").IsApproved() {
		t.Fatalf("altered-tenant receipt must not approve a message")
	}
}

func TestSealApproved_ReceiptBoundToMessage(t *testing.T) {
	r := testReceipt(t, "tenant-a")
	msg := OutboundMessage{TenantID: "tenant-a", Text: "x"}
	if !SealApproved(msg, r, "call-1", "hash-1").IsApproved() {
		t.Fatalf("matching receipt must approve")
	}
	if SealApproved(msg, r, "call-2", "hash-1").IsApproved() {
		t.Fatalf("receipt for a different call must not approve")
	}
	if SealApproved(msg, r, "call-1", "hash-2").IsApproved() {
		t.Fatalf("receipt for different args must not approve")
	}
	if SealApproved(OutboundMessage{Text: "x"}, r, "call-1", "hash-1").IsApproved() {
		t.Fatalf("message without tenant must not be approved")
	}
}

func TestIdentity_EmptyOriginRejected(t *testing.T) {
	prof := Profile{ID: "p", TenantID: "tenant-a", Kind: ProfileOwner}
	id, err := NewIdentity("tenant-a", prof, "u", TrustOwner, OriginDirect, "c", "t")
	if err != nil {
		t.Fatal(err)
	}
	id.Origin = ""
	if id.Valid() {
		t.Fatalf("Identity with empty origin must not be Valid()")
	}
}
