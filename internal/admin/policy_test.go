package admin

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const validPolicy = "version: 2\ndefault_decision: allow\ntools:\n  send_file:\n    decision: ask_human\n    reason: owner_review\n"

type policyEnv struct {
	t                      *testing.T
	srv                    *Server
	eng                    *engine.Engine
	root, scopedA, clientA string
	homeDir                string
}

func newPolicyEnv(t *testing.T) *policyEnv {
	t.Helper()
	home, eng, srv := setupTwoTenantEngine(t)
	db := eng.Store().Engine()
	_, root, err := CreateToken(t.Context(), db, "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	_, scoped, err := CreateScopedToken(t.Context(), db, "scoped-a", RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, client, err := CreateScopedToken(t.Context(), db, "client-a", RoleClient, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	return &policyEnv{t: t, srv: srv, eng: eng, root: root, scopedA: scoped, clientA: client, homeDir: string(home)}
}

func (e *policyEnv) do(tok, method, path, body string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	e.srv.ServeHTTP(w, r)
	return w
}

func (e *policyEnv) policyPath(tenant string) string {
	return filepath.Join(e.homeDir, "agents", tenant, "profiles", "customer", "policy.yaml")
}

func TestAdminPolicy_GetPutRequiresUnscopedStudio(t *testing.T) {
	e := newPolicyEnv(t)
	const path = "/v1/agents/tenant-a/profiles/customer/policy"
	for _, tok := range []string{e.scopedA, e.clientA} {
		for _, m := range []string{http.MethodGet, http.MethodPut} {
			if w := e.do(tok, m, path, validPolicy); w.Code != http.StatusForbidden {
				t.Fatalf("%s with scoped token: %d %s, want 403", m, w.Code, w.Body.String())
			}
		}
	}
	if w := e.do("", http.MethodGet, path, ""); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous GET: %d, want 401", w.Code)
	}
	if _, err := os.Stat(e.policyPath("tenant-a")); err == nil {
		t.Fatal("denied PUT wrote a policy file")
	}
	if w := e.do(e.root, http.MethodGet, path, ""); w.Code != http.StatusOK || !strings.Contains(w.Body.String(), `"exists":false`) {
		t.Fatalf("root GET without file: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.root, http.MethodPut, path, validPolicy); w.Code != http.StatusOK {
		t.Fatalf("root PUT: %d %s", w.Code, w.Body.String())
	}
	w := e.do(e.root, http.MethodGet, path, "")
	var got struct {
		Exists bool           `json:"exists"`
		Spec   map[string]any `json:"spec"`
		YAML   string         `json:"yaml"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil || !got.Exists || got.Spec["default_decision"] != "allow" || !strings.Contains(got.YAML, "ask_human") {
		t.Fatalf("root GET: %d %s (%v)", w.Code, w.Body.String(), err)
	}
	// JSON bodies are accepted too.
	if w := e.do(e.root, http.MethodPut, path, `{"version":2,"default_decision":"deny"}`); w.Code != http.StatusOK {
		t.Fatalf("JSON PUT: %d %s", w.Code, w.Body.String())
	}
}

func TestAdminPolicy_PutRejectsInvalidSpec(t *testing.T) {
	e := newPolicyEnv(t)
	const path = "/v1/agents/tenant-a/profiles/customer/policy"
	if w := e.do(e.root, http.MethodPut, path, validPolicy); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	before, _ := os.ReadFile(e.policyPath("tenant-a"))
	cases := map[string]string{
		"unknown field":    "version: 2\nbogus: true\n",
		"wrong version":    "version: 1\n",
		"empty":            "",
		"bad decision":     "version: 2\ndefault_decision: maybe\n",
		"two documents":    "version: 2\n---\nversion: 2\n",
		"not yaml mapping": "- a\n- b\n",
	}
	for name, body := range cases {
		w := e.do(e.root, http.MethodPut, path, body)
		if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "error") {
			t.Fatalf("%s: %d %s, want 400", name, w.Code, w.Body.String())
		}
	}
	if w := e.do(e.root, http.MethodPut, path, strings.Repeat("#", 300<<10)); w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize: %d, want 413", w.Code)
	}
	after, _ := os.ReadFile(e.policyPath("tenant-a"))
	if string(before) != string(after) {
		t.Fatal("rejected PUT changed the stored policy")
	}
}

func TestAdminPolicy_PutAtomicAndReloads(t *testing.T) {
	e := newPolicyEnv(t)
	const path = "/v1/agents/tenant-a/profiles/customer/policy"
	if w := e.do(e.root, http.MethodPut, path, validPolicy); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "reload_error") {
		t.Fatalf("PUT: %d %s", w.Code, w.Body.String())
	}
	fi, err := os.Lstat(e.policyPath("tenant-a"))
	if err != nil || fi.Mode().Perm() != 0o600 || !fi.Mode().IsRegular() {
		t.Fatalf("policy file mode: %v %v", fi, err)
	}
	entries, _ := os.ReadDir(filepath.Dir(e.policyPath("tenant-a")))
	for _, en := range entries {
		if strings.HasSuffix(en.Name(), ".tmp") {
			t.Fatalf("temp file left behind: %s", en.Name())
		}
	}
	// The stored file loads through the same loader the engine uses on reload.
	spec, err := config.Home(e.homeDir).LoadPolicy("tenant-a", "customer")
	if err != nil || spec == nil || spec.DefaultDecision != "allow" {
		t.Fatalf("LoadPolicy: %+v %v", spec, err)
	}
	// A symlinked policy.yaml is replaced, never followed.
	outside := filepath.Join(t.TempDir(), "victim")
	if err := os.WriteFile(outside, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(e.policyPath("tenant-a")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, e.policyPath("tenant-a")); err != nil {
		t.Fatal(err)
	}
	if w := e.do(e.root, http.MethodPut, path, validPolicy); w.Code != http.StatusOK {
		t.Fatalf("PUT over symlink: %d %s", w.Code, w.Body.String())
	}
	if b, _ := os.ReadFile(outside); string(b) != "keep" {
		t.Fatalf("symlink target was written: %q", b)
	}
	if fi, _ := os.Lstat(e.policyPath("tenant-a")); fi == nil || !fi.Mode().IsRegular() {
		t.Fatal("symlink was not replaced by a regular file")
	}
	// The action is in the admin audit log.
	var n int
	if err := e.eng.Store().Engine().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM admin_audit WHERE action = 'policy.put'`).Scan(&n); err != nil || n == 0 {
		t.Fatalf("policy.put not audited: n=%d err=%v", n, err)
	}
}

func TestAdminPolicy_SimulateHasNoSideEffects(t *testing.T) {
	e := newPolicyEnv(t)
	const base = "/v1/agents/tenant-a/profiles/customer/policy"
	if w := e.do(e.root, http.MethodPut, base, "version: 2\ndefault_decision: allow\ntools:\n  ask_user:\n    decision: deny\n    reason: blocked\n"); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	before, _ := os.ReadFile(e.policyPath("tenant-a"))
	tools := e.do(e.root, http.MethodGet, "/v1/agents/tenant-a/profiles", "")
	var prof struct {
		Profiles []core.Profile `json:"profiles"`
	}
	_ = json.Unmarshal(tools.Body.Bytes(), &prof)

	w := e.do(e.root, http.MethodPost, base+"/simulate", `{"tool":"ask_user","args":{"q":"x"}}`)
	var res map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || w.Code != http.StatusOK || res["decision"] == nil || res["reason"] == nil {
		t.Fatalf("simulate: %d %s", w.Code, w.Body.String())
	}
	// A tool outside the profile allowlist is denied whatever the spec says.
	w = e.do(e.root, http.MethodPost, base+"/simulate", `{"tool":"send_file","tainted":true}`)
	if !strings.Contains(w.Body.String(), `"decision":"deny"`) {
		t.Fatalf("not-allowlisted tool: %d %s", w.Code, w.Body.String())
	}
	// A provided spec overrides the stored one without touching it.
	w = e.do(e.root, http.MethodPost, base+"/simulate", `{"tool":"send_file","spec":{"version":2,"default_decision":"allow"}}`)
	if w.Code != http.StatusOK {
		t.Fatalf("inline spec: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.root, http.MethodPost, base+"/simulate", `{"tool":"x","spec":{"version":9}}`); w.Code != http.StatusBadRequest {
		t.Fatalf("invalid inline spec: %d, want 400", w.Code)
	}
	if w := e.do(e.root, http.MethodPost, base+"/simulate", `{"tool":""}`); w.Code != http.StatusBadRequest {
		t.Fatalf("missing tool: %d, want 400", w.Code)
	}
	if w := e.do(e.scopedA, http.MethodPost, base+"/simulate", `{"tool":"ask_user"}`); w.Code != http.StatusForbidden {
		t.Fatalf("scoped simulate: %d, want 403", w.Code)
	}
	after, _ := os.ReadFile(e.policyPath("tenant-a"))
	if string(before) != string(after) {
		t.Fatal("simulate changed the stored policy")
	}
	var n int
	if err := e.eng.Store().Engine().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM admin_audit WHERE action = 'policy.simulate'`).Scan(&n); err != nil || n < 3 {
		t.Fatalf("simulate not audited: n=%d err=%v", n, err)
	}
	// No turn, message, approval or usage rows are created by a dry run.
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	for _, table := range []string{"turns", "approvals", "conversations"} {
		var c int
		if err := db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table).Scan(&c); err != nil || c != 0 {
			t.Fatalf("%s rows after simulate: %d %v", table, c, err)
		}
	}
}

func TestAdminPolicy_SimulateReportsToolKnown(t *testing.T) {
	e := newPolicyEnv(t)
	e.srv.opts.ToolDef = func(_ core.TenantID, name string) (core.ToolDef, bool) {
		if name == "ask_user" {
			return core.ToolDef{Name: name, Effect: core.EffectWriteSensitive, MinTrust: core.TrustUntrusted}, true
		}
		return core.ToolDef{}, false
	}
	const url = "/v1/agents/tenant-a/profiles/customer/policy/simulate"
	if w := e.do(e.root, http.MethodPost, url, `{"tool":"ask_user"}`); !strings.Contains(w.Body.String(), `"tool_known":true`) {
		t.Fatalf("builtin: %s", w.Body.String())
	}
	if w := e.do(e.root, http.MethodPost, url, `{"tool":"nope"}`); !strings.Contains(w.Body.String(), `"tool_known":false`) {
		t.Fatalf("unknown: %s", w.Body.String())
	}
}

func TestAdminPolicy_NoCrossTenantOracle(t *testing.T) {
	e := newPolicyEnv(t)
	if w := e.do(e.root, http.MethodPut, "/v1/agents/tenant-b/profiles/customer/policy", validPolicy); w.Code != http.StatusOK {
		t.Fatal(w.Body.String())
	}
	type probe struct{ method, path, body string }
	probes := func(agent, profile string) []probe {
		base := "/v1/agents/" + agent + "/profiles/" + profile + "/policy"
		return []probe{{http.MethodGet, base, ""}, {http.MethodPut, base, validPolicy}, {http.MethodPost, base + "/simulate", `{"tool":"ask_user"}`}}
	}
	// A tenant-a token sees the same 404 for tenant-b's real profile and for a missing agent.
	for i, p := range probes("tenant-b", "customer") {
		real := e.do(e.scopedA, p.method, p.path, p.body)
		fake := e.do(e.scopedA, probes("no-such-agent", "customer")[i].method, probes("no-such-agent", "customer")[i].path, p.body)
		if real.Code != http.StatusNotFound || fake.Code != http.StatusNotFound || real.Body.String() != fake.Body.String() {
			t.Fatalf("%s: real=%d %q fake=%d %q", p.method, real.Code, real.Body.String(), fake.Code, fake.Body.String())
		}
	}
	// An unscoped studio token gets one 404 body for unknown agent and unknown profile.
	want := ""
	for _, c := range [][2]string{{"no-such-agent", "customer"}, {"tenant-a", "no-such-profile"}, {"tenant-a", "..%2f..%2fx"}} {
		for _, p := range probes(c[0], c[1]) {
			w := e.do(e.root, p.method, p.path, p.body)
			if w.Code != http.StatusNotFound {
				t.Fatalf("%s %s: %d %s, want 404", p.method, p.path, w.Code, w.Body.String())
			}
			if want == "" {
				want = w.Body.String()
			}
			if w.Body.String() != want {
				t.Fatalf("404 bodies differ: %q vs %q", w.Body.String(), want)
			}
		}
	}
}
