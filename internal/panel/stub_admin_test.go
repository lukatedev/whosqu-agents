package panel

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"sync"
)

// Synthetic fixtures shared by the screen tests and the demo server.
const (
	stubQR      = "2@SYNTHETIC-QR-PAYLOAD-0123456789abcdefghij"
	stubCode    = "QZ7M2-K9X4B"
	hostileName = "<img src=x onerror=alert(1)>"
)

type stubPrincipal struct{ role, scope, tenant, billing string }

var stubTokens = map[string]stubPrincipal{
	"demo-studio":        {"studio", "unscoped", "", "studio_hosted"},
	"demo-studio-scoped": {"studio", "tenant", "shop", "studio_hosted"},
	"demo-client-hosted": {"client", "tenant", "shop", "studio_hosted"},
	"demo-client-byok":   {"client", "tenant", "shop", "byok"},
}

// stubAdmin is a synthetic Admin API. It records every call and applies the
// role rules the real API applies, so the panel is tested against its authority.
type stubAdmin struct {
	mu     sync.Mutex
	calls  []string
	bodies map[string]string
	policy map[string]string
	pair   map[string]string
	keys   map[string]bool
	wa     map[string]string
	// hostile fills names, tools, reasons and accounts with markup.
	hostile bool
}

func (a *stubAdmin) pick(hostile, plain string) string {
	if a.hostile {
		return hostile
	}
	return plain
}

func newStubAdmin() *stubAdmin {
	return &stubAdmin{
		bodies: map[string]string{},
		policy: map[string]string{"sales": "default: allow\ntools:\n  send_file:\n    decision: ask_human\n"},
		pair:   map[string]string{},
		keys:   map[string]bool{"gemini": true},
		wa:     map[string]string{"topology": "hybrid", "agent_outbound_channel": "cloudapi:primary", "human_takeover_channel": "wa-bridge:main"},
	}
}

func (a *stubAdmin) record(r *http.Request, body string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := r.Method + " " + r.URL.Path
	a.calls = append(a.calls, k)
	a.bodies[k] = body
}

func (a *stubAdmin) called(call string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, c := range a.calls {
		if c == call {
			return true
		}
	}
	return false
}

func (a *stubAdmin) callCount() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.calls)
}

func (a *stubAdmin) body(call string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.bodies[call]
}

func (a *stubAdmin) writes() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []string
	for _, c := range a.calls {
		if !strings.HasPrefix(c, "GET ") {
			out = append(out, c)
		}
	}
	return out
}

func stubJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func stubErr(w http.ResponseWriter, code int, msg string) {
	stubJSON(w, code, map[string]string{"error": msg})
}

func (a *stubAdmin) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	tok := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	p, ok := stubTokens[tok]
	if !ok {
		stubErr(w, http.StatusUnauthorized, "unauthorized")
		return
	}
	var raw []byte
	if r.Body != nil {
		raw, _ = io.ReadAll(r.Body)
	}
	body := string(raw)
	if r.URL.Path != "/v1/status" {
		a.record(r, body)
	}
	unscoped := p.role == "studio" && p.scope == "unscoped"
	path := r.URL.Path
	switch {
	case r.Method == http.MethodGet && path == "/v1/status":
		tenants := map[string]any{
			"shop":   map[string]any{"name": "Acme Shop", "plan": "pro", "paused": false, "channels": map[string]string{"wa-bridge:main": "ready"}},
			"clinic": map[string]any{"name": "City Clinic", "plan": "starter", "paused": false},
		}
		if p.tenant != "" {
			tenants = map[string]any{"shop": tenants["shop"]}
		}
		stubJSON(w, 200, map[string]any{"ok": true, "role": p.role, "scope": p.scope, "sandbox_ok": true, "brain_state": "running", "tenants": tenants})
	case path == "/v1/agents/shop/business":
		stubJSON(w, 200, map[string]any{"name": "Acme Shop", "tone": "formal", "address": "Stored St 1"})
	case r.Method == http.MethodPost && (path == "/v1/agents/shop/pause" || path == "/v1/agents/shop/resume"):
		stubJSON(w, 200, map[string]any{"paused": strings.HasSuffix(path, "/pause")})
	case path == "/v1/agents/shop/client-settings" && r.Method == http.MethodGet:
		editable := []string{}
		if p.billing == "byok" {
			editable = []string{"name", "tone"}
		}
		stubJSON(w, 200, map[string]any{"billing_mode": p.billing, "editable": editable})
	case r.Method == http.MethodGet && path == "/v1/agents/shop/usage":
		if p.role == "client" && p.billing != "byok" {
			stubJSON(w, 200, map[string]any{"billing_mode": "studio_hosted", "requests_used": 37, "requests_limit": 100, "usage_percent": 37})
			return
		}
		stubJSON(w, 200, map[string]any{"billing_mode": p.billing, "usage": []map[string]any{{"day": "2026-12-10", "model": "m", "requests": 14, "cost_micro_usd": 2500000}}})
	case r.Method == http.MethodGet && path == "/v1/agents/shop/profiles":
		stubJSON(w, 200, map[string]any{"profiles": []map[string]string{{"id": "sales", "kind": "customer"}, {"id": "support", "kind": "customer"}}})
	case strings.HasPrefix(path, "/v1/agents/shop/profiles/") && strings.Contains(path, "/policy"):
		a.policyAPI(w, r, unscoped, body)
	case path == "/v1/agents/shop/whatsapp":
		a.whatsAppAPI(w, r, unscoped, body)
	case strings.HasPrefix(path, "/v1/agents/shop/channels/wa-bridge/") && strings.HasSuffix(path, "/pair"):
		a.pairAPI(w, r, unscoped)
	case strings.HasPrefix(path, "/v1/agents/shop/keys"):
		a.keysAPI(w, r, p, body)
	case path == "/v1/agents/shop/simulate" && r.Method == http.MethodPost:
		if p.role == "client" && strings.Contains(body, `"model":"real"`) {
			stubErr(w, 403, "the real model is available to studio tokens only")
			return
		}
		stubJSON(w, 200, map[string]any{"profile": "sales", "model": "fake", "turns": []map[string]any{{
			"message": "hola", "reply": a.pick(hostileName, "[Modelo de prueba] Recibí tu mensaje: hola"), "status": "ok",
			"tool_calls": []map[string]string{{"name": "memory_propose", "effect": "write_internal", "outcome": "simulated"}},
		}}})
	case path == "/v1/agents/shop/approvals" && r.Method == http.MethodGet:
		stubJSON(w, 200, map[string]any{"approvals": []map[string]any{
			{"id": "ap_1", "profile": "sales", "channel": "whatsapp", "tool": "send_file", "summary": "file=quote.pdf", "execution": false, "expires_at": "2026-12-11T12:00:00Z"},
			{"id": "ap_2", "profile": "support", "channel": "whatsapp", "tool": "run_script", "summary": "cmd=backup.sh", "execution": true, "expires_at": "2026-12-11T12:30:00Z"},
			{"id": "ap_3", "profile": "sales", "channel": "web", "tool": a.pick(hostileName, "send_invoice"), "summary": a.pick("<b>bold</b>", "to=client@example.test"), "execution": false, "expires_at": "2026-12-11T13:00:00Z"},
		}})
	case strings.HasPrefix(path, "/v1/agents/shop/approvals/") && r.Method == http.MethodPost:
		if !unscoped {
			stubErr(w, 403, "only an unscoped studio token may decide approvals")
			return
		}
		stubJSON(w, 200, map[string]bool{"ok": true})
	case path == "/v1/agents/shop/payments" && r.Method == http.MethodGet:
		stubJSON(w, 200, map[string]any{"payments": []map[string]any{
			{"id": "pay_1", "status": "pending", "priority": "high", "method": "nequi", "amount": "125000.00", "currency": "COP", "reference": a.pick("<b>TX</b>", "TX-9981"), "paid_at": "2026-12-10T00:00:00Z", "profile": "sales", "proof_name": "proof.png", "proof_mime": "image/png", "confirmation_matched": true, "created_at": "2026-12-10T12:00:00Z"},
			{"id": "pay_2", "status": "pending", "priority": "normal", "method": "nequi", "amount": "50000.00", "currency": "COP", "reference": "", "paid_at": "2026-12-10T00:00:00Z", "profile": "sales", "proof_name": "", "proof_mime": "application/pdf", "confirmation_matched": false, "created_at": "2026-12-10T13:00:00Z"},
		}})
	case strings.HasPrefix(path, "/v1/agents/shop/payments/") && strings.HasSuffix(path, "/decision") && r.Method == http.MethodPost:
		if !unscoped {
			stubErr(w, 403, "only an unscoped studio token may decide payments")
			return
		}
		stubJSON(w, 200, map[string]bool{"ok": true})
	case path == "/v1/devices" && r.Method == http.MethodGet:
		a.devicesAPI(w, p)
	case path == "/v1/devices/codes" && r.Method == http.MethodPost:
		if !unscoped {
			stubErr(w, 403, "forbidden")
			return
		}
		var in struct {
			Role     string   `json:"role"`
			TenantID string   `json:"tenant_id"`
			Scopes   []string `json:"scopes"`
		}
		_ = json.Unmarshal(raw, &in)
		if in.Role == "client" && in.TenantID == "" {
			stubErr(w, 400, "invalid device role, tenant or scopes")
			return
		}
		stubJSON(w, 200, map[string]any{"code": stubCode, "expires_at": "2026-12-11T10:10:00Z", "role": in.Role, "tenant_id": in.TenantID, "scopes": in.Scopes})
	case strings.HasPrefix(path, "/v1/devices/") && r.Method == http.MethodDelete:
		stubJSON(w, 200, map[string]bool{"ok": true})
	default:
		stubErr(w, 404, "not found")
	}
}

func (a *stubAdmin) policyAPI(w http.ResponseWriter, r *http.Request, unscoped bool, body string) {
	if !unscoped {
		stubErr(w, 403, "forbidden")
		return
	}
	parts := strings.Split(r.URL.Path, "/")
	profile := parts[5]
	switch {
	case r.Method == http.MethodGet:
		a.mu.Lock()
		text, exists := a.policy[profile]
		a.mu.Unlock()
		stubJSON(w, 200, map[string]any{"exists": exists, "spec": nil, "yaml": text})
	case r.Method == http.MethodPut:
		if strings.Contains(body, "bogus") {
			stubErr(w, 400, "policy spec: field bogus not found in type policy.Spec")
			return
		}
		a.mu.Lock()
		a.policy[profile] = body
		a.mu.Unlock()
		stubJSON(w, 200, map[string]bool{"ok": true})
	case strings.HasSuffix(r.URL.Path, "/simulate"):
		var in struct {
			Tool string          `json:"tool"`
			Spec json.RawMessage `json:"spec"`
		}
		_ = json.Unmarshal([]byte(body), &in)
		if strings.Contains(string(in.Spec), "bogus") {
			stubErr(w, 400, "policy spec: field bogus not found in type policy.Spec")
			return
		}
		switch in.Tool {
		case "send_file":
			stubJSON(w, 200, map[string]any{"decision": "ask_human", "reason": "policy.tool_rule", "tool_known": true})
		case "hostile_reason":
			stubJSON(w, 200, map[string]any{"decision": "deny", "reason": "<script>alert(2)</script>", "tool_known": true})
		case "mystery_tool":
			stubJSON(w, 200, map[string]any{"decision": "deny", "reason": "policy.not_allowlisted", "tool_known": false})
		default:
			stubJSON(w, 200, map[string]any{"decision": "allow", "reason": "policy.default", "tool_known": true})
		}
	}
}

func (a *stubAdmin) whatsAppAPI(w http.ResponseWriter, r *http.Request, unscoped bool, body string) {
	if !unscoped {
		stubErr(w, 403, "forbidden")
		return
	}
	if r.Method == http.MethodPut {
		var in map[string]string
		_ = json.Unmarshal([]byte(body), &in)
		if in["topology"] == "hybrid" && in["agent_outbound_channel"] == in["human_takeover_channel"] {
			stubErr(w, 400, "runtime.yaml: hybrid needs two different channels")
			return
		}
		a.mu.Lock()
		a.wa = in
		a.mu.Unlock()
	}
	a.mu.Lock()
	cfg := a.wa
	a.mu.Unlock()
	accounts := []map[string]any{
		{"type": "wa-bridge", "account": "main", "disabled": false},
		{"type": "wa-bridge", "account": "backup", "disabled": false},
		{"type": "cloudapi", "account": "primary", "disabled": false},
	}
	if a.hostile {
		accounts = append(accounts, map[string]any{"type": "wa-bridge", "account": "<i>acct</i>", "disabled": false})
	}
	stubJSON(w, 200, map[string]any{
		"topology": cfg["topology"], "agent_outbound_channel": cfg["agent_outbound_channel"], "human_takeover_channel": cfg["human_takeover_channel"],
		"accounts": accounts,
	})
}

func (a *stubAdmin) pairAPI(w http.ResponseWriter, r *http.Request, unscoped bool) {
	if !unscoped {
		stubErr(w, 403, "forbidden")
		return
	}
	account := strings.Split(r.URL.Path, "/")[6]
	a.mu.Lock()
	defer a.mu.Unlock()
	if r.Method == http.MethodPost {
		a.pair[account] = "pending"
	}
	state, ok := a.pair[account]
	if !ok {
		stubErr(w, 404, "not found")
		return
	}
	if account == "backup" {
		state = "expired"
	}
	view := map[string]string{"state": state, "expires_at": "2026-12-11T10:03:00Z"}
	if state == "pending" {
		view["qr"] = stubQR
	}
	stubJSON(w, 200, view)
}

func (a *stubAdmin) keysAPI(w http.ResponseWriter, r *http.Request, p stubPrincipal, body string) {
	if p.role == "client" && p.billing != "byok" {
		stubErr(w, 403, "keys are managed by the provider")
		return
	}
	parts := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	provider := ""
	if len(parts) > 4 {
		provider = parts[4]
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	switch {
	case r.Method == http.MethodGet:
		providers := []map[string]any{}
		for _, n := range []string{"anthropic", "gemini", "openai", "opencode-go"} {
			providers = append(providers, map[string]any{"provider": n, "configured": a.keys[n]})
		}
		out := map[string]any{"providers": providers}
		if p.role == "studio" {
			out["keys"] = []string{"GEMINI_API_KEY"}
		}
		stubJSON(w, 200, out)
	case r.Method == http.MethodPut:
		if strings.Contains(body, "bad-key") {
			stubErr(w, 502, "provider could not verify key")
			return
		}
		a.keys[provider] = true
		stubJSON(w, 200, map[string]any{"provider": provider, "stored": true})
	case r.Method == http.MethodPost:
		stubJSON(w, 200, map[string]any{"provider": provider, "verified": true})
	case r.Method == http.MethodDelete:
		delete(a.keys, provider)
		stubJSON(w, 200, map[string]bool{"deleted": true})
	}
}

func (a *stubAdmin) devicesAPI(w http.ResponseWriter, p stubPrincipal) {
	devs := []map[string]any{
		{"id": "dev_1", "name": a.pick(hostileName, "Owner phone"), "role": "studio", "scope": "unscoped", "scopes": []string{"events", "read", "approvals"}, "created_at": "2026-12-01T09:00:00Z", "last_seen": "2026-12-10T21:30:00Z", "push": map[string]string{"kind": "ntfy", "host": "ntfy.example.test"}},
		{"id": "dev_2", "name": "Counter tablet", "role": "client", "scope": "tenant", "tenant_id": "shop", "scopes": []string{"events", "read"}, "created_at": "2026-12-05T15:20:00Z"},
		{"id": "dev_3", "name": "Old phone", "role": "client", "scope": "tenant", "tenant_id": "shop", "scopes": []string{"read"}, "created_at": "2026-11-20T08:00:00Z", "revoked_at": "2026-12-02T10:00:00Z"},
	}
	if p.role == "client" {
		devs = devs[1:]
	}
	stubJSON(w, 200, map[string]any{"devices": devs})
}
