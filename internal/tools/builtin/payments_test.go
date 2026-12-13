package builtin_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var payCfg = &config.Payments{
	Currency:       "COP",
	Methods:        []config.PaymentMethod{{ID: "nequi", Label: "Nequi", Instructions: "Pay to the number on the invoice."}},
	TrustedSenders: []string{"alertas@bank.example.test"},
}

func payProfile() core.Profile {
	return core.Profile{ID: "customer", TenantID: tenant, Kind: core.ProfileCustomer, Tools: []string{"payment_proof_submit"}}
}

func proofMessage(t *testing.T, db *sql.DB, id core.Identity, ref string) {
	t.Helper()
	parts, err := json.Marshal([]core.Part{{Attachment: &core.Attachment{Ref: ref, Name: ref + ".png", MIME: "image/png"}, Trust: core.TrustCustomer}})
	if err != nil {
		t.Fatal(err)
	}
	execSQL(t, db, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES (?, ?, ?, 'user', ?, ?)`,
		"m-"+ref, id.Conversation, id.Principal, string(parts), time.Now().UnixMilli())
}

func payRegistry(t *testing.T, db *sql.DB, events *[]string) *tools.Registry {
	t.Helper()
	r := tools.New()
	d := builtin.Deps{Tenant: tenant, DB: db, Payments: &builtin.Payments{Config: payCfg,
		Publish: func(_ context.Context, _ core.Identity, kind, ref string) { *events = append(*events, kind+":"+ref) }}}
	if err := builtin.Register(r, d); err != nil {
		t.Fatal(err)
	}
	return r
}

func payArgs() string {
	return `{"method":"nequi","amount":"125000","paid_at":"` + time.Now().UTC().Format("2006-01-02") + `","reference":"TX-1"}`
}

func TestPAY01_ToolOnlyQueuesAPendingReviewAndNeverConfirms(t *testing.T) {
	db := openDB(t)
	p := payProfile()
	id := identity(t, p, "customer-a", "chat-a", "turn-a", core.TrustCustomer)
	conversation(t, db, id, "webrelay")
	proofMessage(t, db, id, "media-1")
	var events []string
	r := payRegistry(t, db, &events)

	tl, ok := r.Get(id, p, "payment_proof_submit")
	if !ok {
		t.Fatal("tool not registered")
	}
	def := tl.Def()
	if def.Effect != core.EffectWriteInternal || def.MinTrust != core.TrustCustomer || def.AllowInJob || def.AllowInSubagent {
		t.Fatalf("tool contract changed: %+v", def)
	}

	res := invoke(t.Context(), t, r, p, id, "payment_proof_submit", payArgs(), false)
	if res.IsError || res.Trust != core.TrustSystem {
		t.Fatalf("result: %+v", res)
	}
	for _, banned := range []string{"confirmed.", "approved."} {
		if res.Content == banned {
			t.Fatal("the model was told the payment is confirmed")
		}
	}
	var status, priority, principal, conv string
	if err := db.QueryRow(`SELECT status, priority, principal_id, conversation_id FROM payment_reviews`).Scan(&status, &priority, &principal, &conv); err != nil {
		t.Fatal(err)
	}
	if status != "pending" || priority != "normal" || principal != "customer-a" || conv != "chat-a" {
		t.Fatalf("row: %s %s %s %s", status, priority, principal, conv)
	}
	if len(events) != 1 {
		t.Fatalf("events: %v", events)
	}

	// The model cannot choose the status, priority or identity.
	for _, extra := range []string{"status", "priority", "principal", "conversation_id", "decided_by"} {
		args := `{"method":"nequi","amount":"1","paid_at":"2030-01-01","` + extra + `":"confirmed"}`
		res := invoke(t.Context(), t, r, p, id, "payment_proof_submit", args, false)
		if !res.IsError {
			t.Fatalf("extra argument %q accepted", extra)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows=%d %v", n, err)
	}
}

func TestPAY01_ToolIsAbsentWithoutPaymentsConfigOrDatabase(t *testing.T) {
	db := openDB(t)
	for name, d := range map[string]builtin.Deps{
		"no payments block": {Tenant: tenant, DB: db},
		"nil config":        {Tenant: tenant, DB: db, Payments: &builtin.Payments{}},
		"no database":       {Tenant: tenant, Payments: &builtin.Payments{Config: payCfg}},
	} {
		list, err := builtin.Tools(d)
		if err != nil {
			t.Fatal(err)
		}
		for _, tl := range list {
			if tl.Def().Name == "payment_proof_submit" {
				t.Errorf("%s: tool registered", name)
			}
		}
	}
}

func TestPAY01_ToolRefusesUntrustedCallers(t *testing.T) {
	db := openDB(t)
	p := core.Profile{ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Tools: []string{"payment_proof_submit"}}
	id := identity(t, p, "guest", "chat-g", "turn-g", core.TrustUntrusted)
	conversation(t, db, id, "webrelay")
	proofMessage(t, db, id, "media-g")
	var events []string
	r := payRegistry(t, db, &events)
	if tl, ok := r.Get(id, p, "payment_proof_submit"); ok {
		_, err := tl.Call(t.Context(), core.Invocation{Identity: id, CallID: "c", Args: json.RawMessage(payArgs())})
		if !errors.Is(err, core.ErrPermissionDenied) {
			t.Fatalf("untrusted caller: %v", err)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rows=%d %v", n, err)
	}
}

func TestPAY06_ToolRejectsProofFromAnotherConversation(t *testing.T) {
	db := openDB(t)
	p := payProfile()
	mine := identity(t, p, "customer-a", "chat-a", "turn-a", core.TrustCustomer)
	theirs := identity(t, p, "customer-b", "chat-b", "turn-b", core.TrustCustomer)
	conversation(t, db, mine, "webrelay")
	conversation(t, db, theirs, "webrelay")
	proofMessage(t, db, theirs, "media-of-b")
	var events []string
	r := payRegistry(t, db, &events)
	args := `{"method":"nequi","amount":"125000","paid_at":"` + time.Now().UTC().Format("2006-01-02") + `","proof_ref":"media-of-b"}`
	res := invoke(t.Context(), t, r, p, mine, "payment_proof_submit", args, false)
	if !res.IsError {
		t.Fatalf("a proof from another conversation was accepted: %+v", res)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews`).Scan(&n); err != nil || n != 0 || len(events) != 0 {
		t.Fatalf("rows=%d events=%v %v", n, events, err)
	}
}

func TestPAY08_DuplicateProofPublishesOnlyOneReviewEvent(t *testing.T) {
	db := openDB(t)
	p := payProfile()
	id := identity(t, p, "customer-a", "chat-a", "turn-a", core.TrustCustomer)
	conversation(t, db, id, "webrelay")
	proofMessage(t, db, id, "media-1")
	var events []string
	r := payRegistry(t, db, &events)
	for i := 0; i < 3; i++ {
		if res := invoke(t.Context(), t, r, p, id, "payment_proof_submit", payArgs(), false); res.IsError {
			t.Fatalf("call %d: %+v", i, res)
		}
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews`).Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows=%d %v", n, err)
	}
	if len(events) != 1 {
		t.Fatalf("a duplicate proof must not publish again: %v", events)
	}
}
