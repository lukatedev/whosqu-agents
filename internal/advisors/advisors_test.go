package advisors_test

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/advisors"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func open(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func contact(t *testing.T, db *sql.DB, id, trust string) {
	t.Helper()
	exec(t, db, "INSERT INTO contacts (id, trust, created_at) VALUES (?, ?, 1)", id, trust)
}

// handoff seeds a customer conversation held by a person.
func handoff(t *testing.T, db *sql.DB, conv, priority string) core.ConversationID {
	t.Helper()
	contact(t, db, "cust-"+conv, "customer")
	exec(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'fake', 'a', ?, 'public', ?, 1, 1)`, conv, "chat-"+conv, "cust-"+conv)
	exec(t, db, "INSERT INTO handoffs (conversation_id, cause, started_at, priority) VALUES (?, 'request', 1, ?)", conv, priority)
	return core.ConversationID(conv)
}

func assignedTo(t *testing.T, db *sql.DB, conv core.ConversationID) string {
	t.Helper()
	var p string
	if err := db.QueryRow("SELECT assigned_to FROM handoffs WHERE conversation_id = ?", string(conv)).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

func newRouter(t *testing.T, db *sql.DB, s advisors.Strategy, list ...advisors.Advisor) *advisors.Router {
	t.Helper()
	r, err := advisors.New(db, s, list)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func assign(t *testing.T, r *advisors.Router, conv core.ConversationID) string {
	t.Helper()
	a, ok, err := r.Assign(t.Context(), conv, advisors.Request{})
	if err != nil {
		t.Fatal(err)
	}
	if !ok {
		return ""
	}
	return string(a.Principal)
}

func TestAdvisors_RoundRobinRotatesInConfigOrder(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	contact(t, db, "beto", "staff")
	contact(t, db, "carla", "staff")
	r := newRouter(t, db, advisors.RoundRobin, advisors.Advisor{Principal: "ana"}, advisors.Advisor{Principal: "beto"}, advisors.Advisor{Principal: "carla"})
	var got []string
	for _, c := range []string{"c1", "c2", "c3", "c4"} {
		got = append(got, assign(t, r, handoff(t, db, c, "normal")))
	}
	want := []string{"ana", "beto", "carla", "ana"}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("round robin = %v, want %v", got, want)
		}
	}
}

func TestAdvisors_LeastOpenPicksFewestAndReleaseFreesCapacity(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	contact(t, db, "beto", "staff")
	r := newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "ana"}, advisors.Advisor{Principal: "beto"})
	c1, c2, c3 := handoff(t, db, "c1", "normal"), handoff(t, db, "c2", "normal"), handoff(t, db, "c3", "normal")
	if a, b := assign(t, r, c1), assign(t, r, c2); a != "ana" || b != "beto" {
		t.Fatalf("first two = %s, %s", a, b)
	}
	exec(t, db, "DELETE FROM handoffs WHERE conversation_id = 'c1'") // ana returns her conversation to the bot
	if got := assign(t, r, c3); got != "ana" {
		t.Fatalf("after release = %q, want ana", got)
	}
}

func TestAdvisors_ByTagMatchesContactTagThenFallsBack(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	contact(t, db, "beto", "staff")
	r := newRouter(t, db, advisors.ByTag,
		advisors.Advisor{Principal: "ana", Tags: []string{"ventas"}},
		advisors.Advisor{Principal: "beto", Tags: []string{"Soporte"}})
	c1 := handoff(t, db, "c1", "normal")
	exec(t, db, "INSERT INTO contact_tags (contact_id, tag) VALUES ('cust-c1', 'soporte')")
	if got := assign(t, r, c1); got != "beto" {
		t.Fatalf("tagged contact = %q, want beto", got)
	}
	c2 := handoff(t, db, "c2", "normal") // no tag: least_open fallback
	if got := assign(t, r, c2); got != "ana" {
		t.Fatalf("untagged contact = %q, want ana (fewest open)", got)
	}
	c3 := handoff(t, db, "c3", "normal")
	a, ok, err := r.Assign(t.Context(), c3, advisors.Request{Tags: []string{"ventas"}})
	if err != nil || !ok || a.Principal != "ana" {
		t.Fatalf("request tag = %+v %v %v", a, ok, err)
	}
}

func TestAdvisors_HighPriorityPrefersVIPTaggedAdvisor(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	contact(t, db, "beto", "staff")
	r := newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "ana"}, advisors.Advisor{Principal: "beto", Tags: []string{"vip"}})
	if got := assign(t, r, handoff(t, db, "c1", "high")); got != "beto" {
		t.Fatalf("high priority = %q, want the vip advisor", got)
	}
	if got := assign(t, r, handoff(t, db, "c2", "normal")); got != "ana" {
		t.Fatalf("normal priority = %q, want least open", got)
	}
	// With the vip advisor full, a high handoff goes to the others instead of waiting.
	r2 := newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "ana"}, advisors.Advisor{Principal: "beto", Tags: []string{"vip"}, MaxOpen: 1})
	if got := assign(t, r2, handoff(t, db, "c3", "high")); got != "ana" {
		t.Fatalf("vip full = %q, want ana", got)
	}
}

func TestAdvisors_MaxOpenIsRespected(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	r := newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "ana", MaxOpen: 2})
	for _, c := range []string{"c1", "c2"} {
		if got := assign(t, r, handoff(t, db, c, "normal")); got != "ana" {
			t.Fatalf("%s = %q", c, got)
		}
	}
	c3 := handoff(t, db, "c3", "normal")
	if got := assign(t, r, c3); got != "" {
		t.Fatalf("third = %q, want unassigned (max_open 2)", got)
	}
	if assignedTo(t, db, c3) != "" {
		t.Fatal("full advisor was still assigned")
	}
}

func TestAdvisors_OnlyStaffContactsAreAssigned(t *testing.T) {
	db := open(t)
	contact(t, db, "cliente", "customer")
	contact(t, db, "jefe", "owner")
	// "fantasma" is not a contact at all.
	r := newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "cliente"}, advisors.Advisor{Principal: "jefe"}, advisors.Advisor{Principal: "fantasma"})
	c1 := handoff(t, db, "c1", "normal")
	if got := assign(t, r, c1); got != "" || assignedTo(t, db, c1) != "" {
		t.Fatalf("non-staff advisor assigned: %q", got)
	}
	contact(t, db, "ana", "staff")
	r = newRouter(t, db, advisors.LeastOpen, advisors.Advisor{Principal: "cliente"}, advisors.Advisor{Principal: "ana"})
	if got := assign(t, r, c1); got != "ana" {
		t.Fatalf("with a staff advisor = %q", got)
	}
}

func TestAdvisors_TenantIsolation(t *testing.T) {
	a, b := open(t), open(t)
	contact(t, a, "ana", "staff") // staff only in tenant A's database
	contact(t, b, "ana", "customer")
	ra := newRouter(t, a, advisors.LeastOpen, advisors.Advisor{Principal: "ana"})
	rb := newRouter(t, b, advisors.LeastOpen, advisors.Advisor{Principal: "ana"})
	hb := handoff(t, b, "c1", "normal")
	if got := assign(t, rb, hb); got != "" {
		t.Fatalf("a customer of tenant B was assigned as advisor: %q", got)
	}
	if _, _, err := ra.Assign(t.Context(), hb, advisors.Request{}); err != advisors.ErrNoHandoff {
		t.Fatalf("tenant A router saw tenant B handoff: %v", err)
	}
	// Open counts of one tenant never fill the other's advisor.
	ha := handoff(t, a, "c1", "normal")
	rl := newRouter(t, a, advisors.LeastOpen, advisors.Advisor{Principal: "ana", MaxOpen: 1})
	exec(t, b, "UPDATE contacts SET trust = 'staff' WHERE id = 'ana'")
	exec(t, b, "UPDATE handoffs SET assigned_to = 'ana'")
	if got := assign(t, rl, ha); got != "ana" {
		t.Fatalf("tenant B load blocked tenant A: %q", got)
	}
}

func TestAdvisors_NoAdvisorsOrAlreadyAssignedChangesNothing(t *testing.T) {
	db := open(t)
	contact(t, db, "ana", "staff")
	contact(t, db, "beto", "staff")
	c1 := handoff(t, db, "c1", "normal")
	if got := assign(t, newRouter(t, db, advisors.LeastOpen), c1); got != "" {
		t.Fatalf("no advisors configured assigned %q", got)
	}
	r := newRouter(t, db, advisors.RoundRobin, advisors.Advisor{Principal: "ana"}, advisors.Advisor{Principal: "beto"})
	assign(t, r, c1)
	if _, ok, err := r.Assign(t.Context(), c1, advisors.Request{}); err != nil || ok {
		t.Fatalf("reassign = %v %v", ok, err)
	}
	if assignedTo(t, db, c1) != "ana" {
		t.Fatal("assignment changed")
	}
}

func TestAdvisors_NewRejectsBadConfig(t *testing.T) {
	db := open(t)
	for name, tc := range map[string]struct {
		s advisors.Strategy
		l []advisors.Advisor
	}{
		"strategy":  {"random", nil},
		"empty":     {advisors.LeastOpen, []advisors.Advisor{{}}},
		"duplicate": {advisors.LeastOpen, []advisors.Advisor{{Principal: "a"}, {Principal: "a"}}},
		"max_open":  {advisors.LeastOpen, []advisors.Advisor{{Principal: "a", MaxOpen: -1}}},
	} {
		if _, err := advisors.New(db, tc.s, tc.l); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}
