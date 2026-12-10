package budget

import (
	"github.com/lukatedev/whosqu-agents/pkg/core"

	"errors"
	"testing"
	"time"
)

func coreTenant() core.Tenant { return core.Tenant{ID: "tenant-a", Timezone: "UTC"} }

func TestBudgetWarning_NotifiesAtWarnPercentAndOnExhaustion(t *testing.T) {
	_, s, id := setupLedger(t)
	l, err := New(s, coreTenant(), Config{Daily: Amount{MicroUSD: 1000}})
	if err != nil {
		t.Fatal(err)
	}
	l.SetWarnPercent(60)
	type hit struct {
		day string
		pct int
	}
	var hits []hit
	l.SetNotifier(func(day string, pct int) { hits = append(hits, hit{day, pct}) })
	reserve := func(micro int64) error {
		_, err := l.Reserve(t.Context(), id, "m", "chat", "2026-01-01", Amount{MicroUSD: micro}, time.Minute)
		return err
	}
	if err := reserve(500); err != nil || len(hits) != 0 {
		t.Fatalf("below threshold: err=%v hits=%v", err, hits)
	}
	if err := reserve(200); err != nil || len(hits) != 1 || hits[0].pct != 60 || hits[0].day == "" {
		t.Fatalf("at 70%%: err=%v hits=%v", err, hits)
	}
	// A customer profile may use 75%% of the day (the rest is reserved for the owner).
	if err := reserve(100); !errors.Is(err, ErrLimit) || len(hits) != 2 || hits[1].pct != 100 {
		t.Fatalf("exhausted: err=%v hits=%v", err, hits)
	}
}

func TestBudgetWarning_NoNotifierOrNoLimitIsSilent(t *testing.T) {
	l, _, id := setupLedger(t) // unlimited ceilings
	called := false
	l.SetNotifier(func(string, int) { called = true })
	if _, err := l.Reserve(t.Context(), id, "m", "chat", "2026-01-01", Amount{MicroUSD: 5}, time.Minute); err != nil || called {
		t.Fatalf("err=%v called=%v", err, called)
	}
	l.SetNotifier(nil)
	if _, err := l.Reserve(t.Context(), id, "m", "chat", "2026-01-01", Amount{MicroUSD: 5}, time.Minute); err != nil {
		t.Fatal(err)
	}
}
