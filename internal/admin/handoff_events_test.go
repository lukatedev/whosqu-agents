package admin

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/bus"
)

func TestHandoff_EventsPublished(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t)
	_, tok, err := CreateToken(t.Context(), eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	db, rel, err := eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	if _, err := db.ExecContext(t.Context(), `INSERT INTO conversations
		(id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conv-1', 'fake', 'main', 'chat-1', '', 'customer', '', 1, 1)`); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var events []bus.Event
	eng.Events().Subscribe(func(ev bus.Event) {
		mu.Lock()
		events = append(events, ev)
		mu.Unlock()
	})
	do := func(method, path, body string, want int) {
		t.Helper()
		r := httptest.NewRequest(method, "http://localhost"+path, strings.NewReader(body))
		r.Header.Set("Authorization", "Bearer "+tok)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, r)
		if w.Code != want {
			t.Fatalf("%s %s: %d %s", method, path, w.Code, w.Body.String())
		}
	}
	base := "/v1/agents/tenant-a/handoffs/conv-1"
	do(http.MethodPost, base, "", http.StatusOK)
	do(http.MethodPost, base, "", http.StatusOK) // already active: no second event
	do(http.MethodPost, base+"/messages", `{"text":"hola","key":"k1"}`, http.StatusOK)
	do(http.MethodDelete, base, "", http.StatusOK)

	mu.Lock()
	defer mu.Unlock()
	var kinds []string
	for _, ev := range events {
		kinds = append(kinds, ev.Kind)
		if ev.Identity.Tenant != "tenant-a" || ev.Conversation != "conv-1" {
			t.Fatalf("event routing: %+v", ev)
		}
	}
	want := []string{bus.HandoffStarted, bus.HandoffMessage, bus.HandoffReleased}
	if !slices.Equal(kinds, want) {
		t.Fatalf("events=%v want %v", kinds, want)
	}
}
