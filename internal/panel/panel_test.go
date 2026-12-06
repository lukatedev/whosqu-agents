package panel

import (
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

// Security Test #24: Panel rejects dot-dot IDs, query-string tokens/CSRF, and
// enforces a bounded session table capacity. Also verifies trusted-proxy check.
func TestPanel_RejectsDotDotIDsQueryTokensAndUnboundedSessions(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	home := config.Home(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(home), "agents", "shop"), 0o700); err != nil {
		t.Fatal(err)
	}
	_, tok, err := admin.CreateToken(t.Context(), db, "studio", admin.RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	adm, err := admin.New(admin.Options{Home: home, EngineDB: db})
	if err != nil {
		t.Fatal(err)
	}

	const maxSessions = 5
	p, err := New(Options{
		AdminHandler:   adm,
		MaxSessions:    maxSessions,
		TrustedProxies: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")},
	})
	if err != nil {
		t.Fatal(err)
	}

	// 1. ValidID rejects "." and "..".
	for _, bad := range []string{".", "..", "../other", "a/b", "UPPER", ""} {
		if ValidID(bad) {
			t.Errorf("ValidID(%q) = true, want false", bad)
		}
	}
	if !ValidID("shop-1") {
		t.Errorf("ValidID(shop-1) = false, want true")
	}

	// 2. agent=.. rejected with 400.
	rDot := httptest.NewRequest(http.MethodGet, "http://localhost/panel?agent=..", nil)
	wDot := httptest.NewRecorder()
	p.ServeHTTP(wDot, rDot)
	if wDot.Code != http.StatusBadRequest {
		t.Fatalf("GET /panel?agent=..: got %d, want 400", wDot.Code)
	}

	// 3. /panel/login?token=... rejected with 400 (never accept tokens in query string).
	rQTok := httptest.NewRequest(http.MethodPost, "http://localhost/panel/login?token="+url.QueryEscape(tok), nil)
	wQTok := httptest.NewRecorder()
	p.ServeHTTP(wQTok, rQTok)
	if wQTok.Code != http.StatusBadRequest {
		t.Fatalf("POST /panel/login?token=...: got %d, want 400", wQTok.Code)
	}

	// 4. Legitimate POST login succeeds and sets HttpOnly + SameSite=Strict cookie.
	login := func(remoteAddr, fwdProto string) (*http.Cookie, string) {
		form := url.Values{"token": {tok}}.Encode()
		req := httptest.NewRequest(http.MethodPost, "http://localhost/panel/login", strings.NewReader(form))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		req.RemoteAddr = remoteAddr
		if fwdProto != "" {
			req.Header.Set("X-Forwarded-Proto", fwdProto)
		}
		w := httptest.NewRecorder()
		p.ServeHTTP(w, req)
		if w.Code != http.StatusSeeOther {
			t.Fatalf("POST /panel/login: got %d %s, want 303", w.Code, w.Body.String())
		}
		cookies := w.Result().Cookies()
		if len(cookies) != 1 {
			t.Fatalf("expected 1 session cookie, got %d", len(cookies))
		}
		se := p.getSession(&http.Request{Header: http.Header{"Cookie": {cookies[0].String()}}})
		if se == nil {
			t.Fatal("session missing right after login")
		}
		return cookies[0], se.csrf
	}

	// Untrusted proxy must NOT set Secure cookie via X-Forwarded-Proto; trusted proxy MUST.
	untrustedC, _ := login("198.51.100.2:1234", "https")
	if untrustedC.Secure {
		t.Fatal("untrusted X-Forwarded-Proto set Secure cookie")
	}
	trustedC, csrf := login("127.0.0.1:4321", "https")
	if !trustedC.Secure || !trustedC.HttpOnly || trustedC.SameSite != http.SameSiteStrictMode {
		t.Fatalf("trusted cookie flags wrong: secure=%v httponly=%v samesite=%v", trustedC.Secure, trustedC.HttpOnly, trustedC.SameSite)
	}

	// 5. POST with CSRF ONLY in query string must be rejected (400/403).
	rQCSRF := httptest.NewRequest(http.MethodPost, "http://localhost/panel/agents/shop/pause?csrf="+url.QueryEscape(csrf), nil)
	rQCSRF.AddCookie(trustedC)
	wQCSRF := httptest.NewRecorder()
	p.ServeHTTP(wQCSRF, rQCSRF)
	if wQCSRF.Code != http.StatusBadRequest && wQCSRF.Code != http.StatusForbidden {
		t.Fatalf("POST with CSRF in query string: got %d, want 400 or 403", wQCSRF.Code)
	}

	// POST without CSRF in POST body must be rejected with 403.
	rNoCSRF := httptest.NewRequest(http.MethodPost, "http://localhost/panel/agents/shop/pause", strings.NewReader(""))
	rNoCSRF.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rNoCSRF.AddCookie(trustedC)
	wNoCSRF := httptest.NewRecorder()
	p.ServeHTTP(wNoCSRF, rNoCSRF)
	if wNoCSRF.Code != http.StatusForbidden {
		t.Fatalf("POST without CSRF: got %d, want 403", wNoCSRF.Code)
	}

	// 6. Session table enforces maxSessions capacity (no unbounded growth).
	for i := 0; i < maxSessions*3; i++ {
		_, _ = login("127.0.0.1:5000", "")
		if got := p.SessionCount(); got > maxSessions {
			t.Fatalf("session count %d exceeded MaxSessions %d", got, maxSessions)
		}
	}
	if got := p.SessionCount(); got != maxSessions {
		t.Fatalf("session count = %d, want %d", got, maxSessions)
	}
}
