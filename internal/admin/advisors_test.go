package admin

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/bus"
)

func TestAdvisors_AssignRouteStaffOnlyAndStudioOnly(t *testing.T) {
	e := setupPayments(t)
	db, rel, err := e.eng.Store().Tenant(t.Context(), "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	for _, q := range []string{
		"INSERT INTO contacts (id, trust, created_at) VALUES ('ana', 'staff', 1), ('jefe', 'owner', 1)",
		"INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c1', 'request', 1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	path := "/v1/agents/tenant-a/handoffs/c1/assign"
	assigned := func() string {
		var p string
		if err := db.QueryRow("SELECT assigned_to FROM handoffs WHERE conversation_id = 'c1'").Scan(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}
	// Clients do not manage handoffs; other tenants see the 404 of a missing agent.
	if w := e.do(e.clientA, http.MethodPut, path, `{"principal":"ana"}`); w.Code != http.StatusForbidden {
		t.Fatalf("client: %d, want 403", w.Code)
	}
	missing := e.do(e.studio, http.MethodPut, "/v1/agents/missing/handoffs/c1/assign", `{"principal":"ana"}`)
	if w := e.do(e.scopedB, http.MethodPut, path, `{"principal":"ana"}`); w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
		t.Fatalf("studio of b: %d %q", w.Code, w.Body.String())
	}
	for _, body := range []string{`{}`, `{"principal":"jefe"}`, `{"principal":"alice"}`, `{"principal":"nadie"}`, `{"principal":"ana","x":1}`} {
		if w := e.do(e.studio, http.MethodPut, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("body %s: %d, want 400", body, w.Code)
		}
	}
	if assigned() != "" {
		t.Fatal("a refused assignment changed the handoff")
	}
	if w := e.do(e.studio, http.MethodPut, "/v1/agents/tenant-a/handoffs/zz/assign", `{"principal":"ana"}`); w.Code != http.StatusNotFound {
		t.Fatalf("unknown conversation: %d", w.Code)
	}
	w := e.do(e.scopedA, http.MethodPut, path, `{"principal":"ana"}`)
	if w.Code != http.StatusOK || assigned() != "ana" {
		t.Fatalf("assign: %d %s", w.Code, w.Body.String())
	}
	if w := e.do(e.studio, http.MethodGet, "/v1/agents/tenant-a/handoffs", ""); !strings.Contains(w.Body.String(), `"assigned_to":"ana"`) {
		t.Fatalf("list lacks assigned_to: %s", w.Body.String())
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var got []bus.Event
	for _, ev := range e.events {
		if ev.Kind == bus.HandoffAssigned {
			got = append(got, ev)
		}
	}
	if len(got) != 1 || got[0].Ref != "ana" || got[0].Reason != "manual" || got[0].Conversation != "c1" {
		t.Fatalf("handoff.assigned = %+v", got)
	}
}
