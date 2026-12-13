package panel

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

func TestP8OperationsScreensAndCSRF(t *testing.T) {
	paths := map[string]string{
		"/v1/status":                `{"role":"studio","scope":"unscoped"}`,
		"/v1/agents/shop/contacts":  `{"contacts":[{"id":"contact_1","display_name":"<script>input</script>","trust":"customer"}]}`,
		"/v1/agents/shop/keys":      `{"keys":["GEMINI_API_KEY"]}`,
		"/v1/agents/shop/approvals": `{"approvals":[{"id":"approval_1","tool":"send_file","expires_at":"2026-12-07T12:00:00Z"}]}`,
		"/v1/agents/shop/logs":      `{"logs":[{"stage":"inbound","decision":"deny","reason":"synthetic"}]}`,
	}
	var writes []string
	p, err := New(Options{AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			if body := paths[r.URL.Path]; body != "" {
				_, _ = w.Write([]byte(body))
				return
			}
			http.NotFound(w, r)
			return
		}
		writes = append(writes, r.Method+" "+r.URL.Path)
		switch r.URL.Path {
		case "/v1/agents/onboard":
			var body map[string]string
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["id"] != "new-shop" {
				t.Fatalf("onboard payload=%v %v", body, err)
			}
			_, _ = w.Write([]byte(`{"id":"new-shop"}`))
		case "/v1/agents/shop/onboarding/client-token":
			_, _ = w.Write([]byte(`{"token":"synthetic-new-token"}`))
		default:
			_, _ = w.Write([]byte(`{"ok":true}`))
		}
	})})
	if err != nil {
		t.Fatal(err)
	}
	se, err := p.createSession("fake-token", "studio", "unscoped")
	if err != nil {
		t.Fatal(err)
	}
	request := func(method, path string, fields url.Values) *httptest.ResponseRecorder {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(fields.Encode()))
		r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: se.id})
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		return w
	}
	for _, test := range []struct{ path, content string }{
		{"/panel/onboarding", "Create agent"},
		{"/panel/agents/shop/onboarding", "Create client token"},
		{"/panel/agents/shop/contacts", "&lt;script&gt;input&lt;/script&gt;"},
		{"/panel/agents/shop/keys", "GEMINI_API_KEY"},
		{"/panel/agents/shop/approvals", "send_file"},
		{"/panel/agents/shop/logs", "synthetic"},
	} {
		w := request("GET", test.path, nil)
		if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), test.content) || !strings.Contains(w.Body.String(), "width=device-width") {
			t.Fatalf("%s: HTTP %d, missing %q in %s", test.path, w.Code, test.content, w.Body)
		}
	}
	if w := request("POST", "/panel/agents/shop/approvals", url.Values{"action": {"approve"}, "id": {"approval_1"}}); w.Code != http.StatusForbidden || len(writes) != 0 {
		t.Fatalf("approval without CSRF reached admin: %d %v", w.Code, writes)
	}
	for _, test := range []struct {
		path, want string
		fields     url.Values
		status     int
	}{
		{"/panel/onboarding", "POST /v1/agents/onboard", url.Values{"action": {"create"}, "id": {"new-shop"}}, 303},
		{"/panel/agents/shop/onboarding", "POST /v1/agents/shop/onboarding/client-token", url.Values{"action": {"mint"}, "name": {"client"}}, 200},
		{"/panel/agents/shop/contacts", "PATCH /v1/agents/shop/contacts/contact_1", url.Values{"action": {"save"}, "id": {"contact_1"}, "name": {"Updated"}}, 303},
		{"/panel/agents/shop/contacts", "PUT /v1/agents/shop/contacts/contact_1/vip", url.Values{"action": {"vip"}, "id": {"contact_1"}, "vip": {"yes"}}, 303},
		{"/panel/agents/shop/keys", "PUT /v1/agents/shop/keys/gemini", url.Values{"action": {"save"}, "provider": {"gemini"}, "key": {"fake-key"}}, 303},
		{"/panel/agents/shop/approvals", "POST /v1/agents/shop/approvals/approval_1", url.Values{"action": {"deny"}, "id": {"approval_1"}}, 303},
	} {
		test.fields.Set("csrf", se.csrf)
		w := request("POST", test.path, test.fields)
		if w.Code != test.status || len(writes) == 0 || writes[len(writes)-1] != test.want {
			t.Fatalf("%s: status=%d writes=%v body=%s", test.path, w.Code, writes, w.Body)
		}
	}
}
