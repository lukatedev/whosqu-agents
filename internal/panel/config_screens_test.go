package panel

import (
	"encoding/base64"
	"html"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

type harness struct {
	t    *testing.T
	p    *Server
	stub *stubAdmin
	ses  map[string]*sessionEntry
}

func newHarness(t *testing.T, hostile bool) *harness {
	t.Helper()
	stub := newStubAdmin()
	stub.hostile = hostile
	p, err := New(Options{AdminHandler: stub})
	if err != nil {
		t.Fatal(err)
	}
	return &harness{t: t, p: p, stub: stub, ses: map[string]*sessionEntry{}}
}

func (h *harness) as(token string) *sessionEntry {
	if se := h.ses[token]; se != nil {
		return se
	}
	pr := stubTokens[token]
	se, err := h.p.createSession(token, pr.role, pr.scope)
	if err != nil {
		h.t.Fatal(err)
	}
	h.ses[token] = se
	return se
}

func (h *harness) do(se *sessionEntry, method, path string, form url.Values, header map[string]string) *httptest.ResponseRecorder {
	h.t.Helper()
	r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: se.id})
	for k, v := range header {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.p.ServeHTTP(w, r)
	return w
}

func (h *harness) get(token, path string) *httptest.ResponseRecorder {
	h.t.Helper()
	return h.do(h.as(token), http.MethodGet, path, nil, nil)
}

// post sends a form with the session's CSRF token.
func (h *harness) post(token, path string, form url.Values) *httptest.ResponseRecorder {
	h.t.Helper()
	se := h.as(token)
	f := url.Values{"csrf": {se.csrf}}
	for k, v := range form {
		f[k] = v
	}
	return h.do(se, http.MethodPost, path, f, nil)
}

func mustContain(t *testing.T, label, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Fatalf("%s: missing %q in:\n%s", label, w, body)
		}
	}
}

func mustNotContain(t *testing.T, label, body string, bad ...string) {
	t.Helper()
	for _, b := range bad {
		if strings.Contains(body, b) {
			t.Fatalf("%s: unexpected %q", label, b)
		}
	}
}

// newPOSTs are every POST target added by the configuration screens.
var newPOSTs = []struct {
	path string
	form url.Values
}{
	{"/panel/agents/shop/policy", url.Values{"action": {"save"}, "profile": {"sales"}, "spec": {"default: allow"}}},
	{"/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "tool": {"send_file"}}},
	{"/panel/agents/shop/whatsapp", url.Values{"action": {"save"}, "topology": {"wabridge"}}},
	{"/panel/agents/shop/whatsapp", url.Values{"action": {"pair"}, "account": {"main"}}},
	{"/panel/devices", url.Values{"action": {"newcode"}, "role": {"studio"}, "scopes": {"read"}}},
	{"/panel/devices/dev_2/revoke", url.Values{"confirm": {"yes"}}},
	{"/panel/agents/shop/keys", url.Values{"action": {"save"}, "provider": {"gemini"}, "key": {"k"}}},
	{"/panel/agents/shop/keys/gemini/remove", url.Values{"confirm": {"yes"}}},
	{"/panel/agents/shop/approvals", url.Values{"action": {"approve"}, "id": {"ap_1"}}},
	{"/panel/agents/shop/payments", url.Values{"decision": {"confirmed"}, "id": {"pay_1"}}},
	{"/panel/agents/shop/simulate", url.Values{"profile": {"sales"}, "messages": {"hola"}}},
}

func TestScreens_RefuseMissingCSRFAndCrossOriginOnEveryPOST(t *testing.T) {
	h := newHarness(t, false)
	se := h.as("demo-studio")
	for _, tc := range newPOSTs {
		if w := h.do(se, http.MethodPost, tc.path, tc.form, nil); w.Code != http.StatusForbidden {
			t.Fatalf("POST %s without csrf: %d, want 403", tc.path, w.Code)
		}
		f := url.Values{"csrf": {se.csrf}}
		for k, v := range tc.form {
			f[k] = v
		}
		if w := h.do(se, http.MethodPost, tc.path, f, map[string]string{"Origin": "https://evil.example"}); w.Code != http.StatusForbidden {
			t.Fatalf("POST %s cross-origin: %d, want 403", tc.path, w.Code)
		}
		// CSRF in the query string only is never accepted.
		w := h.do(se, http.MethodPost, tc.path+"?csrf="+se.csrf, tc.form, nil)
		if w.Code != http.StatusBadRequest {
			t.Fatalf("POST %s with csrf in query: %d, want 400", tc.path, w.Code)
		}
	}
	if n := h.stub.callCount(); n != 0 {
		t.Fatalf("refused POSTs reached the Admin API %d times: %v", n, h.stub.calls)
	}
}

func TestScreens_UnscopedScreensRefuseScopedStudioAndClients(t *testing.T) {
	for _, token := range []string{"demo-studio-scoped", "demo-client-byok", "demo-client-hosted"} {
		h := newHarness(t, false)
		for _, path := range []string{"/panel/agents/shop/policy", "/panel/agents/shop/whatsapp"} {
			if w := h.get(token, path); w.Code != http.StatusForbidden {
				t.Fatalf("%s GET %s: %d, want 403", token, path, w.Code)
			}
		}
		for _, tc := range newPOSTs {
			if strings.Contains(tc.path, "keys") || strings.Contains(tc.path, "revoke") || strings.Contains(tc.path, "simulate") {
				continue
			}
			if w := h.post(token, tc.path, tc.form); w.Code != http.StatusForbidden {
				t.Fatalf("%s POST %s %v: %d, want 403", token, tc.path, tc.form, w.Code)
			}
		}
		if w := h.get(token, "/panel/devices"); w.Code != http.StatusOK || strings.Contains(w.Body.String(), "Create pairing code") {
			t.Fatalf("%s devices page must list devices without the pairing form: %d", token, w.Code)
		}
		w := h.get(token, "/panel/agents/shop/approvals")
		if w.Code != http.StatusOK || strings.Contains(w.Body.String(), ">Approve<") || !strings.Contains(w.Body.String(), "Read-only") {
			t.Fatalf("%s approvals must be read-only: %d", token, w.Code)
		}
		mustNotContain(t, token+" tabs", w.Body.String(), "/panel/agents/shop/policy", "/panel/agents/shop/whatsapp")
		for _, c := range h.stub.writes() {
			t.Fatalf("%s reached a write on the Admin API: %s", token, c)
		}
	}
}

func TestScreens_NavigationFollowsRole(t *testing.T) {
	h := newHarness(t, false)
	studio := h.get("demo-studio", "/panel/agents/shop/keys").Body.String()
	mustContain(t, "studio", studio, "/panel/devices", "/panel/agents/shop/policy", "/panel/agents/shop/whatsapp", "/panel/agents/shop/logs")
	client := h.get("demo-client-byok", "/panel/agents/shop/keys").Body.String()
	mustContain(t, "client", client, "/panel/devices", "/panel/agents/shop/approvals")
	mustNotContain(t, "client", client, "/panel/agents/shop/policy", "/panel/agents/shop/contacts", "/panel/agents/shop/logs")
}

func TestScreens_HostileValuesAreEscaped(t *testing.T) {
	h := newHarness(t, true)
	for _, path := range []string{"/panel/devices", "/panel/agents/shop/approvals", "/panel/agents/shop/whatsapp", "/panel/devices/dev_1/revoke"} {
		w := h.get("demo-studio", path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, w.Code)
		}
		mustNotContain(t, path, w.Body.String(), "<img src=x", "<b>bold</b>", "<i>acct</i>", "<script>alert")
		mustContain(t, path, w.Body.String(), "&lt;")
	}
	w := h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "tool": {"hostile_reason"}})
	if w.Code != http.StatusOK {
		t.Fatalf("simulate: %d", w.Code)
	}
	mustNotContain(t, "simulate reason", w.Body.String(), "<script>alert(2)")
	mustContain(t, "simulate reason", w.Body.String(), "&lt;script&gt;alert(2)")
	// A typed tool name is echoed back escaped too.
	w = h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "tool": {"<svg onload=1>"}})
	mustNotContain(t, "typed tool", w.Body.String(), "<svg onload=1>")
}

func TestPolicy_SimulateNeverSavesAndRunsTheEditorText(t *testing.T) {
	h := newHarness(t, false)
	spec := "default: deny\ntools:\n  send_file:\n    decision: ask_human\n"
	w := h.post("demo-studio", "/panel/agents/shop/policy", url.Values{
		"action": {"simulate"}, "profile": {"sales"}, "spec": {spec}, "tool": {"send_file"}, "args": {"{\"path\": \"a.txt\"}"}, "trust": {"customer"}, "tainted": {"yes"},
	})
	if w.Code != http.StatusOK {
		t.Fatalf("simulate: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	mustContain(t, "result", body, "ask_human", "policy.tool_rule", "The rule for this tool matched.", "Nothing is saved")
	if !strings.Contains(body, "default: deny") || !strings.Contains(body, `value="send_file"`) {
		t.Fatal("simulate dropped what was typed")
	}
	for _, c := range h.stub.writes() {
		if strings.HasPrefix(c, "PUT ") {
			t.Fatalf("simulate saved the policy: %s", c)
		}
	}
	sent := h.stub.body("POST /v1/agents/shop/profiles/sales/policy/simulate")
	mustContain(t, "simulate request", sent, `"spec":{`, `"default":"deny"`, `"tainted":true`, `"trust":"customer"`, `"path":"a.txt"`)

	// An empty editor sends no spec, so the API uses the stored policy.
	h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "tool": {"x"}})
	if sent := h.stub.body("POST /v1/agents/shop/profiles/sales/policy/simulate"); strings.Contains(sent, "spec") {
		t.Fatalf("empty editor must send no spec: %s", sent)
	}
	// Unknown tools are called out.
	w = h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "tool": {"mystery_tool"}})
	mustContain(t, "unknown tool", w.Body.String(), "fail closed", "not in the profile")
}

func TestPolicy_InvalidSpecShowsAPIErrorAndKeepsTypedText(t *testing.T) {
	h := newHarness(t, false)
	typed := "default: allow\nbogus: 1\n"
	for _, action := range []string{"save", "simulate"} {
		w := h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {action}, "profile": {"sales"}, "spec": {typed}, "tool": {"x"}})
		if w.Code != http.StatusBadRequest {
			t.Fatalf("%s: %d, want 400", action, w.Code)
		}
		mustContain(t, action, w.Body.String(), "field bogus not found", `id="spec-error"`, `aria-describedby="spec-error"`, "bogus: 1")
	}
	if got := h.stub.body("PUT /v1/agents/shop/profiles/sales/policy"); got != typed {
		t.Fatalf("PUT body %q, want exactly the typed text", got)
	}
	if h.stub.policy["sales"] == typed {
		t.Fatal("invalid spec was stored")
	}
	// A valid save sends the text untouched and redirects.
	ok := "default: allow\n"
	w := h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"save"}, "profile": {"sales"}, "spec": {ok}})
	if w.Code != http.StatusSeeOther || !strings.Contains(w.Header().Get("Location"), "notice=saved") {
		t.Fatalf("save: %d %s", w.Code, w.Header().Get("Location"))
	}
	if got := h.stub.body("PUT /v1/agents/shop/profiles/sales/policy"); got != ok {
		t.Fatalf("PUT body %q", got)
	}
	// YAML that does not parse is reported next to the editor without calling the API.
	before := h.stub.callCount()
	w = h.post("demo-studio", "/panel/agents/shop/policy", url.Values{"action": {"simulate"}, "profile": {"sales"}, "spec": {"a: [unclosed"}, "tool": {"x"}})
	if w.Code != http.StatusBadRequest || !strings.Contains(w.Body.String(), "not valid YAML or JSON") || !strings.Contains(w.Body.String(), "a: [unclosed") {
		t.Fatalf("unparsable spec: %d", w.Code)
	}
	for _, c := range h.stub.calls[before:] {
		if strings.Contains(c, "simulate") {
			t.Fatal("an unparsable spec reached simulate")
		}
	}
}

func TestPolicy_ShowsCurrentSpecAndNoFileCopy(t *testing.T) {
	h := newHarness(t, false)
	w := h.get("demo-studio", "/panel/agents/shop/policy?profile=sales")
	mustContain(t, "sales", w.Body.String(), "default: allow", "ask_human", `<option value="support">`)
	w = h.get("demo-studio", "/panel/agents/shop/policy?profile=support")
	mustContain(t, "support", w.Body.String(), "No policy file is stored", "default: allow")
	if w := h.get("demo-studio", "/panel/agents/shop/policy?profile=nope"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown profile: %d", w.Code)
	}
}

func TestWhatsApp_TopologyAccountsAndSave(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-studio", "/panel/agents/shop/whatsapp").Body.String()
	mustContain(t, "page", body, `<option value="hybrid" selected>`, `<option value="cloudapi:primary" selected>`, `<option value="wa-bridge:main" selected>`, "Link device")
	mustNotContain(t, "idle page", body, `http-equiv="refresh"`, `<img class="qr"`)

	w := h.post("demo-studio", "/panel/agents/shop/whatsapp", url.Values{"action": {"save"}, "topology": {"hybrid"}, "agent_outbound_channel": {"wa-bridge:main"}, "human_takeover_channel": {"wa-bridge:main"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("invalid topology: %d", w.Code)
	}
	mustContain(t, "error", w.Body.String(), "hybrid needs two different channels", `id="wa-error"`, `<option value="hybrid" selected>`)
	w = h.post("demo-studio", "/panel/agents/shop/whatsapp", url.Values{"action": {"save"}, "topology": {"wabridge"}, "agent_outbound_channel": {"wa-bridge:main"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", w.Code)
	}
	if got := h.stub.body("PUT /v1/agents/shop/whatsapp"); !strings.Contains(got, `"topology":"wabridge"`) {
		t.Fatalf("PUT body %s", got)
	}
	if w := h.post("demo-studio", "/panel/agents/shop/whatsapp", url.Values{"action": {"save"}, "topology": {"nope"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown topology: %d", w.Code)
	}
}

var pngImg = regexp.MustCompile(`<img class="qr" src="data:image/png;base64,([^"]+)"`)

func TestWhatsApp_PairingDrawsTheQRServerSideAndNeverLeaksIt(t *testing.T) {
	h := newHarness(t, false)
	w := h.post("demo-studio", "/panel/agents/shop/whatsapp", url.Values{"action": {"pair"}, "account": {"main"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("start: %d", w.Code)
	}
	loc := w.Header().Get("Location")
	if loc != "/panel/agents/shop/whatsapp?pair=main" {
		t.Fatalf("Location %q", loc)
	}
	mustNotContain(t, "start response", w.Body.String()+strings.Join(w.Header().Values("Set-Cookie"), ";")+loc, stubQR, "SYNTHETIC-QR")
	w = h.get("demo-studio", loc)
	body := w.Body.String()
	mustContain(t, "pending", body, `<meta http-equiv="refresh" content="3">`, "Pairing is active until Dec 11, 2026 10:03 UTC", "Linked devices")
	m := pngImg.FindStringSubmatch(body)
	if m == nil {
		t.Fatal("no PNG data URL in page")
	}
	png, err := base64.StdEncoding.DecodeString(html.UnescapeString(m[1]))
	if err != nil || len(png) < 100 || string(png[1:4]) != "PNG" {
		t.Fatalf("not a PNG: %v", err)
	}
	mustNotContain(t, "pending page", body+strings.Join(w.Header().Values("Set-Cookie"), ";"), stubQR, "SYNTHETIC-QR")

	// Other states: no refresh, no image, plain wording.
	h.stub.pair["main"] = "paired"
	body = h.get("demo-studio", loc).Body.String()
	mustContain(t, "linked", body, "Device linked.")
	mustNotContain(t, "linked", body, `http-equiv="refresh"`, `<img class="qr"`)
	h.stub.pair["backup"] = "expired"
	body = h.get("demo-studio", "/panel/agents/shop/whatsapp?pair=backup").Body.String()
	mustContain(t, "expired", body, "The code expired", "Start pairing")
	mustNotContain(t, "expired", body, `http-equiv="refresh"`, `<img class="qr"`)
	h.stub.pair["main"] = "failed"
	mustContain(t, "failed", h.get("demo-studio", loc).Body.String(), "Pairing failed")
	body = h.get("demo-studio", "/panel/agents/shop/whatsapp?pair=nope").Body.String()
	mustNotContain(t, "unknown account", body, "Link device:")
	if w := h.post("demo-studio", "/panel/agents/shop/whatsapp", url.Values{"action": {"pair"}, "account": {"../x"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("bad account: %d", w.Code)
	}
}

func TestDevices_PairingCodeAppearsOnlyInTheCreatingResponse(t *testing.T) {
	h := newHarness(t, false)
	se := h.as("demo-studio")
	w := h.post("demo-studio", "/panel/devices", url.Values{"action": {"newcode"}, "role": {"client"}, "agent": {"shop"}, "scopes": {"events", "read"}})
	if w.Code != http.StatusOK {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	body := w.Body.String()
	mustContain(t, "code", body, stubCode, "Dec 11, 2026 10:10 UTC", "Shown once")
	if strings.Count(body, stubCode) != 1 {
		t.Fatal("code printed more than once")
	}
	mustNotContain(t, "headers", strings.Join(w.Header().Values("Set-Cookie"), ";")+w.Header().Get("Location"), stubCode)
	if !strings.Contains(w.Header().Get("Cache-Control"), "no-store") {
		t.Fatal("code response must not be cacheable")
	}
	mustNotContain(t, "later list", h.get("demo-studio", "/panel/devices").Body.String(), stubCode)
	for _, v := range []string{se.id, se.token, se.csrf} {
		mustNotContain(t, "session", v, stubCode)
	}
	if got := h.stub.body("POST /v1/devices/codes"); !strings.Contains(got, `"role":"client"`) || !strings.Contains(got, `"tenant_id":"shop"`) {
		t.Fatalf("code request %s", got)
	}
	// The API's refusal is shown and the form keeps its choices.
	w = h.post("demo-studio", "/panel/devices", url.Values{"action": {"newcode"}, "role": {"client"}, "scopes": {"read"}})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("client without agent: %d", w.Code)
	}
	mustContain(t, "error", w.Body.String(), "invalid device role, tenant or scopes", `id="code-error"`)
	mustNotContain(t, "error", w.Body.String(), stubCode)
	if w := h.post("demo-studio", "/panel/devices", url.Values{"action": {"newcode"}, "role": {"client"}, "scopes": {"root"}}); w.Code != http.StatusBadRequest {
		t.Fatalf("unknown scope: %d", w.Code)
	}
}

func TestDevices_TableAndRevokeNeedsAConfirmStepWithoutJS(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-studio", "/panel/devices").Body.String()
	mustContain(t, "table", body, "Owner phone", "Counter tablet", "ntfy ntfy.example.test", "Never", "All agents", "Revoked", `href="/panel/devices/dev_2/revoke"`, `<span class="nw">Dec 1, 2026</span> <span class="nw">09:00 UTC</span>`)
	mustNotContain(t, "table", body, "/panel/devices/dev_3/revoke")

	w := h.get("demo-studio", "/panel/devices/dev_2/revoke")
	mustContain(t, "confirm", w.Body.String(), "Revoke Counter tablet?", `name="confirm" value="yes"`)
	if h.stub.called("DELETE /v1/devices/dev_2") {
		t.Fatal("the confirm page revoked the device")
	}
	if w := h.post("demo-studio", "/panel/devices/dev_2/revoke", nil); w.Code != http.StatusBadRequest || h.stub.called("DELETE /v1/devices/dev_2") {
		t.Fatalf("revoke without confirm: %d", w.Code)
	}
	w = h.post("demo-studio", "/panel/devices/dev_2/revoke", url.Values{"confirm": {"yes"}})
	if w.Code != http.StatusSeeOther || !h.stub.called("DELETE /v1/devices/dev_2") {
		t.Fatalf("confirmed revoke: %d", w.Code)
	}
	if w := h.get("demo-studio", "/panel/devices/nope/revoke"); w.Code != http.StatusNotFound {
		t.Fatalf("unknown device: %d", w.Code)
	}
	// A client sees only its own devices.
	mustNotContain(t, "client", h.get("demo-client-byok", "/panel/devices").Body.String(), "Owner phone")
}

func TestKeys_ProvidersAddReplaceVerifyRemove(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-studio", "/panel/agents/shop/keys").Body.String()
	mustContain(t, "studio", body, "GEMINI_API_KEY", "Configured", "Not configured", "Verify and replace", "Verify and save", "Verify stored key", "/keys/gemini/remove", `<label for="key-anthropic">API key for anthropic</label>`)

	typed := "sk-synthetic-typed-key"
	w := h.post("demo-studio", "/panel/agents/shop/keys", url.Values{"action": {"save"}, "provider": {"openai"}, "key": {typed + "-bad-key"}})
	if w.Code != http.StatusBadGateway {
		t.Fatalf("bad key: %d", w.Code)
	}
	mustContain(t, "bad key", w.Body.String(), "provider could not verify key")
	mustNotContain(t, "bad key", w.Body.String(), typed)
	if w := h.post("demo-studio", "/panel/agents/shop/keys", url.Values{"action": {"save"}, "provider": {"openai"}, "key": {"  "}}); w.Code != http.StatusBadRequest {
		t.Fatalf("empty key: %d", w.Code)
	}
	if w := h.post("demo-studio", "/panel/agents/shop/keys", url.Values{"action": {"verify"}, "provider": {"gemini"}}); w.Code != http.StatusSeeOther || !h.stub.called("POST /v1/agents/shop/keys/gemini/verify") {
		t.Fatalf("verify: %d", w.Code)
	}
	if w := h.get("demo-studio", "/panel/agents/shop/keys/gemini/remove"); !strings.Contains(w.Body.String(), "Remove the gemini key?") || h.stub.called("DELETE /v1/agents/shop/keys/gemini") {
		t.Fatal("remove must ask first")
	}
	if w := h.post("demo-studio", "/panel/agents/shop/keys/gemini/remove", nil); w.Code != http.StatusBadRequest {
		t.Fatalf("remove without confirm: %d", w.Code)
	}
	if w := h.post("demo-studio", "/panel/agents/shop/keys/gemini/remove", url.Values{"confirm": {"yes"}}); w.Code != http.StatusSeeOther || !h.stub.called("DELETE /v1/agents/shop/keys/gemini") {
		t.Fatalf("remove: %d", w.Code)
	}
	// A byok client manages keys but never sees vault references.
	cl := h.get("demo-client-byok", "/panel/agents/shop/keys").Body.String()
	mustContain(t, "byok client", cl, "Not configured", "Verify and save")
	mustNotContain(t, "byok client", cl, "GEMINI_API_KEY")
}

func TestKeys_StudioHostedClientGetsASentenceNotAForm(t *testing.T) {
	h := newHarness(t, false)
	w := h.get("demo-client-hosted", "/panel/agents/shop/keys")
	if w.Code != http.StatusOK {
		t.Fatalf("status %d", w.Code)
	}
	mustContain(t, "hosted", w.Body.String(), "Keys are managed by the provider")
	mustNotContain(t, "hosted", w.Body.String(), `type="password"`, "Verify and save", "/keys/")
	w = h.post("demo-client-hosted", "/panel/agents/shop/keys", url.Values{"action": {"save"}, "provider": {"gemini"}, "key": {"k"}})
	mustContain(t, "hosted submit", w.Body.String(), "Keys are managed by the provider")
	mustNotContain(t, "hosted submit", w.Body.String(), `type="password"`)
}

func TestApprovals_ExecutionToolsHaveNoButtons(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-studio", "/panel/agents/shop/approvals").Body.String()
	mustContain(t, "queue", body, "run_script", "cmd=backup.sh", "support", "whatsapp", `<span class="nw">Dec 11,</span> <span class="nw">12:30 UTC</span>`)
	if !strings.Contains(html.UnescapeString(body), "Decided only in the owner's direct chat") {
		t.Fatal("execution rows must say where they are decided")
	}
	if n := strings.Count(body, `value="approve"`); n != 2 {
		t.Fatalf("approve buttons: %d, want 2 (not for the execution tool)", n)
	}
	if strings.Contains(body, `value="ap_2"`) {
		t.Fatal("execution approval must not carry a decision form")
	}
	w := h.post("demo-studio", "/panel/agents/shop/approvals", url.Values{"action": {"approve"}, "id": {"ap_2"}})
	if w.Code != http.StatusForbidden || h.stub.called("POST /v1/agents/shop/approvals/ap_2") {
		t.Fatalf("approving an execution tool: %d", w.Code)
	}
	w = h.post("demo-studio", "/panel/agents/shop/approvals", url.Values{"action": {"deny"}, "id": {"ap_1"}})
	if w.Code != http.StatusSeeOther || !strings.Contains(h.stub.body("POST /v1/agents/shop/approvals/ap_1"), `"approve":false`) {
		t.Fatalf("deny: %d", w.Code)
	}
}

func TestPayments_ListShowsPriorityAndOnlyUnscopedStudioDecides(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-studio", "/panel/agents/shop/payments").Body.String()
	mustContain(t, "queue", body, "125000.00 COP", "High: bank email matched", "Normal", "TX-9981", `name="decision" value="confirmed"`, `name="decision" value="rejected"`)
	if n := strings.Count(body, `name="decision" value="confirmed"`); n != 2 {
		t.Fatalf("one decision form per row: %d", n)
	}
	if w := h.get("demo-client-hosted", "/panel/agents/shop/payments"); w.Code != http.StatusOK ||
		strings.Contains(w.Body.String(), `value="confirmed"`) || !strings.Contains(w.Body.String(), "Read-only") {
		t.Fatalf("client view: %d", w.Code)
	}
	w := h.post("demo-studio", "/panel/agents/shop/payments", url.Values{"decision": {"confirmed"}, "id": {"pay_1"}, "note": {"seen"}})
	if w.Code != http.StatusSeeOther || !strings.Contains(h.stub.body("POST /v1/agents/shop/payments/pay_1/decision"), `"decision":"confirmed"`) {
		t.Fatalf("confirm: %d", w.Code)
	}
	for _, bad := range []url.Values{{"decision": {"approved"}, "id": {"pay_1"}}, {"decision": {"confirmed"}, "id": {"../x"}}} {
		if w := h.post("demo-studio", "/panel/agents/shop/payments", bad); w.Code != http.StatusBadRequest {
			t.Fatalf("%v: %d, want 400", bad, w.Code)
		}
	}
	if w := h.post("demo-client-hosted", "/panel/agents/shop/payments", url.Values{"decision": {"confirmed"}, "id": {"pay_1"}}); w.Code != http.StatusForbidden {
		t.Fatalf("client decision: %d, want 403", w.Code)
	}
}

func TestUsage_StudioHostedClientSeesRequestsNotMoney(t *testing.T) {
	h := newHarness(t, false)
	for _, path := range []string{"/panel", "/panel/agents/shop"} {
		w := h.get("demo-client-hosted", path)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: %d", path, w.Code)
		}
		body := w.Body.String()
		mustContain(t, path, body, "<strong>37</strong> of 100 requests used today", `<progress class="meter" max="100" value="37"`)
		mustNotContain(t, path, body, "$", "USD", "usd", "Cost", "token", "Token", "model", "Approvals preview", "Errors")
	}
	// Studio and byok clients keep the money view.
	mustContain(t, "studio", h.get("demo-studio", "/panel").Body.String(), "Cost today")
	body := h.get("demo-client-byok", "/panel/agents/shop").Body.String()
	mustContain(t, "byok", body, "$")
	mustNotContain(t, "byok", body, "<progress")
}

func TestScreens_KeepTheStrictCSPAndNeverCache(t *testing.T) {
	h := newHarness(t, false)
	for _, path := range []string{"/panel/agents/shop/policy", "/panel/agents/shop/whatsapp?pair=main", "/panel/devices", "/panel/agents/shop/keys", "/panel/agents/shop/approvals"} {
		w := h.get("demo-studio", path)
		csp := w.Header().Get("Content-Security-Policy")
		for _, d := range []string{"default-src 'none'", "script-src 'self'", "img-src 'self' data:", "form-action 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, d) {
				t.Fatalf("%s: CSP %q lacks %q", path, csp, d)
			}
		}
		if w.Header().Get("Cache-Control") != "no-store" {
			t.Fatalf("%s: Cache-Control %q", path, w.Header().Get("Cache-Control"))
		}
		assertNoExternalURLs(t, path, w.Body.String())
		mustNotContain(t, path, w.Body.String(), "<script>", " onclick=")
	}
}

// A browser omits the Referer and sends "Origin: null" on a same-origin form POST
// when the page policy is no-referrer; the panel must send same-origin and still
// refuse a literal null origin.
func TestPanel_ReferrerPolicySameOriginAndNullOriginRefused(t *testing.T) {
	h := newHarness(t, false)
	se := h.as("demo-studio")
	w := h.do(se, http.MethodGet, "/panel/devices", nil, nil)
	if got := w.Header().Get("Referrer-Policy"); got != "same-origin" {
		t.Fatalf("Referrer-Policy = %q, want same-origin", got)
	}
	f := url.Values{"csrf": {se.csrf}, "action": {"newcode"}, "role": {"studio"}, "scopes": {"read"}}
	if w := h.do(se, http.MethodPost, "/panel/devices", f, map[string]string{"Origin": "null"}); w.Code != http.StatusForbidden {
		t.Fatalf("POST with Origin null: %d, want 403", w.Code)
	}
}

func TestBusinessForm_ClientFieldsOutsidePlanAreReadonlyAndSaveKeepsThem(t *testing.T) {
	h := newHarness(t, false)
	body := h.get("demo-client-byok", "/panel/agents/shop").Body.String()
	mustContain(t, "byok client form", body,
		`id="address" name="address" value="Stored St 1" readonly`,
		`<select id="tone" name="tone">`, "does not allow editing")
	if strings.Contains(body, `name="name" value="Acme Shop" readonly`) {
		t.Fatal("an allowed field is readonly")
	}
	hosted := h.get("demo-client-hosted", "/panel/agents/shop").Body.String()
	mustContain(t, "hosted client form", hosted, `<select id="tone" disabled>`, `<input type="hidden" name="tone" value="formal">`)

	w := h.post("demo-client-byok", "/panel/agents/shop/business", url.Values{"name": {"New Name"}, "address": {"Hijacked"}, "tone": {"casual"}})
	if w.Code != http.StatusSeeOther {
		t.Fatalf("save: %d", w.Code)
	}
	put := h.stub.body("PUT /v1/agents/shop/business")
	mustContain(t, "PUT body", put, `"name":"New Name"`, `"address":"Stored St 1"`, `"tone":"casual"`)

	h.post("demo-studio", "/panel/agents/shop/business", url.Values{"name": {"Studio"}, "address": {"Studio St"}})
	mustContain(t, "studio PUT", h.stub.body("PUT /v1/agents/shop/business"), `"address":"Studio St"`)
}

func TestDashboard_ClientNeverSeesSandboxLineAndHostedUsageSitsBesideOverview(t *testing.T) {
	h := newHarness(t, false)
	for _, tok := range []string{"demo-client-hosted", "demo-client-byok"} {
		body := h.get(tok, "/panel").Body.String()
		if strings.Contains(body, "Sandbox") || strings.Contains(body, "Brain:") {
			t.Fatalf("%s sees operator information", tok)
		}
	}
	mustContain(t, "studio", h.get("demo-studio", "/panel").Body.String(), "Sandbox: OK")
	hosted := h.get("demo-client-hosted", "/panel").Body.String()
	if i, j := strings.Index(hosted, `aria-label="Requests today"`), strings.Index(hosted, `aria-label="Key metrics"`); i < 0 || i > j {
		t.Fatalf("hosted usage is not beside the overview (%d, %d)", i, j)
	}
}

func TestAgentScreens_NoDuplicateOverviewButton(t *testing.T) {
	h := newHarness(t, false)
	for _, p := range []string{"/panel/agents/shop/policy", "/panel/agents/shop/approvals", "/panel/agents/shop/whatsapp", "/panel/agents/shop/contacts"} {
		body := h.get("demo-studio", p).Body.String()
		if strings.Contains(body, `class="btn secondary" href="/panel/agents/shop">Overview`) {
			t.Fatalf("%s repeats the Overview button", p)
		}
	}
}
