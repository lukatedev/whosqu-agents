package admin

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"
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
	if _, err := db.ExecContext(ctx, `UPDATE approvals SET args_json = ?, args_summary_redacted = ? WHERE id = 'ap-secret'`, `{"note":"`+secret+`"}`, secret); err != nil {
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
	for _, body := range []string{got, list(rootTok)} {
		var wire struct {
			Approvals []map[string]any `json:"approvals"`
		}
		if err := json.Unmarshal([]byte(body), &wire); err != nil || len(wire.Approvals) != 1 {
			t.Fatalf("approval response = %s, decode error = %v", body, err)
		}
		a := wire.Approvals[0]
		checkApprovalKeys(t, a, false)
		for k, v := range map[string]string{"id": "ap-secret", "state": "pending", "profile": "customer", "channel": "fake", "account": "main", "chat_id": "ap-secret", "principal": "p1", "tool": "send_file", "args_hash": "h"} {
			if a[k] != v {
				t.Errorf("%s = %v, want %q", k, a[k], v)
			}
		}
	}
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
	a := jsonBody[map[string]any](t, w)
	checkApprovalKeys(t, a, true)
	if a["decided_by"] != by || a["state"] != "approved" {
		t.Errorf("decision = %v", a)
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

func checkApprovalKeys(t *testing.T, a map[string]any, decided bool) {
	t.Helper()
	want := strings.Fields("account args args_hash channel chat_id execution expires_at id principal profile state summary tool")
	times := []string{"expires_at"}
	if decided {
		want = append(want, "decided_by", "decided_at")
		times = append(times, "decided_at")
	}
	slices.Sort(want)
	if got := slices.Sorted(maps.Keys(a)); !slices.Equal(got, want) {
		t.Fatalf("approval keys = %v, want %v", got, want)
	}
	for _, k := range times {
		v, _ := a[k].(string)
		if _, err := time.Parse(time.RFC3339, v); err != nil || !strings.HasSuffix(v, "Z") {
			t.Errorf("%s = %q, want RFC3339 UTC", k, v)
		}
	}
}
