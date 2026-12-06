package bus_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestInbox_RedactScrubsSenderNameTextAndAttachments(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	q := bus.New(db)
	dup, err := q.Put(ctx, core.InboundMessage{
		PlatformID: "plat-1",
		Channel:    "whatsmeow",
		Account:    "acct-1",
		ChatID:     "chat-1",
		SenderID:   "sender-1",
		SenderName: "Synthetic Secret Person Name",
		Text:       "Confidential message body",
		Attachments: []core.Attachment{
			{Ref: "ref-1", Name: "secret.pdf", MIME: "application/pdf"},
		},
	})
	if err != nil || dup {
		t.Fatalf("Put = (%v, %v), want (false, nil)", dup, err)
	}

	items, err := q.Claim(ctx, 10, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("Claim = (%d, %v), want 1", len(items), err)
	}
	id := items[0].ID

	if err := q.Redact(ctx, id); err != nil {
		t.Fatalf("Redact: %v", err)
	}

	got, err := q.Get(ctx, id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.Message.SenderName != "" {
		t.Fatalf("Redact did not scrub SenderName: got %q", got.Message.SenderName)
	}
	if got.Message.Text != "" {
		t.Fatalf("Redact did not scrub Text: got %q", got.Message.Text)
	}
	if len(got.Message.Attachments) != 0 {
		t.Fatalf("Redact did not scrub Attachments: got %+v", got.Message.Attachments)
	}
	// Routing/dedup fields must remain intact.
	if got.Message.PlatformID != "plat-1" || got.Message.ChatID != "chat-1" || got.Message.SenderID != "sender-1" {
		t.Fatalf("Redact lost routing identifiers: %+v", got.Message)
	}

	// Verify raw JSON column does not contain the redacted PII strings.
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT payload_json FROM inbox WHERE id = ?", id).Scan(&raw); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(raw, "Synthetic Secret Person Name") || strings.Contains(raw, "Confidential message body") || strings.Contains(raw, "secret.pdf") {
		t.Fatalf("raw payload_json still contains PII after Redact: %s", raw)
	}
}

func TestInbox_DedupAndEarlierRetryBlocksLaterMessage(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	q := bus.New(db)
	m1 := core.InboundMessage{PlatformID: "p1", Channel: "fake", Account: "a1", ChatID: "c1", SenderID: "s1", Text: "first"}
	m2 := core.InboundMessage{PlatformID: "p2", Channel: "fake", Account: "a1", ChatID: "c1", SenderID: "s1", Text: "second"}

	dup, err := q.Put(ctx, m1)
	if err != nil || dup {
		t.Fatalf("Put m1: (%v, %v)", dup, err)
	}
	dup, err = q.Put(ctx, m1)
	if err != nil || !dup {
		t.Fatalf("Put duplicate m1: (%v, %v), want dup=true", dup, err)
	}
	if _, err := q.Put(ctx, m2); err != nil {
		t.Fatal(err)
	}

	claimed, err := q.Claim(ctx, 1, time.Minute)
	if err != nil || len(claimed) != 1 || claimed[0].Message.PlatformID != "p1" {
		t.Fatalf("Claim 1 = %+v, %v", claimed, err)
	}
	// Fail m1 with a future retry time -> m2 of same chat must be blocked from overtaking it.
	if err := q.Fail(ctx, claimed[0].ID, "transient", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	claimed2, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if len(claimed2) != 0 {
		t.Fatalf("m2 overtook earlier retrying m1: %+v", claimed2)
	}
}

func TestEvents_PublishRecoversPanic(t *testing.T) {
	var ev bus.Events
	called := false
	ev.Subscribe(func(bus.Event) { panic("boom") })
	ev.Subscribe(func(bus.Event) { called = true })
	ev.Publish(bus.Event{Kind: bus.TurnDone})
	if !called {
		t.Fatal("second subscriber not invoked after first panicked")
	}
}
