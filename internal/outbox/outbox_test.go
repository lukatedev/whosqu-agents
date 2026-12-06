package outbox_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// TestOutboxProgress_ResumesMultiAttachmentWithoutDuplicateText verifies Findings 2.3 & 2.9:
//   - Multi-part send (text + 2 attachments) that fails transiently on attachment 2 records
//     durable per-piece progress in SQLite outbox_progress.
//   - Even after >1000 unrelated dead sends and a full DB reopen (process restart), resuming
//     skips already-delivered text (piece 0) and attachment 1 (piece 1) and sends ONLY attachment 2.
//   - Dead sends clean up their own outbox_progress rows and never wipe other items' progress.
func TestOutboxProgress_ResumesMultiAttachmentWithoutDuplicateText(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "agent.db")
	db, err := store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}

	tenant := core.TenantID("shop-alpha")
	q, err := outbox.New(db, tenant)
	if err != nil {
		t.Fatalf("outbox.New: %v", err)
	}

	msg := core.OutboundMessage{
		IdempotencyKey: "turn-1:reply",
		TenantID:       tenant,
		Channel:        "cloudapi",
		Account:        "acct-1",
		ChatID:         "573001112233",
		Text:           "Here are your two invoices",
		Attachments: []core.Attachment{
			{Name: "inv1.pdf", MIME: "application/pdf", Path: "/tmp/inv1.pdf"},
			{Name: "inv2.pdf", MIME: "application/pdf", Path: "/tmp/inv2.pdf"},
		},
	}
	if err := q.Enqueue(ctx, msg); err != nil {
		t.Fatalf("Enqueue: %v", err)
	}

	items, err := q.Claim(ctx, 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("Claim: (%d, %v)", len(items), err)
	}
	item := items[0]

	// Pieces: 0 = text, 1 = attachment[0], 2 = attachment[1].
	// First attempt: pieces 0 and 1 succeed; piece 2 fails transiently.
	var delivered []int
	transientErr := errors.New("503 upstream temporary failure")
	_, err = outbox.ResumeSend(ctx, q, tenant, item.ID, 3, func(_ context.Context, piece int) (string, error) {
		if piece == 2 {
			return "", transientErr
		}
		delivered = append(delivered, piece)
		return fmt.Sprintf("wamid.%d", piece), nil
	})
	if !errors.Is(err, transientErr) {
		t.Fatalf("first ResumeSend err = %v, want %v", err, transientErr)
	}
	if len(delivered) != 2 || delivered[0] != 0 || delivered[1] != 1 {
		t.Fatalf("first attempt delivered = %v, want [0 1]", delivered)
	}

	// Schedule retry for our multi-attachment message (preserves outbox_progress).
	if err := q.Fail(ctx, item.ID, "transient", time.Now().Add(-time.Second)); err != nil {
		t.Fatalf("Fail retry: %v", err)
	}

	// Simulate finding 2.9: >1000 unrelated dead sends MUST NOT wipe our active message's progress
	// and MUST NOT leave dead progress entries behind.
	for i := 0; i < 1005; i++ {
		deadKey := fmt.Sprintf("dead-%d", i)
		if err := q.Enqueue(ctx, core.OutboundMessage{
			IdempotencyKey: deadKey,
			TenantID:       tenant,
			Channel:        "cloudapi",
			Account:        "acct-1",
			ChatID:         "573009998877",
			Text:           "will fail",
		}); err != nil {
			t.Fatalf("enqueue dead %d: %v", i, err)
		}
	}
	// Claim and mark all 1005 dead (with a progress mark on a few to verify cleanup on dead Fail).
	deadItems, err := q.Claim(ctx, 2000, time.Minute)
	if err != nil {
		t.Fatalf("claim dead batch: %v", err)
	}
	for _, it := range deadItems {
		if it.ID == item.ID {
			// Put our active item back to pending for retry.
			if err := q.Fail(ctx, it.ID, "transient", time.Now().Add(-time.Second)); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if it.ID%100 == 0 {
			_ = q.Mark(ctx, tenant, it.ID, 0, "partial-dead")
		}
		if err := q.Fail(ctx, it.ID, "permanent", time.Time{}); err != nil {
			t.Fatalf("fail dead %d: %v", it.ID, err)
		}
	}

	// Verify dead items cleaned up their outbox_progress rows (only our item's 2 rows remain).
	var progressRows int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox_progress").Scan(&progressRows); err != nil {
		t.Fatal(err)
	}
	if progressRows != 2 {
		t.Fatalf("outbox_progress row count = %d, want 2 (dead items must clean up)", progressRows)
	}

	// Reopen DB to simulate a full process restart.
	_ = db.Close()
	db2, err := store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatalf("reopen db: %v", err)
	}
	t.Cleanup(func() { _ = db2.Close() })
	q2, err := outbox.New(db2, tenant)
	if err != nil {
		t.Fatalf("outbox.New after reopen: %v", err)
	}

	// Foreign tenant cannot read or write progress.
	if _, _, err := q2.Done(ctx, "other-tenant", item.ID, 0); !errors.Is(err, outbox.ErrTenantMismatch) {
		t.Fatalf("Done foreign tenant err = %v, want ErrTenantMismatch", err)
	}
	if err := q2.Mark(ctx, "other-tenant", item.ID, 2, "x"); !errors.Is(err, outbox.ErrTenantMismatch) {
		t.Fatalf("Mark foreign tenant err = %v, want ErrTenantMismatch", err)
	}

	// Resume after restart: ONLY piece 2 must be sent (zero duplicate text or attachment 1).
	retryItems, err := q2.Claim(ctx, 10, time.Minute)
	if err != nil || len(retryItems) != 1 || retryItems[0].ID != item.ID {
		t.Fatalf("retry Claim = (%+v, %v), want item %d", retryItems, err, item.ID)
	}
	var resent []int
	lastID, err := outbox.ResumeSend(ctx, q2, tenant, item.ID, 3, func(_ context.Context, piece int) (string, error) {
		resent = append(resent, piece)
		return fmt.Sprintf("wamid.%d", piece), nil
	})
	if err != nil {
		t.Fatalf("second ResumeSend: %v", err)
	}
	if len(resent) != 1 || resent[0] != 2 {
		t.Fatalf("second attempt sent pieces %v, want ONLY [2] (no duplicate text/att1)", resent)
	}
	if lastID != "wamid.2" {
		t.Fatalf("lastID = %q, want wamid.2", lastID)
	}

	// Mark Sent and verify outbox_progress is cleaned up.
	if err := q2.Sent(ctx, item.ID, lastID); err != nil {
		t.Fatalf("Sent: %v", err)
	}
	if err := db2.QueryRowContext(ctx, "SELECT COUNT(*) FROM outbox_progress WHERE outbox_id = ?", item.ID).Scan(&progressRows); err != nil {
		t.Fatal(err)
	}
	if progressRows != 0 {
		t.Fatalf("outbox_progress rows after Sent = %d, want 0", progressRows)
	}
}

func TestOutbox_EnforcesTenantIDCheck(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	q, err := outbox.New(db, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}

	// Empty TenantID rejected.
	err = q.Enqueue(ctx, core.OutboundMessage{
		IdempotencyKey: "k1", Channel: "fake", Account: "a", ChatID: "c", Text: "hi",
	})
	if !errors.Is(err, outbox.ErrTenantMismatch) {
		t.Fatalf("empty tenant err = %v, want ErrTenantMismatch", err)
	}

	// Foreign TenantID rejected.
	err = q.Enqueue(ctx, core.OutboundMessage{
		IdempotencyKey: "k2", TenantID: "tenant-b", Channel: "fake", Account: "a", ChatID: "c", Text: "hi",
	})
	if !errors.Is(err, outbox.ErrTenantMismatch) {
		t.Fatalf("foreign tenant err = %v, want ErrTenantMismatch", err)
	}
}

func TestOutbox_AlertsEscapeGLOBMetacharacters(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("tenant-a")
	q, err := outbox.New(db, tenant)
	if err != nil {
		t.Fatal(err)
	}

	// Enqueue normal alert key "owner-alert:budget:100".
	if err := q.Enqueue(ctx, core.OutboundMessage{
		IdempotencyKey: outbox.AlertPrefix + "budget:100",
		TenantID:       tenant,
		Channel:        "fake",
		Account:        "acct",
		ChatID:         "owner",
		Text:           "alert",
	}); err != nil {
		t.Fatal(err)
	}

	// Prefixes with GLOB metacharacters MUST NOT match "owner-alert:budget:100".
	for _, wildPrefix := range []string{
		outbox.AlertPrefix + "*",
		outbox.AlertPrefix + "budget:???",
		outbox.AlertPrefix + "budget:[0-9]",
	} {
		has, err := q.HasAlert(ctx, wildPrefix, time.Now().Add(-time.Hour))
		if err != nil {
			t.Fatalf("HasAlert(%q): %v", wildPrefix, err)
		}
		if has {
			t.Fatalf("HasAlert(%q) matched via unescaped GLOB wildcard", wildPrefix)
		}
		if err := q.CancelPendingAlerts(ctx, wildPrefix); err != nil {
			t.Fatalf("CancelPendingAlerts(%q): %v", wildPrefix, err)
		}
	}

	// Literal prefix must still match and confirm the alert wasn't cancelled by wildcards.
	has, err := q.HasAlert(ctx, outbox.AlertPrefix+"budget:", time.Now().Add(-time.Hour))
	if err != nil || !has {
		t.Fatalf("HasAlert literal prefix = (%v, %v), want (true, nil)", has, err)
	}

	// A key actually containing literal '*', '?', '[' must match its own escaped literal prefix.
	literalKey := outbox.AlertPrefix + "weird*?[1]:ep1"
	if err := q.Enqueue(ctx, core.OutboundMessage{
		IdempotencyKey: literalKey,
		TenantID:       tenant,
		Channel:        "fake",
		Account:        "acct",
		ChatID:         "owner",
		Text:           "literal meta",
	}); err != nil {
		t.Fatal(err)
	}
	has, err = q.HasAlert(ctx, outbox.AlertPrefix+"weird*?[1]:", time.Now().Add(-time.Hour))
	if err != nil || !has {
		t.Fatalf("HasAlert literal metachar prefix = (%v, %v), want (true, nil)", has, err)
	}
	if err := q.CancelPendingAlerts(ctx, outbox.AlertPrefix+"weird*?[1]:"); err != nil {
		t.Fatal(err)
	}
	// Budget alert must STILL be active (not cancelled).
	has, err = q.HasAlert(ctx, outbox.AlertPrefix+"budget:", time.Now().Add(-time.Hour))
	if err != nil || !has {
		t.Fatalf("budget alert should still exist, got (%v, %v)", has, err)
	}
}
