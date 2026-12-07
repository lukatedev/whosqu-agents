package panel

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type customRichBrand struct{}

func (customRichBrand) BrandName() string           { return "acme-edition" }
func (customRichBrand) DefaultNotice(string) string { return "notice" }
func (customRichBrand) PanelTheme() ext.Theme       { return ext.Theme{AccentColor: "#0f766e"} }
func (customRichBrand) RichPanelTheme() ext.RichTheme {
	return ext.RichTheme{
		AccentColor:          "#0f766e",
		SecondaryAccentColor: "#f59e0b",
		LogoSVG:              `<svg viewBox="0 0 10 10" data-custom-logo="yes"><rect width="10" height="10"/></svg>`,
	}
}

func assertNoExternalURLs(t *testing.T, label, body string) {
	t.Helper()
	// Allow only the standard W3C SVG XML namespace.
	cleaned := strings.ReplaceAll(body, `http://www.w3.org/2000/svg`, "")
	for _, pat := range []string{"http://", "https://"} {
		if strings.Contains(cleaned, pat) {
			t.Fatalf("%s contains unexpected external URL (%s)", label, pat)
		}
	}
}

func TestPanel_CSPAssetsAndNoExternalURLs(t *testing.T) {
	p, err := New(Options{AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/status" {
			_, _ = w.Write([]byte(`{"ok":true,"role":"studio","scope":"unscoped","sandbox_ok":true,"tenants":{}}`))
			return
		}
		http.NotFound(w, r)
	})})
	if err != nil {
		t.Fatal(err)
	}
	se, err := p.createSession("tok", "studio", "unscoped")
	if err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		path, wantCT, wantBody string
		authed                 bool
	}{
		{"/panel/login", "text/html", "Sign in", false},
		{"/panel", "text/html", "No agents configured.", true},
		{"/panel/agents", "text/html", "Add new agent", true},
		{"/panel/styles.css", "text/css", "--surface-contrast", false},
		{"/panel/app.js", "application/javascript", "whosqu_theme", false},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://localhost"+tc.path, nil)
		if tc.authed {
			req.AddCookie(&http.Cookie{Name: sessionCookieName, Value: se.id})
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", tc.path, w.Code)
		}
		csp := w.Header().Get("Content-Security-Policy")
		for _, directive := range []string{"default-src 'none'", "script-src 'self'", "form-action 'self'", "frame-ancestors 'none'", "base-uri 'none'"} {
			if !strings.Contains(csp, directive) {
				t.Fatalf("GET %s: CSP %q missing %q", tc.path, csp, directive)
			}
		}
		if ct := w.Header().Get("Content-Type"); !strings.Contains(ct, tc.wantCT) {
			t.Fatalf("GET %s: Content-Type %q missing %q", tc.path, ct, tc.wantCT)
		}
		body := w.Body.String()
		if !strings.Contains(body, tc.wantBody) {
			t.Fatalf("GET %s: body missing %q", tc.path, tc.wantBody)
		}
		assertNoExternalURLs(t, tc.path, body)
	}
}

func TestPanel_DashboardMetricsAndAgentsList(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	today := fixedNow.Format(time.DateOnly)
	yesterday := fixedNow.AddDate(0, 0, -1).Format(time.DateOnly)

	p, err := New(Options{
		Now: func() time.Time { return fixedNow },
		AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/v1/status":
				_, _ = w.Write([]byte(`{
					"ok":true,"role":"studio","scope":"unscoped","sandbox_ok":true,"brain_state":"running",
					"tenants":{
						"shop":{"name":"Acme Shop","plan":"pro","paused":{},"channels":{"whatsapp:main":"ready"}},
						"clinic":{"name":"City Clinic","plan":"starter","paused":{"studio":true}}
					}
				}`))
			case "/v1/agents/shop/usage":
				_, _ = w.Write([]byte(`{"usage":[
					{"day":"` + today + `","requests":14,"cost_micro_usd":2500000},
					{"day":"` + yesterday + `","requests":9,"cost_micro_usd":1500000}
				]}`))
			case "/v1/agents/shop/budget":
				_, _ = w.Write([]byte(`{"daily_usd":10.0}`))
			case "/v1/agents/shop/approvals":
				_, _ = w.Write([]byte(`{"approvals":[{"ID":"app_1","Request":{"Call":{"Name":"send_invoice"}},"ArgsSummaryRedacted":"to=client","ExpiresAt":"2026-12-07T12:00:00Z"}]}`))
			case "/v1/agents/shop/logs":
				_, _ = w.Write([]byte(`{"logs":[{"at":1796558400000,"stage":"policy","decision":"deny","reason":"blocked"}]}`))
			case "/v1/agents/shop/conversations":
				_, _ = w.Write([]byte(`{"conversations":[{"id":"c1","channel":"whatsapp","chat_id":"chat_synth_101","profile_id":"sales","last_activity_at":1796558400000}]}`))
			case "/v1/agents/shop/business", "/v1/agents/clinic/business":
				_, _ = w.Write([]byte(`{"name":"Acme Shop","tone":"formal"}`))
			default:
				http.NotFound(w, r)
			}
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	se, err := p.createSession("tok", "studio", "unscoped")
	if err != nil {
		t.Fatal(err)
	}

	req := func(path string) string {
		t.Helper()
		r := httptest.NewRequest(http.MethodGet, "http://localhost"+path, nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieName, Value: se.id})
		w := httptest.NewRecorder()
		p.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("GET %s: got %d, want 200", path, w.Code)
		}
		assertNoExternalURLs(t, path, w.Body.String())
		return w.Body.String()
	}

	dash := req("/panel")
	for _, want := range []string{
		"Hi, studio",
		"System overview",
		"overview-status",
		"Sandbox: OK",
		"Brain: running",
		"Role: studio",
		"Acme Shop",
		"$2.50",
		"of $10.00 daily budget",
		"send_invoice",
		"chat_synth_101",
		"Usage area chart 1W",
	} {
		if !strings.Contains(dash, want) {
			t.Fatalf("dashboard missing %q", want)
		}
	}

	agents := req("/panel/agents")
	for _, want := range []string{"Acme Shop", "City Clinic", "All plans", "All statuses", "Add new agent"} {
		if !strings.Contains(agents, want) {
			t.Fatalf("agents list missing %q", want)
		}
	}

	agent := req("/panel/agents/shop")
	for _, want := range []string{
		"Agent: shop",
		"Business profile",
		"Agent summary",
		"1 configured",
		"14 msg · $2.50",
		"of $10.00 daily budget",
		"Overview",
		"Contacts",
		"Provider keys",
		"Approvals",
		"Logs",
		"Client tokens",
		"/panel/agents/shop/pause",
	} {
		if !strings.Contains(agent, want) {
			t.Fatalf("agent view missing %q", want)
		}
	}
	for _, unwanted := range []string{"Selected agent", ">Settings<", ">Onboarding<"} {
		if strings.Contains(agent, unwanted) {
			t.Fatalf("agent view should not contain %q", unwanted)
		}
	}
	if strings.Contains(agent, "/panel/agents/shop/resume") {
		t.Fatal("running agent view should not render Resume action")
	}

	pausedAgent := req("/panel/agents/clinic")
	if !strings.Contains(pausedAgent, "/panel/agents/clinic/resume") {
		t.Fatal("paused agent view missing Resume action")
	}
	if strings.Contains(pausedAgent, "/panel/agents/clinic/pause") {
		t.Fatal("paused agent view should not render Pause action")
	}

	if strings.Contains(dash, "brand-dot") {
		t.Fatal("sidebar should not contain stray brand-dot")
	}
	if got := strings.Count(dash, "data-theme-toggle"); got != 2 {
		t.Fatalf("dashboard data-theme-toggle count = %d, want 2 (sidebar + mobilebar only)", got)
	}
}

func TestPanel_CustomRichBranding(t *testing.T) {
	p, err := New(Options{
		Branding: customRichBrand{},
		AdminHandler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.NotFound(w, r)
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "http://localhost/panel/login", nil)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("got %d, want 200", w.Code)
	}
	body := w.Body.String()
	for _, want := range []string{"acme-edition", "--accent:#0f766e", "--accent-secondary:#f59e0b", `data-custom-logo="yes"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("login body missing %q", want)
		}
	}
}
