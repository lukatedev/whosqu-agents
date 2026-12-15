package engine

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestRetention_RemovesOldOrderPDFsButKeepsQueuedOnes(t *testing.T) {
	dir := t.TempDir()
	db, err := store.Open(t.Context(), filepath.Join(dir, "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	now := time.Now()
	old := now.AddDate(0, 0, -40)
	orders := filepath.Join(dir, "files", "orders")
	if err := os.MkdirAll(orders, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, at := range map[string]time.Time{
		"ord_sent-00112233aabbccdd.pdf":   old,
		"ord_queued-00112233aabbccdd.pdf": old,
		"ord_fresh-00112233aabbccdd.pdf":  now,
	} {
		p := filepath.Join(orders, name)
		if err := os.WriteFile(p, []byte("%PDF-1.4"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(p, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO outbox (idempotency_key, channel, account, chat_id, payload_json, state, created_at)
		VALUES ('k1', 'fake', 'a', 'c', ?, 'pending', ?)`, `{"Attachments":[{"Path":"files/orders/ord_queued-00112233aabbccdd.pdf"}]}`, old.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := Retain(t.Context(), db, dir, now.AddDate(0, 0, -30)); err != nil {
		t.Fatal(err)
	}
	for name, keep := range map[string]bool{
		"ord_sent-00112233aabbccdd.pdf":   false,
		"ord_queued-00112233aabbccdd.pdf": true,
		"ord_fresh-00112233aabbccdd.pdf":  true,
	} {
		if _, err := os.Stat(filepath.Join(orders, name)); (err == nil) != keep {
			t.Errorf("%s: kept=%v want %v", name, err == nil, keep)
		}
	}
}
