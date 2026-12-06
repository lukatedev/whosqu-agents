package handoff_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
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

type flakyAudit struct {
	audit.Logger
	fail atomic.Bool
}

func (f *flakyAudit) Record(ctx context.Context, ev audit.Event) error {
	if f.fail.Load() {
		return errors.New("audit down")
	}
	return f.Logger.Record(ctx, ev)
}

// Regression (sfh review #14): an audit failure after the reply is committed and
// queued must not surface as a failed reply.
func TestReply_AuditFailureAfterCommitIsNotAnError(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tenant := core.TenantID("shop-handoff-fix")
	real, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	aud := &flakyAudit{Logger: real}
	h, err := handoff.New(db, tenant, aud)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('cust-1', 'C', 'customer', ?)`, time.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
	conv, err := session.NewStore(db).Conversation(ctx, core.InboundMessage{Channel: "whatsmeow", Account: "acct-1", ChatID: "chat-1"}, "public", "cust-1")
	if err != nil {
		t.Fatal(err)
	}
	op := core.Identity{Tenant: tenant, Profile: "public", ProfileKind: core.ProfilePublic, Principal: "operator-1", Trust: core.TrustCustomer, Origin: core.OriginAdmin}
	if _, err := h.Start(ctx, op, conv, handoff.Escalation, ""); err != nil {
		t.Fatal(err)
	}
	aud.fail.Store(true)
	if err := h.Reply(ctx, op, conv, "hello", "k1", ""); err != nil {
		t.Fatalf("Reply returned %v although it was committed and queued", err)
	}
	ob, _ := outbox.New(db, tenant)
	if items, err := ob.Claim(ctx, 10, time.Minute); err != nil || len(items) != 1 {
		t.Fatalf("outbox = (%d, %v), want the reply queued", len(items), err)
	}
}
