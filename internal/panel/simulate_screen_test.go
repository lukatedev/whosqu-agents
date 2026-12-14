package panel

import (
	"net/http"
	"net/url"
	"strings"
	"testing"
)

func TestSimulatorPanel_CSRFRequiredAndNoAdminCallWithoutIt(t *testing.T) {
	h := newHarness(t, false)
	se := h.as("demo-client-hosted")
	form := url.Values{"profile": {"sales"}, "messages": {"hola"}}
	if w := h.do(se, http.MethodPost, "/panel/agents/shop/simulate", form, nil); w.Code != http.StatusForbidden {
		t.Fatalf("no csrf: %d, want 403", w.Code)
	}
	if h.stub.called("POST /v1/agents/shop/simulate") {
		t.Fatal("a POST without csrf reached the Admin API")
	}
}

func TestSimulatorPanel_ClientNeverSendsRealModelAndPageIsSpanish(t *testing.T) {
	h := newHarness(t, false)
	page := h.get("demo-client-hosted", "/panel/agents/shop/simulate")
	if page.Code != http.StatusOK {
		t.Fatalf("page: %d", page.Code)
	}
	body := page.Body.String()
	mustContain(t, "client page", body, "Prueba tu agente", "Probar", "/panel/agents/shop/simulate", "csrf")
	mustNotContain(t, "client page", strings.ToLower(body), "usted", "modelo real")
	w := h.post("demo-client-hosted", "/panel/agents/shop/simulate", url.Values{"profile": {"sales"}, "messages": {"hola\n\n¿tienen envíos?"}, "model": {"real"}})
	if w.Code != http.StatusOK {
		t.Fatalf("post: %d %s", w.Code, w.Body.String())
	}
	sent := h.stub.body("POST /v1/agents/shop/simulate")
	mustContain(t, "request", sent, `"model":"fake"`, `"text":"hola"`, `"text":"¿tienen envíos?"`)
	mustNotContain(t, "request", sent, `"model":"real"`)
	mustContain(t, "result", w.Body.String(), "[Modelo de prueba]", "memory_propose", "Simulada: no se ejecutó")
	mustNotContain(t, "result", strings.ToLower(w.Body.String()), "usted")

	studio := h.get("demo-studio", "/panel/agents/shop/simulate").Body.String()
	mustContain(t, "studio page", studio, "Modelo real")
	h.post("demo-studio", "/panel/agents/shop/simulate", url.Values{"profile": {"sales"}, "messages": {"hola"}, "model": {"real"}})
	mustContain(t, "studio request", h.stub.body("POST /v1/agents/shop/simulate"), `"model":"real"`)
}

func TestSimulatorPanel_HostileReplyIsEscapedAndInputIsBounded(t *testing.T) {
	h := newHarness(t, true)
	w := h.post("demo-studio", "/panel/agents/shop/simulate", url.Values{"profile": {"sales"}, "messages": {"hola"}})
	mustNotContain(t, "hostile reply", w.Body.String(), "<img src=x")
	mustContain(t, "hostile reply", w.Body.String(), "&lt;img")

	h = newHarness(t, false)
	for name, msgs := range map[string]string{
		"empty":    "  \n ",
		"eleven":   strings.Repeat("hola\n", 11),
		"too long": strings.Repeat("a", simMaxChars+1),
	} {
		w := h.post("demo-client-hosted", "/panel/agents/shop/simulate", url.Values{"profile": {"sales"}, "messages": {msgs}})
		if w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if h.stub.called("POST /v1/agents/shop/simulate") {
		t.Fatal("an invalid form reached the Admin API")
	}
}
