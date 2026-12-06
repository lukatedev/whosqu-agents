package bus_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestInbox_PoisonRowIsDeadLetteredAndQueueContinues(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := bus.New(db)
	for _, p := range []string{"bad", "good"} {
		if _, err := q.Put(ctx, core.InboundMessage{PlatformID: p, Channel: "c", Account: "a", ChatID: "chat-" + p}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, `UPDATE inbox SET payload_json = '{"Text": 5}' WHERE platform_id = 'bad'`); err != nil {
		t.Fatal(err)
	}
	items, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("Claim stalled on poison row: %v", err)
	}
	if len(items) != 1 || items[0].Message.PlatformID != "good" {
		t.Fatalf("claimed = %+v, want only the good item", items)
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM inbox WHERE platform_id = 'bad'").Scan(&state); err != nil || state != "dead" {
		t.Fatalf("poison state = %q, %v; want dead", state, err)
	}
}

func TestInbox_UnknownIDsAreErrorsNotSilentSuccess(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := bus.New(db)
	if err := q.Redact(ctx, "nope"); !errors.Is(err, bus.ErrNotFound) {
		t.Fatalf("Redact unknown err = %v, want ErrNotFound", err)
	}
	if err := q.Done(ctx, "nope"); !errors.Is(err, bus.ErrNotClaimed) {
		t.Fatalf("Done unknown err = %v, want ErrNotClaimed", err)
	}
	if err := q.Fail(ctx, "nope", "x", time.Time{}); !errors.Is(err, bus.ErrNotClaimed) {
		t.Fatalf("Fail unknown err = %v, want ErrNotClaimed", err)
	}
	// A done item cannot be moved back to pending by a late Fail.
	if _, err := q.Put(ctx, core.InboundMessage{PlatformID: "p", Channel: "c", Account: "a", ChatID: "x"}); err != nil {
		t.Fatal(err)
	}
	items, _ := q.Claim(ctx, 1, time.Minute)
	if err := q.Done(ctx, items[0].ID); err != nil {
		t.Fatal(err)
	}
	if err := q.Fail(ctx, items[0].ID, "late", time.Now().Add(time.Hour)); !errors.Is(err, bus.ErrNotClaimed) {
		t.Fatalf("Fail on done item err = %v, want ErrNotClaimed", err)
	}
}

func TestInbox_ClaimAndRecoverDeadLetterAfterMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := bus.New(db)
	for _, p := range []string{"crashy", "ok"} {
		if _, err := q.Put(ctx, core.InboundMessage{PlatformID: p, Channel: "c", Account: "a", ChatID: "chat-" + p}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(ctx, "UPDATE inbox SET state = 'claimed', attempts = ? WHERE platform_id = 'crashy'", bus.MaxClaimAttempts); err != nil {
		t.Fatal(err)
	}
	if err := q.Recover(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM inbox WHERE platform_id = 'crashy'").Scan(&state); err != nil || state != "dead" {
		t.Fatalf("crashy state after Recover = %q, %v; want dead", state, err)
	}
}

func TestEvents_PanickingSubscriberDoesNotAffectOthers(t *testing.T) {
	var e bus.Events
	got := 0
	e.Subscribe(func(bus.Event) { panic("boom") })
	e.Subscribe(func(bus.Event) { got++ })
	e.Publish(bus.Event{Kind: bus.TurnDone})
	if got != 1 {
		t.Fatalf("second subscriber ran %d times, want 1", got)
	}
}
