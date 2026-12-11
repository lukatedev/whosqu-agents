package admin

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/devices"
)

// TestApprovalDecision_PublishesApprovalResolvedOnlyOnARealDecision covers the
// admin decision route's bus event: content-free, once per real transition.
func TestApprovalDecision_PublishesApprovalResolvedOnlyOnARealDecision(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)
	ctx := t.Context()
	_, root, err := CreateToken(ctx, eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []bus.Event
	eng.Events().Subscribe(func(ev bus.Event) {
		if ev.Kind == bus.ApprovalResolved {
			mu.Lock()
			got = append(got, ev)
			mu.Unlock()
		}
	})
	decide := func(tok, tenant, id, body string) int {
		r := httptest.NewRequest(http.MethodPost, "http://localhost/v1/agents/"+tenant+"/approvals/"+id, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		return w.Code
	}
	events := func() []bus.Event {
		mu.Lock()
		defer mu.Unlock()
		return append([]bus.Event(nil), got...)
	}
	seedApproval(t, eng, "tenant-a", "ap-yes", "send_file", false)
	seedApproval(t, eng, "tenant-a", "ap-no", "send_file", false)
	seedApproval(t, eng, "tenant-a", "ap-exec", "send_file", true)

	if c := decide(root, "tenant-a", "ap-yes", `{"approve":true}`); c != http.StatusOK {
		t.Fatalf("approve: %d", c)
	}
	if c := decide(root, "tenant-a", "ap-no", `{"approve":false}`); c != http.StatusOK {
		t.Fatalf("deny: %d", c)
	}
	// Re-decision, an execution approval and an unknown id publish nothing.
	for _, tc := range []struct{ id string }{{"ap-yes"}, {"ap-exec"}, {"ap-missing"}} {
		if c := decide(root, "tenant-a", tc.id, `{"approve":true}`); c == http.StatusOK {
			t.Fatalf("%s decided", tc.id)
		}
	}
	// A scoped studio token and a device without the approvals scope are refused and silent.
	_, scoped, _ := CreateScopedToken(ctx, eng.Store().Engine(), "scoped", RoleStudio, "tenant-a")
	if c := decide(scoped, "tenant-a", "ap-exec", `{"approve":true}`); c != http.StatusForbidden {
		t.Fatalf("scoped studio: %d", c)
	}
	ds, err := devices.New(eng.Store().Engine(), devices.Options{})
	if err != nil {
		t.Fatal(err)
	}
	seedApproval(t, eng, "tenant-a", "ap-dev", "send_file", false)
	if c := decide(devToken(t, ds, "read"), "tenant-a", "ap-dev", `{"approve":true}`); c != http.StatusForbidden {
		t.Fatalf("device without approvals scope: %d", c)
	}
	if st := approvalState(t, eng, "tenant-a", "ap-dev"); st == "approved" {
		t.Fatal("device without scope decided an approval")
	}
	if c := decide(devToken(t, ds, "approvals"), "tenant-a", "ap-dev", `{"approve":true}`); c != http.StatusOK {
		t.Fatalf("unscoped studio device with approvals: %d", c)
	}

	byRef := map[string]bus.Event{}
	for _, ev := range events() {
		byRef[ev.Ref] = ev
	}
	if len(events()) != 3 {
		t.Fatalf("events = %+v, want exactly 3", events())
	}
	for ref, reason := range map[string]string{"ap-yes": "approved", "ap-no": "denied", "ap-dev": "approved"} {
		ev := byRef[ref]
		if ev.Identity.Tenant != "tenant-a" || ev.Reason != reason || ev.Conversation != "" || ev.Channel != "" {
			t.Errorf("%s: %+v, want tenant-a/%s and no content", ref, ev, reason)
		}
	}
}

func devToken(t *testing.T, ds *devices.Store, scopes ...string) string {
	t.Helper()
	code, err := ds.CreateCode(context.Background(), devices.RoleStudio, "", scopes)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	d, err := ds.Pair(context.Background(), code, "d", pub, pairSig(priv, code))
	if err != nil {
		t.Fatal(err)
	}
	nonce, _ := ds.Challenge(d.ID)
	tok, _, err := ds.Token(context.Background(), d.ID, nonce, tokenSig(priv, d.ID, nonce))
	if err != nil {
		t.Fatal(err)
	}
	return tok
}
