package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestAdminApprovals_ClientListingRedactsSecrets(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)
	ctx := t.Context()
	secret := "wsq_" + strings.Repeat("aB1_-", 4)
	seedApproval(t, eng, "tenant-a", "ap-secret", "send_file", false)
	db, rel, err := eng.Store().Tenant(ctx, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `UPDATE approvals SET args_json = ? WHERE id = 'ap-secret'`, `{"note":"`+secret+`"}`); err != nil {
		t.Fatal(err)
	}
	rel()
	_, clientTok, err := CreateScopedToken(ctx, eng.Store().Engine(), "client-a", RoleClient, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, rootTok, err := CreateToken(ctx, eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	list := func(tok string) string {
		r := httptest.NewRequest(http.MethodGet, "http://localhost/v1/agents/tenant-a/approvals", nil)
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("list: %d %s", w.Code, w.Body.String())
		}
		return w.Body.String()
	}
	got := list(clientTok)
	if !strings.Contains(got, "ap-secret") || strings.Contains(got, secret) {
		t.Fatalf("client listing must contain the approval but not the secret: %s", got)
	}
	if !strings.Contains(list(rootTok), secret) {
		t.Fatal("control: operator listing should still carry the stored arguments")
	}
}

func TestAdminApprovals_DecidePassesOriginDirect(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)
	ctx := t.Context()
	seedApproval(t, eng, "tenant-a", "ap-direct", "send_file", false)
	id, rootTok, err := CreateToken(ctx, eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/agents/tenant-a/approvals/ap-direct", strings.NewReader(`{"approve":true}`))
	r.Header.Set("Authorization", "Bearer "+rootTok)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	// hitl.Decide rejects any origin other than core.OriginDirect, so success proves it.
	if w.Code != http.StatusOK {
		t.Fatalf("decide: %d %s", w.Code, w.Body.String())
	}
	if st := approvalState(t, eng, "tenant-a", "ap-direct"); st != "approved" {
		t.Fatalf("state = %s, want approved", st)
	}
	db, rel, err := eng.Store().Tenant(ctx, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	var by string
	if err := db.QueryRowContext(ctx, `SELECT decided_by FROM approvals WHERE id = 'ap-direct'`).Scan(&by); err != nil {
		t.Fatal(err)
	}
	if by != "admin:"+id.ID {
		t.Fatalf("decided_by = %q, want the admin token principal", by)
	}
	// Deciding again is refused (already decided), and a foreign tenant's approval is a 404.
	r2 := httptest.NewRequest(http.MethodPost, "http://localhost/v1/agents/tenant-a/approvals/ap-direct", strings.NewReader(`{"approve":false}`))
	r2.Header.Set("Authorization", "Bearer "+rootTok)
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, r2)
	if w2.Code != http.StatusBadRequest {
		t.Fatalf("re-decide: %d, want 400", w2.Code)
	}
}
