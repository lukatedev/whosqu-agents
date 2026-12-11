package ext

import "testing"

func TestBillingMode_ZeroAndUnknownFailClosed(t *testing.T) {
	var zero PlanSpec
	if zero.ClientManagesKeys() {
		t.Fatal("zero PlanSpec must not let a client manage keys")
	}
	if zero.ClientMayEdit("name") {
		t.Fatal("nil ClientAllowedSettings must allow nothing")
	}
	if BillingMode("").Valid() || BillingMode("BYOK").Valid() || BillingMode("free").Valid() {
		t.Fatal("zero or unknown billing modes must be invalid")
	}
	for _, m := range []BillingMode{"", "BYOK", "free", "studio-hosted", " byok"} {
		if (PlanSpec{BillingMode: m}).ClientManagesKeys() {
			t.Errorf("mode %q must fail closed", m)
		}
	}
	if string(BillingBYOK) != "byok" || string(BillingStudioHosted) != "studio_hosted" {
		t.Fatal("billing mode wire values changed")
	}
	if !BillingBYOK.Valid() || !BillingStudioHosted.Valid() {
		t.Fatal("known modes must be valid")
	}
	if !(PlanSpec{BillingMode: BillingBYOK}).ClientManagesKeys() {
		t.Fatal("byok must let a client manage keys")
	}
	if (PlanSpec{BillingMode: BillingStudioHosted}).ClientManagesKeys() {
		t.Fatal("studio_hosted must not let a client manage keys")
	}
}

func TestClientMayEdit_ExactMatchOnly(t *testing.T) {
	p := PlanSpec{ClientAllowedSettings: []string{"name", "tone"}}
	if !p.ClientMayEdit("tone") || p.ClientMayEdit("Tone") || p.ClientMayEdit("phone") || p.ClientMayEdit("") {
		t.Fatal("ClientMayEdit must match exact names only")
	}
}
