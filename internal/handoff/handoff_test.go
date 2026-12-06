package handoff_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestHandoff_GroupOptOutBlocksReplyEvenForEarlierParticipant(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("shop-handoff")
	aud, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	// Mandatory audit logger check.
	if _, err := handoff.New(db, tenant, nil); !errors.Is(err, audit.ErrNoRedactor) {
		t.Fatalf("handoff.New(nil logger) err = %v, want audit.ErrNoRedactor", err)
	}
	h, err := handoff.New(db, tenant, aud)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	// Insert two contacts: alice (opted out) and bob (NOT opted out).
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, opt_out_at, created_at) VALUES ('alice', 'Alice', 'customer', ?, ?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('bob', 'Bob', 'customer', ?)`, now); err != nil {
		t.Fatal(err)
	}

	sess := session.NewStore(db)
	groupConv, err := sess.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow",
		Account: "acct-1",
		ChatID:  "1203630001@g.us",
		GroupID: "1203630001@g.us",
	}, "public", "")
	if err != nil {
		t.Fatal(err)
	}

	// Alice writes FIRST, then Bob writes SECOND (so Bob is the latest user message author).
	if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES ('m1', ?, 'alice', 'user', '[{"text":"stop"}]', ?)`, string(groupConv), now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES ('m2', ?, 'bob', 'user', '[{"text":"hello"}]', ?)`, string(groupConv), now+1000); err != nil {
		t.Fatal(err)
	}

	opID := core.Identity{Tenant: tenant, Profile: "public", ProfileKind: core.ProfilePublic, Principal: "operator-1", Trust: core.TrustCustomer, Origin: core.OriginAdmin}
	started, err := h.Start(ctx, opID, groupConv, handoff.Operator, "tok-1")
	if err != nil || !started {
		t.Fatalf("Start = (%v, %v), want (true, nil)", started, err)
	}

	// Even though Bob wrote the latest message, Alice (an earlier participant in the group)
	// opted out, so Reply MUST return ErrOptedOut and queue nothing in outbox.
	err = h.Reply(ctx, opID, groupConv, "Hi group!", "key-1", "tok-1")
	if !errors.Is(err, handoff.ErrOptedOut) {
		t.Fatalf("group Reply with opted-out earlier participant err = %v, want ErrOptedOut", err)
	}

	ob, err := outbox.New(db, tenant)
	if err != nil {
		t.Fatal(err)
	}
	pending, err := ob.Pending(ctx)
	if err != nil || pending {
		t.Fatalf("outbox.Pending = (%v, %v), want (false, nil)", pending, err)
	}
}

func TestHandoff_DirectStartReplyReleaseFlow(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("shop-handoff-2")
	aud, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	h, err := handoff.New(db, tenant, aud)
	if err != nil {
		t.Fatal(err)
	}

	now := time.Now().UnixMilli()
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('cust-1', 'Customer One', 'customer', ?)`, now); err != nil {
		t.Fatal(err)
	}
	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow", Account: "acct-1", ChatID: "chat-1",
	}, "public", "cust-1")
	if err != nil {
		t.Fatal(err)
	}

	opID := core.Identity{Tenant: tenant, Profile: "public", ProfileKind: core.ProfilePublic, Principal: "operator-1", Trust: core.TrustCustomer, Origin: core.OriginAdmin}
	if _, err := h.Start(ctx, opID, conv, handoff.Escalation, ""); err != nil {
		t.Fatal(err)
	}
	if active, err := h.Active(ctx, conv); err != nil || !active {
		t.Fatalf("Active = (%v, %v), want (true, nil)", active, err)
	}
	if err := h.Reply(ctx, opID, conv, "We are looking into your order.", "rep-1", ""); err != nil {
		t.Fatalf("Reply: %v", err)
	}
	// Idempotent replay with same key succeeds without duplicating outbox row.
	if err := h.Reply(ctx, opID, conv, "We are looking into your order.", "rep-1", ""); err != nil {
		t.Fatalf("Reply repeat: %v", err)
	}

	ob, err := outbox.New(db, tenant)
	if err != nil {
		t.Fatal(err)
	}
	items, err := ob.Claim(ctx, 10, time.Minute)
	if err != nil || len(items) != 1 || items[0].Message.TenantID != tenant {
		t.Fatalf("outbox Claim = (%+v, %v), want 1 item for tenant %s", items, err, tenant)
	}

	if err := h.Release(ctx, opID, conv, ""); err != nil {
		t.Fatalf("Release: %v", err)
	}
	if active, err := h.Active(ctx, conv); err != nil || active {
		t.Fatalf("Active after Release = (%v, %v), want (false, nil)", active, err)
	}
}
