package plan

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestUsedAIRequests_ReadsTodayInTenantTimezone(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	bogota := time.FixedZone("UTC-5", -5*3600)
	// 02:00 UTC on the 11th is still the 10th in UTC-5.
	now := time.Date(2026, 12, 11, 2, 0, 0, 0, time.UTC)
	if got := DayKey(bogota, now); got != "2026-12-10" {
		t.Fatalf("DayKey = %q, want 2026-12-10", got)
	}
	if n, err := UsedAIRequests(t.Context(), db, bogota, now); err != nil || n != 0 {
		t.Fatalf("no row: %d, %v", n, err)
	}
	for _, r := range []struct {
		day, kind string
		n         int
	}{{"2026-12-10", "ai_requests", 7}, {"2026-12-11", "ai_requests", 99}, {"2026-12-10", "tool_calls", 55}} {
		if _, err := db.Exec(`INSERT INTO plan_counters(day, kind, count) VALUES (?, ?, ?)`, r.day, r.kind, r.n); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := UsedAIRequests(t.Context(), db, bogota, now); err != nil || n != 7 {
		t.Fatalf("tenant-tz day: %d, %v, want 7", n, err)
	}
	if n, err := UsedAIRequests(t.Context(), db, time.UTC, now); err != nil || n != 99 {
		t.Fatalf("utc day: %d, %v, want 99", n, err)
	}
}
