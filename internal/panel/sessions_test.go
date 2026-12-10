package panel

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

type sessEnv struct {
	db    *sql.DB
	adm   *admin.Server
	tok   string
	tokID string
	now   time.Time
}

func newSessEnv(t *testing.T) *sessEnv {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	adm, err := admin.New(admin.Options{Home: config.Home(t.TempDir()), EngineDB: db})
	if err != nil {
		t.Fatal(err)
	}
	rec, tok, err := admin.CreateToken(t.Context(), db, "studio", admin.RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	return &sessEnv{db: db, adm: adm, tok: tok, tokID: rec.ID, now: time.Now()}
}

func (e *sessEnv) panel(t *testing.T) *Server {
	t.Helper()
	p, err := New(Options{AdminHandler: e.adm, DB: e.db, Now: func() time.Time { return e.now }})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func (e *sessEnv) login(t *testing.T, p *Server) *http.Cookie {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "http://localhost/panel/login",
		strings.NewReader(url.Values{"token": {e.tok}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	cs := w.Result().Cookies()
	if w.Code != http.StatusSeeOther || len(cs) != 1 {
		t.Fatalf("login: code %d cookies %d", w.Code, len(cs))
	}
	return cs[0]
}

func (e *sessEnv) get(p *Server, c *http.Cookie) int {
	req := httptest.NewRequest(http.MethodGet, "http://localhost/panel", nil)
	req.AddCookie(c)
	w := httptest.NewRecorder()
	p.ServeHTTP(w, req)
	return w.Code
}

func TestPanelSessions_SurvivePanelRestart(t *testing.T) {
	e := newSessEnv(t)
	c := e.login(t, e.panel(t))
	p2 := e.panel(t) // new Panel on the same DB
	if code := e.get(p2, c); code != http.StatusOK {
		t.Fatalf("session after restart: got %d, want 200", code)
	}
	if p2.SessionCount() != 1 {
		t.Fatalf("SessionCount = %d", p2.SessionCount())
	}
}

func TestPanelSessions_ExpiredSessionRejectedAndPurged(t *testing.T) {
	e := newSessEnv(t)
	p := e.panel(t)
	c := e.login(t, p)
	e.now = e.now.Add(idleTTL + time.Minute)
	if code := e.get(p, c); code != http.StatusSeeOther {
		t.Fatalf("idle-expired session: got %d, want 303", code)
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM panel_sessions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired row not purged: n=%d err=%v", n, err)
	}
	// Absolute expiry: keep touching the session, it still dies at maxSessionTTL.
	c = e.login(t, p)
	for i := 0; i < int(maxSessionTTL/(20*time.Minute))+1; i++ {
		e.now = e.now.Add(20 * time.Minute)
		_ = e.get(p, c)
	}
	if code := e.get(p, c); code != http.StatusSeeOther {
		t.Fatalf("absolute-expired session: got %d, want 303", code)
	}
}

func TestPanelSessions_RevokedTokenKillsSession(t *testing.T) {
	e := newSessEnv(t)
	p := e.panel(t)
	c := e.login(t, p)
	if code := e.get(p, c); code != http.StatusOK {
		t.Fatalf("before revoke: %d", code)
	}
	if err := admin.RevokeToken(t.Context(), e.db, e.tokID); err != nil {
		t.Fatal(err)
	}
	if code := e.get(e.panel(t), c); code != http.StatusSeeOther {
		t.Fatalf("revoked token session: got %d, want 303", code)
	}
	var n int
	if err := e.db.QueryRow(`SELECT count(*) FROM panel_sessions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("dead session row kept: n=%d err=%v", n, err)
	}
}

func TestPanelSessions_DBRowsHoldNoRawTokenOrSessionID(t *testing.T) {
	e := newSessEnv(t)
	c := e.login(t, e.panel(t))
	rows, err := e.db.Query(`SELECT * FROM panel_sessions`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	seen := 0
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			t.Fatal(err)
		}
		seen++
		for i, v := range vals {
			dump := fmt.Sprintf("%v%s", v, v)
			for _, secret := range []string{e.tok, c.Value, csrfFor(c.Value)} {
				if strings.Contains(dump, secret) {
					t.Fatalf("column %s holds a raw secret", cols[i])
				}
			}
		}
	}
	if seen != 1 {
		t.Fatalf("rows = %d", seen)
	}
}

func TestPanelSessions_HTTPRequestCannotForgeInProcessPrincipal(t *testing.T) {
	e := newSessEnv(t)
	for _, h := range []string{"X-Whosqu-Session-Token", "X-Token-ID", "X-Admin-Token-Id", "X-Whosqu-Principal"} {
		req := httptest.NewRequest(http.MethodGet, "http://localhost/v1/status", nil)
		req.Header.Set(h, e.tokID)
		w := httptest.NewRecorder()
		e.adm.ServeHTTP(w, req)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("forged header %s: got %d, want 401", h, w.Code)
		}
	}
	// The legitimate in-process request is accepted, and a revoked ID is not.
	req := admin.InProcessSessionRequest(httptest.NewRequest(http.MethodGet, "http://localhost/v1/status", nil), e.tokID)
	w := httptest.NewRecorder()
	e.adm.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("in-process principal: got %d", w.Code)
	}
	if err := admin.RevokeToken(t.Context(), e.db, e.tokID); err != nil {
		t.Fatal(err)
	}
	w = httptest.NewRecorder()
	e.adm.ServeHTTP(w, admin.InProcessSessionRequest(httptest.NewRequest(http.MethodGet, "http://localhost/v1/status", nil), e.tokID))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked in-process principal: got %d, want 401", w.Code)
	}
}
