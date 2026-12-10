package admin

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func setupTwoTenantEngine(t *testing.T) (config.Home, *engine.Engine, *Server) {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []core.TenantID{"tenant-a", "tenant-b"} {
		if err := home.InitTenant(id, "customer"); err != nil {
			t.Fatal(err)
		}
		dir, err := home.TenantDir(id)
		if err != nil {
			t.Fatal(err)
		}
		agentYAML := "name: " + string(id) + "\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n"
		if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(agentYAML), 0o600); err != nil {
			t.Fatal(err)
		}
		rtYAML := "outbound:\n  files:\n    dirs: [out]\n"
		if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(rtYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	eng, err := engine.New(t.Context(), engine.Options{Home: home, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	srv, err := New(Options{Home: home, Engine: eng})
	if err != nil {
		t.Fatal(err)
	}
	return home, eng, srv
}

// Security Test #23 (A13): Scoped studio token cannot read unmasked config,
// delete its agent, mint client tokens, set unlimited (-1) budget, or probe
// another tenant (must receive 404 on foreign tenant).
func TestAdminScopedStudio_CannotReadUnmaskedConfigDeleteAgentMintTokensOrUnlimitedBudget(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)

	_, scopedTok, err := CreateScopedToken(t.Context(), eng.Store().Engine(), "scoped-a", RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, unscopedTok, err := CreateToken(t.Context(), eng.Store().Engine(), "root-studio", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}

	req := func(tok, method, path, body string) *httptest.ResponseRecorder {
		var r *http.Request
		if body != "" {
			r = httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		} else {
			r = httptest.NewRequest(method, "http://localhost"+path, nil)
		}
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}

	// 1. Scoped studio -> 403 on GET /config, DELETE /agents/tenant-a, PUT /budget (-1), POST /onboarding/client-token.
	if w := req(scopedTok, http.MethodGet, "/v1/agents/tenant-a/config", ""); w.Code != http.StatusForbidden {
		t.Fatalf("scoped GET /config: got %d %s, want 403", w.Code, w.Body.String())
	}
	if w := req(scopedTok, http.MethodDelete, "/v1/agents/tenant-a", ""); w.Code != http.StatusForbidden {
		t.Fatalf("scoped DELETE /agents/tenant-a: got %d %s, want 403", w.Code, w.Body.String())
	}
	if w := req(scopedTok, http.MethodPut, "/v1/agents/tenant-a/budget", `{"daily_usd":-1,"monthly_usd":-1}`); w.Code != http.StatusForbidden {
		t.Fatalf("scoped PUT /budget: got %d %s, want 403", w.Code, w.Body.String())
	}
	if w := req(scopedTok, http.MethodPost, "/v1/agents/tenant-a/onboarding/client-token", `{"name":"minted"}`); w.Code != http.StatusForbidden {
		t.Fatalf("scoped POST /onboarding/client-token: got %d %s, want 403", w.Code, w.Body.String())
	}

	// Even unscoped studio cannot set negative (-1) unlimited budget!
	if w := req(unscopedTok, http.MethodPut, "/v1/agents/tenant-a/budget", `{"daily_usd":-1,"monthly_usd":-1}`); w.Code != http.StatusBadRequest {
		t.Fatalf("unscoped negative PUT /budget: got %d %s, want 400", w.Code, w.Body.String())
	}

	// GET /agents/tenant-a for scoped studio returns ONLY safe summary (no raw yaml).
	if w := req(scopedTok, http.MethodGet, "/v1/agents/tenant-a", ""); w.Code != http.StatusOK {
		t.Fatalf("scoped GET /agents/tenant-a: got %d %s", w.Code, w.Body.String())
	} else if strings.Contains(w.Body.String(), "yaml") {
		t.Fatalf("scoped GET /agents/tenant-a leaked raw yaml: %s", w.Body.String())
	}

	// 2. Foreign tenant endpoints MUST all return 404 for scoped studio.
	for _, ep := range []struct{ m, p string }{
		{http.MethodGet, "/v1/agents/tenant-b"},
		{http.MethodGet, "/v1/agents/tenant-b/config"},
		{http.MethodDelete, "/v1/agents/tenant-b"},
		{http.MethodPut, "/v1/agents/tenant-b/budget"},
		{http.MethodGet, "/v1/agents/tenant-b/contacts"},
		{http.MethodGet, "/v1/agents/tenant-b/logs"},
	} {
		if w := req(scopedTok, ep.m, ep.p, ""); w.Code != http.StatusNotFound {
			t.Fatalf("scoped foreign %s %s: got %d, want 404", ep.m, ep.p, w.Code)
		}
	}

	// 3. CloudAPI template status rejects non-template: outbox keys.
	if w := req(scopedTok, http.MethodGet, "/v1/agents/tenant-a/cloudapi/templates/reply:secret-key", ""); w.Code != http.StatusBadRequest {
		t.Fatalf("non-template key probe: got %d, want 400", w.Code)
	}
}

// Security Test #28 (A16): Complete Ley 1581 erasure across agent.db, engine.db,
// files/in/ (including merged alias dirs), and <outbound>/<SenderDir>, with ZERO
// cross-platform collision when Contact 1 (whatsapp, "12345") and Contact 2
// (webrelay, "12345") share the same raw identifier.
func TestLey1581_CompleteErasureAndNoCrossPlatformCollision(t *testing.T) {
	home, eng, srv := setupTwoTenantEngine(t)
	ctx := t.Context()
	tid := core.TenantID("tenant-a")

	_, studioTok, err := CreateToken(ctx, eng.Store().Engine(), "studio", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}

	db, rel, err := eng.Store().Tenant(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()

	now := time.Now().UnixMilli()
	// Create Contact 1 (whatsapp, "12345") and Contact 2 (webrelay, "12345").
	for _, c := range []struct {
		id, name, plat, kind, val string
	}{
		{"c-wa-1", "Alice WA", "whatsapp", "phone", "12345"},
		{"c-web-2", "Bob Web", "webrelay", "user_id", "12345"},
	} {
		if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES (?, ?, 'customer', ?)`,
			c.id, c.name, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES (?, ?, ?, ?)`,
			c.plat, c.kind, c.val, c.id); err != nil {
			t.Fatal(err)
		}
	}

	// Verify platform-qualified lookup distinguishes Contact 1 and Contact 2.
	p1, err := assemble.FindSubject(ctx, db, "whatsapp", "phone", "12345")
	if err != nil || p1 != "c-wa-1" {
		t.Fatalf("FindSubject whatsapp: got %q err=%v", p1, err)
	}
	p2, err := assemble.FindSubject(ctx, db, "webrelay", "user_id", "12345")
	if err != nil || p2 != "c-web-2" {
		t.Fatalf("FindSubject webrelay: got %q err=%v", p2, err)
	}

	// Simulate an alias merge into c-wa-1 leaving files in both old and new inbound dirs,
	// plus an outbound SenderDir file.
	dir, _ := home.TenantDir(tid)
	oldInboundDir := filepath.Join(dir, media.ContactDir("c-old-alias"))
	newInboundDir := filepath.Join(dir, media.ContactDir("c-wa-1"))
	senderOutDir := filepath.Join(dir, "out", core.SenderDir(tid, "customer", "c-wa-1"))
	c2InboundDir := filepath.Join(dir, media.ContactDir("c-web-2"))
	for _, d := range []string{oldInboundDir, newInboundDir, senderOutDir, c2InboundDir} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(oldInboundDir, "old.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(newInboundDir, "new.txt"), []byte("new"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(senderOutDir, "invoice.pdf"), []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c2InboundDir, "keep.txt"), []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.Subjects().RecordMergedAlias(ctx, tid, db, "c-old-alias", "c-wa-1"); err != nil {
		t.Fatal(err)
	}
	// Plant an extra leftover file in old alias dir to verify erase removes alias dir too.
	if err := os.MkdirAll(oldInboundDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(oldInboundDir, "leftover.txt"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Populate jobs, proactive_sends, plan_sender_counters, memories, conversations, messages, and engine.db support_requests for BOTH contacts.
	for _, cid := range []string{"c-wa-1", "c-web-2"} {
		if _, err := db.ExecContext(ctx, `INSERT INTO jobs (id, kind, profile_id, contact_id, payload_json, timezone, next_run_at, state, created_at)
			VALUES (?, 'reminder', 'customer', ?, '{}', 'UTC', ?, 'active', ?)`, "job-"+cid, cid, now+60000, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO proactive_sends (id, created_at, profile_id, principal_id, channel, account, chat_id, text_sha, state)
			VALUES (?, ?, 'customer', ?, 'fake', 'main', ?, 'abc', 'queued')`, "ps-"+cid, now, cid, cid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO plan_sender_counters (day, principal, kind, count) VALUES ('2026-12-06', ?, 'ai_requests', 1)`, cid); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO memories (id, scope, owner_profile, contact_id, title, content, provenance, valid_from, created_at, updated_at)
			VALUES (?, 'private', 'customer', ?, 'note', 'personal data', 'customer', ?, ?, ?)`, "mem-"+cid, cid, now, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
			VALUES (?, 'fake', 'main', ?, '', 'customer', ?, ?, ?)`, "conv-"+cid, cid, cid, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
			VALUES (?, ?, ?, 'user', '[{"text":"hi"}]', ?)`, "msg-"+cid, "conv-"+cid, cid, now); err != nil {
			t.Fatal(err)
		}
		if _, err := eng.Store().Engine().ExecContext(ctx, `INSERT INTO support_requests (id, tenant_id, profile_id, principal_id, kind, text, status, created_at)
			VALUES (?, ?, 'customer', ?, 'other', 'help', 'open', ?)`, "sr-"+cid, string(tid), cid, now); err != nil {
			t.Fatal(err)
		}
	}

	// Export Contact 1 via platform-qualified Admin API endpoint.
	expReq := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents/tenant-a/contacts/12345/export?platform=whatsapp&kind=phone", nil)
	expReq.Header.Set("Authorization", "Bearer "+studioTok)
	expW := httptest.NewRecorder()
	srv.ServeHTTP(expW, expReq)
	if expW.Code != http.StatusOK {
		t.Fatalf("export Contact 1: got %d %s", expW.Code, expW.Body.String())
	}
	var expDoc map[string]any
	if err := json.Unmarshal(expW.Body.Bytes(), &expDoc); err != nil {
		t.Fatal(err)
	}
	if expDoc["principal"] != "c-wa-1" {
		t.Fatalf("exported wrong principal: %v", expDoc["principal"])
	}
	if bytes.Contains(expW.Body.Bytes(), []byte("c-web-2")) {
		t.Fatalf("export leaked Contact 2 data: %s", expW.Body.String())
	}

	// Erase Contact 1 via platform-qualified Admin API endpoint.
	delReq := httptest.NewRequest(http.MethodDelete, "http://localhost/v1/agents/tenant-a/contacts/12345?platform=whatsapp&kind=phone", nil)
	delReq.Header.Set("Authorization", "Bearer "+studioTok)
	delW := httptest.NewRecorder()
	srv.ServeHTTP(delW, delReq)
	if delW.Code != http.StatusOK {
		t.Fatalf("erase Contact 1: got %d %s", delW.Code, delW.Body.String())
	}

	// Assert ZERO rows remain for Contact 1 across agent.db and engine.db.
	countIn := func(d *store.LRU, query string, arg string) int {
		var n int
		if err := db.QueryRowContext(ctx, query, arg).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	for name, q := range map[string]string{
		"contacts":             `SELECT COUNT(*) FROM contacts WHERE id = ?`,
		"contact_identities":   `SELECT COUNT(*) FROM contact_identities WHERE contact_id = ?`,
		"jobs":                 `SELECT COUNT(*) FROM jobs WHERE contact_id = ?`,
		"proactive_sends":      `SELECT COUNT(*) FROM proactive_sends WHERE principal_id = ?`,
		"plan_sender_counters": `SELECT COUNT(*) FROM plan_sender_counters WHERE principal = ?`,
		"memories":             `SELECT COUNT(*) FROM memories WHERE contact_id = ?`,
		"conversations":        `SELECT COUNT(*) FROM conversations WHERE principal_id = ?`,
		"messages":             `SELECT COUNT(*) FROM messages WHERE contact_id = ?`,
	} {
		if n := countIn(eng.Store(), q, "c-wa-1"); n != 0 {
			t.Errorf("Contact 1 still has %d rows in %s", n, name)
		}
		if n := countIn(eng.Store(), q, "c-web-2"); n == 0 {
			t.Errorf("Contact 2 lost rows in %s!", name)
		}
	}

	// Check engine.db support_requests.
	var sr1, sr2 int
	_ = eng.Store().Engine().QueryRowContext(ctx, `SELECT COUNT(*) FROM support_requests WHERE principal_id = 'c-wa-1'`).Scan(&sr1)
	_ = eng.Store().Engine().QueryRowContext(ctx, `SELECT COUNT(*) FROM support_requests WHERE principal_id = 'c-web-2'`).Scan(&sr2)
	if sr1 != 0 || sr2 != 1 {
		t.Fatalf("support_requests after erase: c1=%d (want 0), c2=%d (want 1)", sr1, sr2)
	}

	// Check disk files: Contact 1 inbound, merged alias, and outbound SenderDir MUST be gone; Contact 2 MUST remain.
	for _, gone := range []string{oldInboundDir, newInboundDir, senderOutDir} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("expected directory %s to be erased, stat err=%v", gone, err)
		}
	}
	if _, err := os.Stat(filepath.Join(c2InboundDir, "keep.txt")); err != nil {
		t.Errorf("Contact 2 inbound file should remain intact: %v", err)
	}
}

func seedApproval(t *testing.T, eng *engine.Engine, tid core.TenantID, id, tool string, execution bool) {
	t.Helper()
	ctx := t.Context()
	db, rel, err := eng.Store().Tenant(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	now := time.Now().UnixMilli()
	conv, turn := "conv-"+id, "turn-"+id
	if _, err := db.ExecContext(ctx, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'fake', 'main', ?, 'customer', 'p1', ?, ?)`, conv, id, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, state, started_at) VALUES (?, ?, 'waiting_approval', ?)`, turn, conv, now); err != nil {
		t.Fatal(err)
	}
	exec := 0
	if execution {
		exec = 1
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO approvals (id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, requested_by, expires_at, created_at, execution)
		VALUES (?, ?, 'call', 'customer', 'p1', ?, '{}', 'h', 'p1', ?, ?, ?)`, id, turn, tool, now+3600_000, now, exec); err != nil {
		t.Fatal(err)
	}
}

func approvalState(t *testing.T, eng *engine.Engine, tid core.TenantID, id string) string {
	t.Helper()
	db, rel, err := eng.Store().Tenant(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	var st string
	if err := db.QueryRowContext(t.Context(), `SELECT state FROM approvals WHERE id = ?`, id).Scan(&st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestAdminApprovals_OnlyUnscopedStudioDecidesAndNobodyDecidesExecution(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)
	ctx := t.Context()
	seedApproval(t, eng, "tenant-a", "ap-plain", "send_file", false)
	seedApproval(t, eng, "tenant-a", "ap-plain2", "send_file", false)
	seedApproval(t, eng, "tenant-a", "ap-exec", "custom_shell", true)
	seedApproval(t, eng, "tenant-b", "ap-foreign", "send_file", false)

	_, clientTok, err := CreateScopedToken(ctx, eng.Store().Engine(), "client-a", RoleClient, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, scopedTok, err := CreateScopedToken(ctx, eng.Store().Engine(), "scoped-a", RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, rootTok, err := CreateToken(ctx, eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	do := func(tok, method, path, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w
	}
	decide := func(tok, tenant, id string) *httptest.ResponseRecorder {
		return do(tok, http.MethodPost, "/v1/agents/"+tenant+"/approvals/"+id, `{"approve":true}`)
	}

	t.Run("client_cannot_decide", func(t *testing.T) {
		if w := decide(clientTok, "tenant-a", "ap-plain"); w.Code != http.StatusForbidden {
			t.Fatalf("client decide: %d %s, want 403", w.Code, w.Body.String())
		}
		if w := decide(scopedTok, "tenant-a", "ap-plain"); w.Code != http.StatusForbidden {
			t.Fatalf("scoped studio decide: %d %s, want 403", w.Code, w.Body.String())
		}
		if st := approvalState(t, eng, "tenant-a", "ap-plain"); st != "pending" {
			t.Fatalf("state = %s, want pending", st)
		}
	})
	t.Run("client_cannot_decide_execution", func(t *testing.T) {
		if w := decide(clientTok, "tenant-a", "ap-exec"); w.Code != http.StatusForbidden {
			t.Fatalf("client decide exec: %d %s, want 403", w.Code, w.Body.String())
		}
	})
	t.Run("nobody_decides_execution_via_admin", func(t *testing.T) {
		w := decide(rootTok, "tenant-a", "ap-exec")
		if w.Code != http.StatusForbidden || !strings.Contains(w.Body.String(), "owner") {
			t.Fatalf("root decide exec: %d %s, want 403 mentioning owner", w.Code, w.Body.String())
		}
		if st := approvalState(t, eng, "tenant-a", "ap-exec"); st != "pending" {
			t.Fatalf("execution approval state = %s, want pending", st)
		}
	})
	t.Run("unscoped_studio_decides_non_execution", func(t *testing.T) {
		if w := decide(rootTok, "tenant-a", "ap-plain2"); w.Code != http.StatusOK {
			t.Fatalf("root decide plain: %d %s, want 200", w.Code, w.Body.String())
		}
		if st := approvalState(t, eng, "tenant-a", "ap-plain2"); st != "approved" {
			t.Fatalf("state = %s, want approved", st)
		}
	})
	t.Run("list_confined_to_tenant", func(t *testing.T) {
		for _, tok := range []string{clientTok, scopedTok} {
			w := do(tok, http.MethodGet, "/v1/agents/tenant-a/approvals", "")
			if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "ap-plain") || strings.Contains(w.Body.String(), "ap-foreign") {
				t.Fatalf("own list: %d %s", w.Code, w.Body.String())
			}
			if w := do(tok, http.MethodGet, "/v1/agents/tenant-b/approvals", ""); w.Code != http.StatusNotFound {
				t.Fatalf("foreign list: %d, want 404", w.Code)
			}
		}
	})
}
