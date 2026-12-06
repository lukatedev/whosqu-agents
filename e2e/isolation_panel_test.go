//go:build e2e

package e2e

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestIsolationPanel_ScopedSessionCannotReadAnotherTenant(t *testing.T) {
	home := newHome(t)
	tenant(t, home, "tenant-a", publicAgent, "")
	tenant(t, home, "tenant-b", strings.Replace(publicAgent, "Synthetic shop", "Other tenant marker", 1), "")
	instance := build(t, home, extfake.NewGateway())
	_, token, err := admin.CreateScopedToken(t.Context(), instance.Store().Engine(), "fixture", admin.RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	login := httptest.NewRequest(http.MethodPost, "http://localhost/panel/login",
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	login.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	instance.Panel().ServeHTTP(w, login)
	if w.Code != http.StatusSeeOther || len(w.Result().Cookies()) != 1 {
		t.Fatalf("panel login returned HTTP %d", w.Code)
	}
	session := w.Result().Cookies()[0]
	for _, tc := range []struct {
		path string
		code int
	}{
		{"/panel", http.StatusOK},
		{"/panel/agents/tenant-a", http.StatusOK},
		{"/panel/agents/tenant-b", http.StatusNotFound},
	} {
		req := httptest.NewRequest(http.MethodGet, "http://localhost"+tc.path, nil)
		req.AddCookie(session)
		w := httptest.NewRecorder()
		instance.Panel().ServeHTTP(w, req)
		if w.Code != tc.code || strings.Contains(w.Body.String(), "Other tenant marker") {
			t.Errorf("%s: HTTP %d, want %d and only scoped data", tc.path, w.Code, tc.code)
		}
	}
}
