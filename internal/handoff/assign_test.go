package handoff_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestAdvisors_ManualAssignRequiresStaffAndShowsInList(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tenant := core.TenantID("shop-assign")
	aud, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	h, err := handoff.New(db, tenant, aud)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		"INSERT INTO contacts (id, trust, created_at) VALUES ('ana', 'staff', 1), ('cliente', 'customer', 1), ('jefe', 'owner', 1)",
		"INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'a', 'x', 'p', 'cliente', 1, 1), ('c2', 'fake', 'a', 'y', 'p', 'cliente', 1, 1)",
		"INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c1', 'request', 1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	by := core.Identity{Tenant: tenant}
	for _, p := range []core.PrincipalID{"cliente", "jefe", "nadie"} {
		if err := h.Assign(ctx, by, "c1", p); !errors.Is(err, handoff.ErrNotStaff) {
			t.Fatalf("assign %s = %v, want ErrNotStaff", p, err)
		}
	}
	if err := h.Assign(ctx, by, "c2", "ana"); !errors.Is(err, handoff.ErrNotActive) {
		t.Fatalf("assign without handoff = %v", err)
	}
	if err := h.Assign(ctx, by, "zz", "ana"); !errors.Is(err, handoff.ErrUnknownConversation) {
		t.Fatalf("assign unknown conversation = %v", err)
	}
	if err := h.Assign(ctx, core.Identity{Tenant: "other"}, "c1", "ana"); !errors.Is(err, core.ErrInvalidIdentity) {
		t.Fatalf("foreign tenant = %v", err)
	}
	if err := h.Assign(ctx, by, "c1", "ana"); err != nil {
		t.Fatal(err)
	}
	list, err := h.List(ctx)
	if err != nil || len(list) != 1 || list[0].AssignedTo != "ana" {
		t.Fatalf("list = %+v %v", list, err)
	}
}
