package admin

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/events"
)

func TestWhatsAppAPI_ValidationAndRuntimePreservation(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	path := filepath.Join(string(e.s.opts.Home), "agents", "own", "runtime.yaml")
	original := `channels:
  - type: wa-bridge
    account: bridge
    options: {private: fixture}
  - type: cloudapi
    account: cloud
    disabled: true
  - type: fake
    account: other
routes: [{match: default, profile: customer}]
retention_days: 7
whatsapp: {topology: wabridge, echo_handoff: false, read_handoff: false}
`
	if err := os.WriteFile(path, []byte(original), 0600); err != nil {
		t.Fatal(err)
	}
	before, err := engine.ParseRuntime([]byte(original))
	if err != nil {
		t.Fatal(err)
	}
	url := "/v1/agents/own/whatsapp"
	for _, method := range []string{"GET", "PUT"} {
		wantCode(t, e.call(method, "/v1/agents/missing/whatsapp", e.toks["studio"], `{"topology":"wabridge"}`), 404)
	}
	var wantBlocks map[string]any
	if err := yaml.Unmarshal([]byte(original), &wantBlocks); err != nil {
		t.Fatal(err)
	}
	delete(wantBlocks, "whatsapp")
	for _, method := range []string{"GET", "PUT"} {
		for _, name := range []string{"studio-own", "lead", "client-own"} {
			wantCode(t, e.call(method, url, e.toks[name], nil), 403)
		}
		for _, name := range []string{"studio-own", "client-own"} {
			wantCode(t, e.call(method, "/v1/agents/foreign/whatsapp", e.toks[name], nil), 404)
		}
	}
	for _, body := range []string{`{"topology":"unknown"}`, `{"topology":"hybrid"}`, `{"topology":"wabridge","agent_outbound_channel":"cloudapi:cloud"}`} {
		wantCode(t, e.call("PUT", url, e.toks["studio"], body), 400)
		b, err := os.ReadFile(path)
		if err != nil || string(b) != original {
			t.Fatalf("invalid PUT changed runtime.yaml (read error %v)", err)
		}
	}
	for _, step := range []struct{ method, body, want string }{
		{"GET", "", `{"topology":"wabridge","agent_outbound_channel":"","human_takeover_channel":"","accounts":[{"type":"wa-bridge","account":"bridge","disabled":false},{"type":"cloudapi","account":"cloud","disabled":true}]}`},
		{"PUT", `{"topology":"hybrid","agent_outbound_channel":"wa-bridge:bridge","human_takeover_channel":"cloudapi:cloud"}`, `{"topology":"hybrid","agent_outbound_channel":"wa-bridge:bridge","human_takeover_channel":"cloudapi:cloud","accounts":[{"type":"wa-bridge","account":"bridge","disabled":false},{"type":"cloudapi","account":"cloud","disabled":true}]}`},
		{"PUT", `{"topology":"","agent_outbound_channel":"wa-bridge:bridge"}`, `{"topology":"","agent_outbound_channel":"","human_takeover_channel":"","accounts":[{"type":"wa-bridge","account":"bridge","disabled":false},{"type":"cloudapi","account":"cloud","disabled":true}]}`},
	} {
		w := e.call(step.method, url, e.toks["studio"], step.body)
		wantCode(t, w, 200)
		var want any
		if err := json.Unmarshal([]byte(step.want), &want); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(jsonBody[any](t, w), want) {
			t.Fatalf("%s response = %s, want %s", step.method, w.Body, step.want)
		}
		after, err := engine.LoadRuntime(e.s.opts.Home, "own")
		if err != nil {
			t.Fatal(err)
		}
		if step.method == "PUT" && step.body == `{"topology":"","agent_outbound_channel":"wa-bridge:bridge"}` {
			if after.WhatsApp != nil {
				t.Fatal("WhatsApp block was not cleared")
			}
		} else if after.WhatsApp == nil || after.EchoHandoff() || after.ReadHandoff() {
			t.Fatal("echo_handoff or read_handoff changed")
		}
		stored, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var blocks map[string]any
		if err := yaml.Unmarshal(stored, &blocks); err != nil {
			t.Fatal(err)
		}
		delete(blocks, "whatsapp")
		if !reflect.DeepEqual(blocks, wantBlocks) {
			t.Fatal("stored non-WhatsApp blocks changed")
		}
		after.WhatsApp = before.WhatsApp
		if !reflect.DeepEqual(after, before) {
			t.Fatal("another runtime block changed")
		}
	}
}

func TestDeviceCodes_HTTPMintPairsOnceAndDevicesCannotMint(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	path := "/v1/devices/codes"
	body := `{"role":"client","tenant_id":"own"}`
	for _, name := range []string{"studio-own", "lead", "client-own"} {
		wantCode(t, e.call("POST", path, e.toks[name], body), 403)
	}
	for _, name := range []string{"studio-own", "client-own"} {
		for _, tenant := range []string{"foreign", "missing"} {
			wantCode(t, e.call("POST", path, e.toks[name], map[string]string{"role": "client", "tenant_id": tenant}), 403)
		}
	}
	d := e.device(t, devices.RoleStudio, "", devices.ScopeWrite)
	wantCode(t, e.call("POST", path, d.tok, body), 403)
	for _, bad := range []string{`{"role":"lead"}`, `{"role":"client"}`, `{"role":"studio","scopes":["bogus"]}`} {
		wantCode(t, e.call("POST", path, e.toks["studio"], bad), 400)
	}
	wantCode(t, e.call("POST", path, e.toks["studio"], `{"role":"client","tenant_id":"missing"}`), 404)
	w := e.call("POST", path, e.toks["studio"], body)
	wantCode(t, w, http.StatusOK)
	m := jsonBody[map[string]any](t, w)
	if w.Header().Get("Cache-Control") != "no-store" || len(m) != 5 || m["role"] != "client" || m["tenant_id"] != "own" ||
		!reflect.DeepEqual(m["scopes"], []any{"events", "read", "handoff", "push"}) {
		t.Fatal("incorrect code response")
	}
	wantExpires := time.UnixMilli(e.now.Load()).Add(devices.CodeTTL).UTC().Format(time.RFC3339)
	if m["expires_at"] != wantExpires {
		t.Errorf("expires_at = %v, want %s", m["expires_at"], wantExpires)
	}
	code, _ := m["code"].(string)
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pair := e.pairBody(code, key)
	wantCode(t, e.call("POST", "/v1/devices/pair", "", pair), 200)
	wantCode(t, e.call("POST", "/v1/devices/pair", "", pair), 401)
	var target string
	if err := e.db.QueryRow(`SELECT target_redacted FROM admin_audit WHERE action = ? AND decision = 'allow'`, "POST "+path).Scan(&target); err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"role=client", "tenant_id=own", "scopes=events,read,handoff,push"} {
		if !strings.Contains(target, field) {
			t.Errorf("audit missing %s", field)
		}
	}
	if code == "" || strings.Contains(target, code) {
		t.Fatal("invalid code or code in audit")
	}
	explicit := e.call("POST", path, e.toks["studio"], `{"role":"studio","scopes":["write","read","write"]}`)
	wantCode(t, explicit, 200)
	view := jsonBody[map[string]any](t, explicit)
	if view["role"] != "studio" || view["tenant_id"] != "" || !reflect.DeepEqual(view["scopes"], []any{"read", "write"}) {
		t.Fatal("incorrect explicit scopes or tenant")
	}

}

func TestWhatsAppAPI_ReloadErrorAfterSave(t *testing.T) {
	home, eng, srv := setupTwoTenantEngine(t)
	_, tok, err := CreateToken(t.Context(), eng.Store().Engine(), "studio", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	dir, err := home.TenantDir("tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	// Make the agent config stale so the engine cannot reload the runtime update.
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("profiles: ["), 0600); err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest("PUT", "http://localhost/v1/agents/tenant-a/whatsapp", strings.NewReader(`{"topology":"wabridge"}`))
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	wantCode(t, w, 200)
	got := jsonBody[map[string]any](t, w)
	if got["topology"] != "wabridge" || got["reload_error"] != "Configuration saved. The engine could not reload it." {
		t.Fatalf("response after reload failure = %v", got)
	}
	cfg, err := engine.LoadRuntime(home, "tenant-a")
	if err != nil || cfg.WhatsApp == nil || cfg.WhatsApp.Topology != "wabridge" {
		t.Fatalf("runtime update missing after reload failure (load error %v)", err)
	}
}

func TestWhatsAppAPI_ClearMergedTopology(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	path := filepath.Join(string(e.s.opts.Home), "agents", "own", "runtime.yaml")
	if err := os.WriteFile(path, []byte("<<: {whatsapp: {topology: wabridge}, retention_days: 3}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	url := "/v1/agents/own/whatsapp"
	w := e.call("PUT", url, e.toks["studio"], `{"topology":""}`)
	wantCode(t, w, 200)
	next, err := engine.LoadRuntime(e.s.opts.Home, "own")
	if err != nil {
		t.Fatal(err)
	}
	if next.WhatsApp != nil || next.RetentionDays != 3 {
		t.Fatal("clear did not override the inherited topology and preserve retention")
	}
}
