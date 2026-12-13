package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type payEnv struct {
	srv                               *Server
	eng                               *engine.Engine
	studio, scopedA, scopedB, clientA string
	clientB                           string
	reviewA                           string // pending review of tenant-a
	mu                                sync.Mutex
	events                            []bus.Event
}

func (e *payEnv) do(tok, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func (e *payEnv) kinds() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, ev := range e.events {
		out = append(out, ev.Kind+":"+ev.Reason)
	}
	return out
}

const payYAML = "name: tenant-a\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: customer\npayments:\n  currency: COP\n  methods:\n    - id: nequi\n      label: Nequi\n  trusted_senders:\n    - alertas@bank.example.test\n"

func setupPayments(t *testing.T) *payEnv {
	t.Helper()
	home, eng, srv := setupTwoTenantEngine(t)
	dir, err := home.TenantDir("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(payYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	e := &payEnv{srv: srv, eng: eng}
	mk := func(name, role, scope string) string {
		t.Helper()
		var tok string
		var err error
		if scope == "" {
			_, tok, err = CreateToken(t.Context(), eng.Store().Engine(), name, role)
		} else {
			_, tok, err = CreateScopedToken(t.Context(), eng.Store().Engine(), name, role, scope)
		}
		if err != nil {
			t.Fatal(err)
		}
		return tok
	}
	e.studio = mk("root", RoleStudio, "")
	e.scopedA = mk("studio-a", RoleStudio, "tenant-a")
	e.scopedB = mk("studio-b", RoleStudio, "tenant-b")
	e.clientA = mk("client-a", RoleClient, "tenant-a")
	e.clientB = mk("client-b", RoleClient, "tenant-b")
	eng.Events().Subscribe(func(ev bus.Event) {
		e.mu.Lock()
		e.events = append(e.events, ev)
		e.mu.Unlock()
	})

	db, rel, err := eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	for _, q := range []string{
		"INSERT INTO contacts (id, created_at) VALUES ('alice', 1)",
		"INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'a', 'x', 'customer', 'alice', 1, 1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	part, _ := json.Marshal([]core.Part{{Attachment: &core.Attachment{Ref: "media-1", Name: "p.png", MIME: "image/png"}, Trust: core.TrustCustomer}})
	if _, err := db.Exec("INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES ('m1', 'c1', 'alice', 'user', ?, 1)", string(part)); err != nil {
		t.Fatal(err)
	}
	p := core.Profile{ID: "customer", TenantID: "tenant-a", Kind: core.ProfileCustomer}
	id, err := core.NewIdentity("tenant-a", p, "alice", core.TrustCustomer, core.OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	a, err := home.LoadAgent("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	r, _, err := payments.New(db).Submit(t.Context(), a.Payments, payments.Submission{
		Identity: id, Method: "nequi", Amount: "125000", Currency: "COP", Reference: "TX-9981", PaidAt: time.Now().UTC().Format("2006-01-02")})
	if err != nil {
		t.Fatal(err)
	}
	e.reviewA = r.ID
	return e
}

func mail(sender, amount, ref string) string {
	return `{"sender":` + sender + `,"received_at":"` + time.Now().UTC().Format(time.RFC3339) + `","amount":` + amount + `,"currency":"COP","reference":"` + ref + `","subject":"Transferencia recibida"}`
}

func (e *payEnv) review(t *testing.T, tok, agent, id string) (int, map[string]any) {
	t.Helper()
	w := e.do(tok, http.MethodGet, "/v1/agents/"+agent+"/payments/"+id, "")
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	return w.Code, m
}

func TestPAY02_UntrustedSenderNeverRaisesPriorityAndResponseIsIdentical(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/payments/confirmations"
	// Same shape for: untrusted+matching, untrusted+non-matching, trusted+non-matching.
	var bodies []string
	for _, b := range []string{
		mail(`"attacker@evil.test"`, "125000", "TX-9981"),
		mail(`"attacker@evil.test"`, "1", "TX-0"),
		mail(`"alertas@bank.example.test"`, "1", "TX-0"),
	} {
		w := e.do(e.studio, http.MethodPost, path, b)
		if w.Code != http.StatusAccepted {
			t.Fatalf("status %d: %s", w.Code, w.Body.String())
		}
		bodies = append(bodies, w.Body.String())
	}
	if bodies[0] != bodies[1] || bodies[1] != bodies[2] {
		t.Fatalf("responses differ: %q", bodies)
	}
	code, m := e.review(t, e.studio, "tenant-a", e.reviewA)
	if code != 200 || m["priority"] != "normal" || m["status"] != "pending" || m["confirmation_matched"] != false {
		t.Fatalf("untrusted mail changed the review: %v", m)
	}
	if k := e.kinds(); len(k) != 0 {
		t.Fatalf("events published: %v", k)
	}
	// The trusted, matching one has the very same response and does raise it.
	w := e.do(e.studio, http.MethodPost, path, mail(`"alertas@bank.example.test"`, "125000", "TX-9981"))
	if w.Code != http.StatusAccepted || w.Body.String() != bodies[0] {
		t.Fatalf("trusted response differs: %d %q", w.Code, w.Body.String())
	}
}

func TestPAY03_TrustedSenderMatchRaisesPriorityAndPublishesEvent(t *testing.T) {
	e := setupPayments(t)
	w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/payments/confirmations", mail(`"alertas@bank.example.test"`, "125000.00", "tx 9981"))
	if w.Code != http.StatusAccepted {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	for _, tok := range []string{e.studio, e.clientA} {
		code, m := e.review(t, tok, "tenant-a", e.reviewA)
		if code != 200 || m["priority"] != "high" || m["status"] != "pending" {
			t.Fatalf("review: %d %v", code, m)
		}
		if _, full := m["confirmation_matched"]; full != (tok == e.studio) || (full && m["confirmation_matched"] != true) {
			t.Fatalf("confirmation_matched visibility/value wrong for token: %v", m)
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	if len(e.events) != 1 || e.events[0].Kind != bus.PaymentPriority || e.events[0].Ref != e.reviewA ||
		e.events[0].Identity.Tenant != "tenant-a" || e.events[0].Conversation != "c1" {
		t.Fatalf("events: %+v", e.events)
	}
	for _, role := range []string{RoleStudio, RoleClient} {
		for _, k := range []string{bus.PaymentPriority, bus.PaymentReview} {
			if !EventKindVisible(role, k) {
				t.Errorf("%s cannot see %s", role, k)
			}
		}
	}
	if EventKindVisible(RoleLead, bus.PaymentPriority) {
		t.Error("lead sees payment events")
	}
	// The list shows high priority first and accepts filters.
	w = e.do(e.clientA, http.MethodGet, "/v1/agents/tenant-a/payments?status=pending&priority=high", "")
	var list struct{ Payments []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 || len(list.Payments) != 1 || list.Payments[0]["id"] != e.reviewA {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/payments?status=bogus", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("bad filter: %d", w.Code)
	}
}

func TestPAY03_IngestNeedsAPaymentsBlockAndAWellFormedBody(t *testing.T) {
	e := setupPayments(t)
	if w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-b/payments/confirmations", mail(`"a@b.test"`, "1", "")); w.Code != http.StatusBadRequest {
		t.Fatalf("tenant without payments: %d", w.Code)
	}
	for _, b := range []string{
		mail(`"Bank <alertas@bank.example.test>"`, "125000", ""),
		mail(`"a@b.test"`, `"1,000"`, ""),
		mail(`"a@b.test"`, "0", ""),
		`{"sender":"a@b.test","amount":1,"currency":"COP","received_at":"2030-01-01T00:00:00Z","extra":1}`,
	} {
		if w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/payments/confirmations", b); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d", b, w.Code)
		}
	}
}

func TestPAY04_TenantIsolation(t *testing.T) {
	e := setupPayments(t)
	missing := "/v1/agents/tenant-b/payments/pay_doesnotexist"
	foreign := "/v1/agents/tenant-b/payments/" + e.reviewA
	for _, tok := range []string{e.studio, e.scopedB, e.clientB} {
		a, b := e.do(tok, http.MethodGet, foreign, ""), e.do(tok, http.MethodGet, missing, "")
		if a.Code != http.StatusNotFound || a.Body.String() != b.Body.String() {
			t.Errorf("foreign review id: %d %q vs missing %d %q", a.Code, a.Body.String(), b.Code, b.Body.String())
		}
	}
	if w := e.do(e.studio, http.MethodPost, foreign+"/decision", `{"decision":"confirmed"}`); w.Code != http.StatusNotFound {
		t.Fatalf("deciding a foreign review: %d", w.Code)
	}
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-b/payments", ""); !strings.Contains(w.Body.String(), `"payments":[]`) {
		t.Fatalf("tenant-b sees reviews: %s", w.Body.String())
	}
	// Scoped tokens of tenant-b cannot reach tenant-a at all.
	for _, tok := range []string{e.scopedB, e.clientB} {
		a, b := e.do(tok, http.MethodGet, "/v1/agents/tenant-a/payments", ""), e.do(tok, http.MethodGet, "/v1/agents/missing/payments", "")
		if a.Code != http.StatusNotFound || a.Body.String() != b.Body.String() {
			t.Errorf("foreign agent: %d %q vs %d %q", a.Code, a.Body.String(), b.Code, b.Body.String())
		}
	}
	// The untouched review is still pending.
	if _, m := e.review(t, e.studio, "tenant-a", e.reviewA); m["status"] != "pending" {
		t.Fatalf("review changed: %v", m)
	}
}

func TestPAY05_OnlyAnUnscopedStudioTokenDecides(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/payments/" + e.reviewA + "/decision"
	for name, tok := range map[string]string{"client": e.clientA, "scoped studio": e.scopedA} {
		if w := e.do(tok, http.MethodPost, path, `{"decision":"confirmed"}`); w.Code != http.StatusForbidden {
			t.Errorf("%s: %d, want 403", name, w.Code)
		}
	}
	if _, m := e.review(t, e.studio, "tenant-a", e.reviewA); m["status"] != "pending" {
		t.Fatalf("a forbidden caller decided: %v", m)
	}
	for _, b := range []string{`{"decision":"approved"}`, `{}`, `{"decision":"confirmed","status":"x"}`} {
		if w := e.do(e.studio, http.MethodPost, path, b); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", b, w.Code)
		}
	}
	w := e.do(e.studio, http.MethodPost, path, `{"decision":"confirmed","note":"seen in the bank app"}`)
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	if w.Code != 200 || m["status"] != "confirmed" || m["note"] != "seen in the bank app" || m["decided_at"] == nil || m["decided_by"] == "" {
		t.Fatalf("decision: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.studio, http.MethodPost, path, `{"decision":"rejected"}`); w.Code != http.StatusConflict {
		t.Fatalf("second decision: %d", w.Code)
	}
	if got := e.kinds(); len(got) != 1 || got[0] != "payment.review:confirmed" {
		t.Fatalf("events: %v", got)
	}
}

func TestPAY07_ErasureRemovesPaymentReviewsAndExportListsThem(t *testing.T) {
	e := setupPayments(t)
	if w := e.do(e.studio, http.MethodPost, "/v1/agents/tenant-a/payments/confirmations", mail(`"alertas@bank.example.test"`, "125000", "TX-9981")); w.Code != http.StatusAccepted {
		t.Fatalf("ingest: %d", w.Code)
	}
	w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/contacts/alice/export", "")
	var export struct {
		Sections struct{ Payments []map[string]any }
	}
	if w.Code != 200 || json.Unmarshal(w.Body.Bytes(), &export) != nil || len(export.Sections.Payments) != 1 || export.Sections.Payments[0]["id"] != e.reviewA {
		t.Fatalf("export: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.studio, http.MethodDelete, "/v1/agents/tenant-a/contacts/alice", ""); w.Code != 200 {
		t.Fatalf("erase: %d %s", w.Code, w.Body.String())
	}
	if code, _ := e.review(t, e.studio, "tenant-a", e.reviewA); code != http.StatusNotFound {
		t.Fatalf("review survived erasure: %d", code)
	}
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	var reviews, confirmations int
	if err := db.QueryRow(`SELECT (SELECT COUNT(*) FROM payment_reviews), (SELECT COUNT(*) FROM payment_confirmations WHERE matched_review_id IS NOT NULL)`).Scan(&reviews, &confirmations); err != nil || reviews != 0 || confirmations != 0 {
		t.Fatalf("reviews=%d matched confirmations=%d %v", reviews, confirmations, err)
	}
}

func TestPAY09_ClientSeesRedactedPayments(t *testing.T) {
	e := setupPayments(t)
	allowed := map[string]bool{"id": true, "method": true, "amount": true, "currency": true, "reference": true, "paid_at": true,
		"status": true, "priority": true, "created_at": true, "decided_at": true}
	check := func(who string, m map[string]any) {
		t.Helper()
		if m["id"] != e.reviewA || m["amount"] != "125000.00" || m["reference"] != "TX-9981" {
			t.Fatalf("%s: client lost its fields: %v", who, m)
		}
		for k := range m {
			if !allowed[k] {
				t.Errorf("%s: client sees %q", who, k)
			}
		}
	}
	code, one := e.review(t, e.clientA, "tenant-a", e.reviewA)
	if code != 200 {
		t.Fatalf("get: %d", code)
	}
	check("get", one)
	w := e.do(e.clientA, http.MethodGet, "/v1/agents/tenant-a/payments", "")
	var list struct{ Payments []map[string]any }
	if err := json.Unmarshal(w.Body.Bytes(), &list); err != nil || w.Code != 200 || len(list.Payments) != 1 {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	check("list", list.Payments[0])
	// Studio keeps the full shape.
	_, full := e.review(t, e.studio, "tenant-a", e.reviewA)
	for _, k := range []string{"principal", "conversation_id", "profile", "proof_ref", "proof_name"} {
		if _, ok := full[k]; !ok {
			t.Errorf("studio lost %q", k)
		}
	}
}
