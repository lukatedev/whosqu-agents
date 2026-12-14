package builtin_test

import (
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func ownerProfile(tn core.TenantID) core.Profile {
	return core.Profile{ID: "owner", TenantID: tn, Kind: core.ProfileOwner,
		Tools: []string{"owner_business_summary", "owner_pending_items", "owner_sales_report"}}
}

func ownerID(t *testing.T, tn core.TenantID, trust core.Trust) core.Identity {
	t.Helper()
	id, err := core.NewIdentity(tn, ownerProfile(tn), "owner-1", trust, core.OriginDirect, "owner-chat", "owner-turn")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func ownerRegistry(t *testing.T, tn core.TenantID, db *sql.DB) *tools.Registry {
	t.Helper()
	r := tools.New()
	if err := builtin.Register(r, builtin.Deps{Tenant: tn, DB: db}); err != nil {
		t.Fatal(err)
	}
	return r
}

// seedBusiness inserts a known business state. scale multiplies the counts so two
// tenants can be told apart.
func seedBusiness(t *testing.T, db *sql.DB, prefix string, scale int) {
	t.Helper()
	now := time.Now().UnixMilli()
	old := time.Now().AddDate(0, 0, -40).UnixMilli()
	for i := 0; i < scale; i++ {
		c := prefix + "-conv-" + string(rune('a'+i))
		execSQL(t, db, "INSERT INTO contacts (id, display_name, trust, created_at) VALUES (?, 'Maria Perez', 'customer', ?)", prefix+"-c"+c, now)
		execSQL(t, db, "INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', ?, ?)", "573001234567"+c, prefix+"-c"+c)
		execSQL(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
			VALUES (?, 'whatsapp', 'a', ?, 'customer', ?, ?, ?)`, c, "573001234567"+c, prefix+"-c"+c, now, now)
		execSQL(t, db, "INSERT INTO messages (id, conversation_id, role, parts_json, created_at) VALUES (?, ?, 'user', '[]', ?)", c+"-u", c, now)
		execSQL(t, db, "INSERT INTO messages (id, conversation_id, role, parts_json, created_at) VALUES (?, ?, 'assistant', '[]', ?)", c+"-a", c, now)
		execSQL(t, db, "INSERT INTO messages (id, conversation_id, role, parts_json, created_at) VALUES (?, ?, 'user', '[]', ?)", c+"-old", c, old)
		execSQL(t, db, "INSERT INTO handoffs (conversation_id, cause, started_at) VALUES (?, 'escalation', ?)", c, now-90*60_000)
		execSQL(t, db, `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, proof_ref, priority, paid_at, created_at)
			VALUES (?, ?, 'customer', ?, 'nequi', 12500000, 'COP', '', ?, ?, ?)`, "pay-p-"+c, c, prefix+"-c"+c, map[bool]string{true: "high", false: "normal"}[i == 0], now, now-30*60_000)
		execSQL(t, db, `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, proof_ref, status, paid_at, created_at, decided_at, decided_by)
			VALUES (?, ?, 'customer', ?, 'nequi', 5000, 'USD', '', 'confirmed', ?, ?, ?, 'owner')`, "pay-c-"+c, c, prefix+"-c"+c, now, now, now)
		execSQL(t, db, `INSERT INTO turns (id, conversation_id, state, started_at) VALUES (?, ?, 'running', ?)`, c+"-t", c, now)
		execSQL(t, db, `INSERT INTO approvals (id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, requested_by, expires_at, created_at)
			VALUES (?, ?, 'call', 'customer', ?, 'send_message', '{"to":"573001234567"}', 'h', 'x', ?, ?)`, "appr-"+c, c+"-t", prefix+"-c"+c, now+3_600_000, now-10*60_000)
	}
	execSQL(t, db, `INSERT INTO usage (day, profile_id, model, purpose, cost_micro_usd, price_date, created_at) VALUES ('2026-12-13', 'customer', 'm', 'turn', ?, 'd', ?)`, 1_500_000*int64(scale), now)
	execSQL(t, db, `INSERT INTO usage (day, profile_id, model, purpose, cost_micro_usd, price_date, created_at) VALUES ('2026-10-01', 'customer', 'm', 'turn', 9000000, 'd', ?)`, old)
}

func callOwner(t *testing.T, r *tools.Registry, id core.Identity, tn core.TenantID, name, args string) (core.ToolResult, error) {
	t.Helper()
	tl, ok := r.Get(id, ownerProfile(tn), name)
	if !ok {
		t.Fatalf("%s not registered", name)
	}
	return tl.Call(t.Context(), core.Invocation{Identity: id, CallID: name, Args: json.RawMessage(args)})
}

func TestOwnerExec_SummaryCountsTenantOnly(t *testing.T) {
	db := openDB(t)
	seedBusiness(t, db, "x", 3)
	r := ownerRegistry(t, tenant, db)
	res, err := callOwner(t, r, ownerID(t, tenant, core.TrustOwner), tenant, "owner_business_summary", `{"period":"7d"}`)
	if err != nil || res.IsError {
		t.Fatalf("%v %+v", err, res)
	}
	var s map[string]any
	if err := json.Unmarshal([]byte(res.Content), &s); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{"conversations_active": 3, "messages_inbound": 3, "messages_outbound": 3, "new_contacts": 3,
		"handoffs_open": 3, "approvals_pending": 3, "payments_pending": 3, "payments_priority": 1, "payments_confirmed_in_period": 3}
	for k, v := range want {
		if got, _ := s[k].(float64); got != v {
			t.Errorf("%s = %v, want %v (%s)", k, s[k], v, res.Content)
		}
	}
	if s["model_cost_usd"] != "4.500000" {
		t.Errorf("cost %v: the 40-day-old row must be out", s["model_cost_usd"])
	}
	amts, _ := json.Marshal(s["payments_confirmed_amounts"])
	if string(amts) != `[{"amount":"150.00","currency":"USD"}]` {
		t.Errorf("amounts %s", amts)
	}
	if res.Trust != core.TrustSystem {
		t.Errorf("trust %v", res.Trust)
	}
	// The 40-day-old inbound message is outside 30d too, inside nothing shorter.
	res, err = callOwner(t, r, ownerID(t, tenant, core.TrustOwner), tenant, "owner_business_summary", `{"period":"30d"}`)
	if err != nil || !strings.Contains(res.Content, `"messages_inbound":3`) {
		t.Fatalf("30d: %v %s", err, res.Content)
	}
	for _, bad := range []string{`{"period":"1y"}`, `{}`, `{"period":"7d","tenant":"other"}`} {
		res, err := callOwner(t, r, ownerID(t, tenant, core.TrustOwner), tenant, "owner_business_summary", bad)
		if err == nil && !res.IsError {
			t.Errorf("%s accepted: %s", bad, res.Content)
		}
	}
}

func TestOwnerExec_DeniedBelowOwnerTrust(t *testing.T) {
	db := openDB(t)
	seedBusiness(t, db, "x", 1)
	r := ownerRegistry(t, tenant, db)
	for _, trust := range []core.Trust{core.TrustUntrusted, core.TrustCustomer, core.TrustStaff} {
		for _, name := range []string{"owner_business_summary", "owner_pending_items"} {
			args := "{}"
			if name == "owner_business_summary" {
				args = `{"period":"today"}`
			}
			id := ownerID(t, tenant, trust)
			if tl, ok := r.Get(id, ownerProfile(tenant), name); ok {
				if _, err := tl.Call(t.Context(), core.Invocation{Identity: id, CallID: "c", Args: json.RawMessage(args)}); !errors.Is(err, core.ErrPermissionDenied) {
					t.Errorf("%s at %v: %v", name, trust, err)
				}
			}
		}
	}
	for _, name := range []string{"owner_business_summary", "owner_pending_items"} {
		def, _ := r.Def(name)
		if def.Effect != core.EffectRead || def.MinTrust != core.TrustOwner || def.AllowInJob || def.AllowInSubagent || def.AlwaysApprove {
			t.Errorf("%s contract: %+v", name, def)
		}
	}
}

func TestOwnerExec_NoContactPIIInOutput(t *testing.T) {
	db := openDB(t)
	seedBusiness(t, db, "x", 2)
	r := ownerRegistry(t, tenant, db)
	id := ownerID(t, tenant, core.TrustOwner)
	for name, args := range map[string]string{"owner_business_summary": `{"period":"30d"}`, "owner_pending_items": "{}"} {
		res, err := callOwner(t, r, id, tenant, name, args)
		if err != nil || res.IsError {
			t.Fatalf("%s: %v %+v", name, err, res)
		}
		for _, banned := range []string{"Maria", "Perez", "573001234567", "send_message\":\"to", "x-cx-conv"} {
			if strings.Contains(res.Content, banned) {
				t.Errorf("%s leaks %q: %s", name, banned, res.Content)
			}
		}
	}
	res, _ := callOwner(t, r, id, tenant, "owner_pending_items", "{}")
	var p struct {
		Payments  []map[string]any `json:"payment_reviews"`
		Handoffs  []map[string]any `json:"open_handoffs"`
		Approvals []map[string]any `json:"pending_approvals"`
	}
	if err := json.Unmarshal([]byte(res.Content), &p); err != nil {
		t.Fatal(err)
	}
	if len(p.Payments) != 2 || len(p.Handoffs) != 2 || len(p.Approvals) != 2 {
		t.Fatalf("lists: %s", res.Content)
	}
	if p.Payments[0]["priority"] != "high" || p.Payments[0]["amount"] != "125000.00" || p.Payments[0]["age_minutes"] != float64(30) {
		t.Errorf("payment order/shape: %v", p.Payments[0])
	}
	if p.Handoffs[0]["age_minutes"] != float64(90) || p.Handoffs[0]["reason"] != "escalation" || p.Approvals[0]["tool"] != "send_message" {
		t.Errorf("shape: %s", res.Content)
	}
}

func TestOwnerExec_PendingItemsCappedAtTen(t *testing.T) {
	db := openDB(t)
	seedBusiness(t, db, "x", 12)
	r := ownerRegistry(t, tenant, db)
	res, err := callOwner(t, r, ownerID(t, tenant, core.TrustOwner), tenant, "owner_pending_items", "{}")
	if err != nil {
		t.Fatal(err)
	}
	var p map[string][]any
	if err := json.Unmarshal([]byte(res.Content), &p); err != nil {
		t.Fatal(err)
	}
	for k, v := range p {
		if len(v) != 10 {
			t.Errorf("%s has %d items", k, len(v))
		}
	}
}

func TestOwnerExec_TenantIsolation(t *testing.T) {
	const ta, tb core.TenantID = "tenant-a", "tenant-b"
	dbA, dbB := openDB(t), openDB(t)
	seedBusiness(t, dbA, "a", 1)
	seedBusiness(t, dbB, "b", 4)
	ra, rb := ownerRegistry(t, ta, dbA), ownerRegistry(t, tb, dbB)
	idA, idB := ownerID(t, ta, core.TrustOwner), ownerID(t, tb, core.TrustOwner)

	for _, c := range []struct {
		r    *tools.Registry
		id   core.Identity
		tn   core.TenantID
		conv string
		n    string
	}{{ra, idA, ta, "a-conv-", `"conversations_active":1`}, {rb, idB, tb, "b-conv-", `"conversations_active":4`}} {
		res, err := callOwner(t, c.r, c.id, c.tn, "owner_business_summary", `{"period":"today"}`)
		if err != nil || !strings.Contains(res.Content, c.n) {
			t.Fatalf("%s: %v %s", c.tn, err, res.Content)
		}
		pend, err := callOwner(t, c.r, c.id, c.tn, "owner_pending_items", "{}")
		if err != nil {
			t.Fatal(err)
		}
		other := map[string]string{"a-conv-": "b-conv-", "b-conv-": "a-conv-"}[c.conv]
		if strings.Contains(pend.Content, other) || !strings.Contains(pend.Content, c.conv) {
			t.Errorf("%s pending mixes tenants: %s", c.tn, pend.Content)
		}
	}
	// An identity of tenant B cannot drive the tools of tenant A, even with a B-valid profile.
	tl, ok := ra.Get(idA, ownerProfile(ta), "owner_business_summary")
	if !ok {
		t.Fatal("not registered")
	}
	if _, err := tl.Call(t.Context(), core.Invocation{Identity: idB, CallID: "c", Args: json.RawMessage(`{"period":"today"}`)}); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("cross-tenant call: %v", err)
	}
}
