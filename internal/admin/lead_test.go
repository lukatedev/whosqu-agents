package admin

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestAdminToken_LeadIsGlobalOnly(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, _, err = CreateScopedToken(t.Context(), db, "lead-scoped", RoleLead, "own")
	if err == nil || !strings.Contains(err.Error(), "lead role is global") {
		t.Fatalf("scoped lead: err = %v, want explicit global-only error", err)
	}
	rec, tok, err := CreateScopedToken(t.Context(), db, "lead", RoleLead, "")
	if err != nil {
		t.Fatal(err)
	}
	if rec.Scope != ScopeUnscoped || rec.TenantID != "" {
		t.Fatalf("lead record: %+v", rec)
	}
	p, ok, err := Authenticate(t.Context(), db, tok)
	if err != nil || !ok || p.Scope != ScopeUnscoped || p.TenantID != "" {
		t.Fatalf("lead principal: %+v ok=%v err=%v", p, ok, err)
	}
	// The schema refuses a tenant-bound lead too.
	if _, err := db.Exec(`INSERT INTO admin_tokens (id, name, hash, role, scope, tenant_id, created_at)
		VALUES ('x', 'x', X'09', 'lead', 'tenant', 'own', 1)`); err == nil {
		t.Fatal("schema accepted a tenant-scoped lead")
	}
}

func TestAdminListAgents_LeadSeesAllTenantTokensDenied(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	home := config.Home(t.TempDir())
	for _, id := range []string{"own", "foreign"} {
		if err := os.MkdirAll(filepath.Join(string(home), "agents", id), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	s, err := New(Options{Home: home, EngineDB: db})
	if err != nil {
		t.Fatal(err)
	}
	_, leadTok, _ := CreateToken(t.Context(), db, "lead", RoleLead)
	_, clientTok, _ := CreateScopedToken(t.Context(), db, "c", RoleClient, "own")
	_, studioTok, _ := CreateScopedToken(t.Context(), db, "s", RoleStudio, "own")

	call := func(tok string) (int, string) {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, req)
		return w.Code, w.Body.String()
	}
	code, body := call(leadTok)
	var out struct {
		Agents []struct {
			ID string `json:"id"`
		} `json:"agents"`
	}
	if code != http.StatusOK || json.Unmarshal([]byte(body), &out) != nil || len(out.Agents) != 2 {
		t.Fatalf("lead list: %d %s", code, body)
	}
	for name, tok := range map[string]string{"client": clientTok, "scoped studio": studioTok} {
		if code, body := call(tok); code != http.StatusForbidden || strings.Contains(body, "foreign") {
			t.Fatalf("%s list: %d %s", name, code, body)
		}
	}
	// Defence in depth: the handler itself filters for a tenant-scoped principal.
	req := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents", nil)
	req = req.WithContext(withPrincipalForTest(req.Context(), Principal{Role: RoleStudio, Scope: ScopeTenant, TenantID: "own"}))
	res, err := s.handleListAgents(req)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(res)
	if strings.Contains(string(b), "foreign") || !strings.Contains(string(b), "own") {
		t.Fatalf("handler for tenant principal: %s", b)
	}
}

func withPrincipalForTest(ctx context.Context, p Principal) context.Context {
	return context.WithValue(ctx, principalKey{}, p)
}
