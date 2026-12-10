package bus

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func dedupInbox(t *testing.T) (*DB, *time.Time) {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	q := New(db)
	clock := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	q.now = func() time.Time { return clock }
	return q, &clock
}

func mustPut(t *testing.T, q *DB, m core.InboundMessage, wantDup bool) {
	t.Helper()
	dup, err := q.Put(context.Background(), m)
	if err != nil || dup != wantDup {
		t.Fatalf("Put(%s/%s %q) = (%v, %v), want dup=%v", m.Channel, m.PlatformID, m.Text, dup, err, wantDup)
	}
}

func TestInboxDedup_SameExternalIDAcrossChannels(t *testing.T) {
	q, _ := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "wamid.1", Channel: "cloudapi", Account: "a", ChatID: "+57300:12", Text: "hola"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "wamid.1", Channel: "wa-bridge", Account: "b", ChatID: "57300@s.whatsapp.net", Text: "hola"}, true)
	// A LID chat with a phone alias maps to the same chat.
	mustPut(t, q, core.InboundMessage{PlatformID: "wamid.1", Channel: "wa-bridge", Account: "b", ChatID: "999@lid", SenderAliases: []string{"57300:3@s.whatsapp.net"}}, true)
	if ok, _ := q.Pending(context.Background()); !ok {
		t.Fatal("first message not queued")
	}
	var n int
	if err := q.db.QueryRow("SELECT COUNT(*) FROM inbox").Scan(&n); err != nil || n != 1 {
		t.Fatalf("inbox rows = %d, %v; want 1", n, err)
	}
}

func TestInboxDedup_ContentHashWindow5s(t *testing.T) {
	q, clock := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "id-a", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "Quiero  el plan"}, false)
	*clock = clock.Add(4 * time.Second)
	mustPut(t, q, core.InboundMessage{PlatformID: "id-b", Channel: "wa-bridge", Account: "b", ChatID: "57300@s.whatsapp.net", Text: "quiero el plan"}, true)
	// Empty content never matches by hash.
	mustPut(t, q, core.InboundMessage{PlatformID: "e1", Channel: "cloudapi", Account: "a", ChatID: "57301"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "e2", Channel: "wa-bridge", Account: "b", ChatID: "57301"}, false)
}

func TestInboxDedup_DifferentChatsNotMerged(t *testing.T) {
	q, _ := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "x1", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "hola"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "x2", Channel: "wa-bridge", Account: "b", ChatID: "57311", Text: "hola"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "x1", Channel: "wa-bridge", Account: "b", ChatID: "57322", Text: "otro"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "g1", Channel: "wa-bridge", Account: "b", ChatID: "120@g.us", GroupID: "120@g.us", Text: "hola"}, false)
}

func TestInboxDedup_AfterWindowAccepted(t *testing.T) {
	q, clock := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "w1", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "hola"}, false)
	*clock = clock.Add(ContentDedupWindow + time.Second)
	mustPut(t, q, core.InboundMessage{PlatformID: "w2", Channel: "wa-bridge", Account: "b", ChatID: "57300", Text: "hola"}, false)
	// Old rows are pruned opportunistically.
	*clock = clock.Add(25 * time.Hour)
	mustPut(t, q, core.InboundMessage{PlatformID: "w3", Channel: "wa-bridge", Account: "b", ChatID: "57300", Text: "z"}, false)
	var n int
	if err := q.db.QueryRow("SELECT COUNT(*) FROM inbound_dedup").Scan(&n); err != nil || n != 1 {
		t.Fatalf("inbound_dedup rows = %d, %v; want 1 after prune", n, err)
	}
}

func TestEvents_NewKindsCarryRoutingFields(t *testing.T) {
	var e Events
	var got Event
	e.Subscribe(func(ev Event) { got = ev })
	e.Publish(Event{Kind: ChannelDegraded, Channel: "wa-bridge", Account: "a", Conversation: "c", Reason: "disconnected"})
	if got.Kind != "channel.degraded" || got.Channel != "wa-bridge" || got.Reason != "disconnected" {
		t.Fatalf("got %+v", got)
	}
	for k, v := range map[string]string{HandoffStarted: "handoff.started", HandoffMessage: "handoff.message", HandoffReleased: "handoff.released", MessageEcho: "message.echo"} {
		if k != v {
			t.Fatalf("kind %q != %q", k, v)
		}
	}
}

func TestInboxDedup_EmptyPlatformIDNotSuppressed(t *testing.T) {
	q, _ := dedupInbox(t)
	if _, err := q.Put(context.Background(), core.InboundMessage{Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "x"}); err == nil {
		t.Fatal("a message without platform id was accepted")
	}
	var n int
	if err := q.db.QueryRow("SELECT COUNT(*) FROM inbound_dedup WHERE external_message_id = ''").Scan(&n); err != nil || n != 0 {
		t.Fatalf("empty id rows = %d, %v", n, err)
	}
	mustPut(t, q, core.InboundMessage{PlatformID: "ok1", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "hola"}, false)
}

func TestInboxDedup_NonWhatsAppChannelsNotCrossDeduped(t *testing.T) {
	q, _ := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "m1", Channel: "webrelay", Account: "a", ChatID: "c1", Text: "hola"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "m1", Channel: "fake", Account: "b", ChatID: "c1", Text: "hola"}, false)
	mustPut(t, q, core.InboundMessage{PlatformID: "m1", Channel: "cloudapi", Account: "c", ChatID: "c1", Text: "hola"}, false)
	// The legacy per-channel uniqueness still applies.
	mustPut(t, q, core.InboundMessage{PlatformID: "m1", Channel: "webrelay", Account: "a", ChatID: "c1", Text: "hola"}, true)
}

func TestInboxDedup_RetentionPruneRunsOncePerMinute(t *testing.T) {
	q, clock := dedupInbox(t)
	mustPut(t, q, core.InboundMessage{PlatformID: "p1", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "a"}, false)
	old := clock.Add(-48 * time.Hour).UnixMilli()
	if _, err := q.db.Exec("INSERT INTO inbound_dedup (normalized_chat_id, external_message_id, channel, content_hash, seen_at) VALUES ('x', 'old', 'cloudapi', '', ?)", old); err != nil {
		t.Fatal(err)
	}
	rows := func() int {
		var n int
		if err := q.db.QueryRow("SELECT COUNT(*) FROM inbound_dedup WHERE external_message_id = 'old'").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	mustPut(t, q, core.InboundMessage{PlatformID: "p2", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "b"}, false)
	if rows() != 1 {
		t.Fatal("retention delete ran on every Put")
	}
	*clock = clock.Add(61 * time.Second)
	mustPut(t, q, core.InboundMessage{PlatformID: "p3", Channel: "cloudapi", Account: "a", ChatID: "57300", Text: "c"}, false)
	if rows() != 0 {
		t.Fatal("retention delete never ran")
	}
}
