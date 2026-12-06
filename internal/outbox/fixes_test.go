package outbox_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func msgFor(tenant core.TenantID, key, text string) core.OutboundMessage {
	return core.OutboundMessage{IdempotencyKey: key, TenantID: tenant, Channel: "cloudapi", Account: "a", ChatID: "c", Text: text}
}

func TestOutbox_EnqueueConflictOnDifferentPayload(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q, _ := outbox.New(db, "shop-fix")
	if err := q.Enqueue(ctx, msgFor("shop-fix", "k1", "one")); err != nil {
		t.Fatal(err)
	}
	if err := q.Enqueue(ctx, msgFor("shop-fix", "k1", "one")); err != nil {
		t.Fatalf("same payload retry must be a no-op: %v", err)
	}
	if err := q.Enqueue(ctx, msgFor("shop-fix", "k1", "two")); !errors.Is(err, outbox.ErrIdempotencyConflict) {
		t.Fatalf("different payload err = %v, want ErrIdempotencyConflict", err)
	}
}

func TestOutbox_PoisonRowIsDeadLetteredAndQueueContinues(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q, _ := outbox.New(db, "shop-fix")
	for _, k := range []string{"bad", "good"} {
		if err := q.Enqueue(ctx, msgFor("shop-fix", k, k)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE outbox SET payload_json = '{"TenantID": "someone-else"}' WHERE idempotency_key = 'bad'`); err != nil {
		t.Fatal(err)
	}
	items, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("Claim stalled on poison row: %v", err)
	}
	if len(items) != 1 || items[0].Message.IdempotencyKey != "good" {
		t.Fatalf("claimed = %+v, want only the good item", items)
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM outbox WHERE idempotency_key = 'bad'").Scan(&state); err != nil || state != "dead" {
		t.Fatalf("poison state = %q, %v; want dead", state, err)
	}
}

func TestOutbox_SentAndFailRequireClaimedItem(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q, _ := outbox.New(db, "shop-fix")
	if err := q.Sent(ctx, 9999, "p"); !errors.Is(err, outbox.ErrNotClaimed) {
		t.Fatalf("Sent unknown id err = %v, want ErrNotClaimed", err)
	}
	if err := q.Fail(ctx, 9999, "x", time.Time{}); !errors.Is(err, outbox.ErrNotClaimed) {
		t.Fatalf("Fail unknown id err = %v, want ErrNotClaimed", err)
	}
	if err := q.Enqueue(ctx, msgFor("shop-fix", "k", "t")); err != nil {
		t.Fatal(err)
	}
	items, _ := q.Claim(ctx, 1, time.Minute)
	if err := q.Fail(ctx, items[0].ID, "perm", time.Time{}); err != nil {
		t.Fatal(err)
	}
	if err := q.Sent(ctx, items[0].ID, "p"); !errors.Is(err, outbox.ErrNotClaimed) {
		t.Fatalf("Sent on a dead item err = %v, want ErrNotClaimed", err)
	}
}

func TestOutbox_ClaimAndRecoverDeadLetterAfterMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q, _ := outbox.New(db, "shop-fix")
	for _, k := range []string{"crashy", "ok"} {
		if err := q.Enqueue(ctx, msgFor("shop-fix", k, k)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE outbox SET state = 'claimed', attempts = ? WHERE idempotency_key = 'crashy'", outbox.MaxClaimAttempts); err != nil {
		t.Fatal(err)
	}
	if err := q.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM outbox WHERE idempotency_key = 'crashy'").Scan(&state); err != nil || state != "dead" {
		t.Fatalf("crashy state after Recover = %q, %v; want dead", state, err)
	}
	items, err := q.Claim(ctx, 10, time.Minute)
	if err != nil || len(items) != 1 || items[0].Message.IdempotencyKey != "ok" {
		t.Fatalf("Claim = (%+v, %v), want only ok", items, err)
	}
}
