package admin

import (
	"net/http"
	"strings"
	"testing"
)

func vipOf(t *testing.T, e *payEnv, id string) int {
	t.Helper()
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	var v int
	if err := db.QueryRow("SELECT vip FROM contacts WHERE id = ?", id).Scan(&v); err != nil {
		t.Fatal(err)
	}
	return v
}

func TestVIP_FlagRoleIsolation(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/contacts/alice/vip"
	_, leadTok, err := CreateToken(t.Context(), e.eng.Store().Engine(), "lead", RoleLead)
	if err != nil {
		t.Fatal(err)
	}
	// A lead token is not allowed at all.
	if w := e.do(leadTok, http.MethodPut, path, `{"vip":true}`); w.Code != http.StatusForbidden {
		t.Fatalf("lead: %d, want 403", w.Code)
	}
	// Tokens of another tenant see the same 404 as for a missing agent.
	missing := e.do(e.studio, http.MethodPut, "/v1/agents/missing/contacts/alice/vip", `{"vip":true}`)
	for name, tok := range map[string]string{"client of b": e.clientB, "studio scoped to b": e.scopedB} {
		w := e.do(tok, http.MethodPut, path, `{"vip":true}`)
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	if vipOf(t, e, "alice") != 0 {
		t.Fatal("a foreign or lead token changed the flag")
	}
	// Bad bodies are refused.
	for _, body := range []string{`{}`, `{"vip":"yes"}`, `{"vip":true,"trust":"owner"}`} {
		if w := e.do(e.clientA, http.MethodPut, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("body %s: %d, want 400", body, w.Code)
		}
	}
	// Studio, scoped studio and the client of the agent can set and clear it.
	for name, tok := range map[string]string{"studio": e.studio, "scoped studio": e.scopedA, "client": e.clientA} {
		if w := e.do(tok, http.MethodPut, path, `{"vip":true}`); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"vip":true`) {
			t.Fatalf("%s set: %d %s", name, w.Code, w.Body.String())
		}
		if vipOf(t, e, "alice") != 1 {
			t.Fatalf("%s: flag not stored", name)
		}
		if w := e.do(tok, http.MethodPut, path, `{"vip":false}`); w.Code != http.StatusOK || vipOf(t, e, "alice") != 0 {
			t.Fatalf("%s clear: %d", name, w.Code)
		}
	}
	// Unknown contacts are a 404.
	if w := e.do(e.clientA, http.MethodPut, "/v1/agents/tenant-a/contacts/nobody/vip", `{"vip":true}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown contact: %d", w.Code)
	}
	// The studio contact list shows the flag.
	e.do(e.studio, http.MethodPut, path, `{"vip":true}`)
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/contacts", ""); !strings.Contains(w.Body.String(), `"vip":true`) {
		t.Fatalf("list lacks vip: %s", w.Body.String())
	}
}

func TestVIP_PathAgentScopesClientToken(t *testing.T) {
	e := setupPayments(t)
	// The client of A cannot flag a contact through agent B's path, and the
	// answer matches an unknown agent.
	missing := e.do(e.studio, http.MethodPut, "/v1/agents/missing/contacts/alice/vip", `{"vip":true}`)
	w := e.do(e.clientA, http.MethodPut, "/v1/agents/tenant-b/contacts/alice/vip", `{"vip":true}`)
	if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
		t.Fatalf("client A on B's path: %d %q", w.Code, w.Body.String())
	}
	if vipOf(t, e, "alice") != 0 {
		t.Fatal("client token flagged a contact outside its path agent")
	}
}
