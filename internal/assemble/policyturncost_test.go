package assemble

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestQuota_CostPerTurnUsesSettledSpend(t *testing.T) {
	r := newQuotaRig(t, quotaDB(t, filepath.Join(t.TempDir(), "c.db")), "version: 2\ntools:\n  web_fetch:\n    quotas: {max_cost_micro_usd_per_turn: 1000}\n")
	spend := budget.NewTurnSpend()
	r.h.TurnCost = func(_ context.Context, turn core.TurnID) (int64, bool) { return spend.Get(quotaTenant, turn) }

	if v := r.call(t, "turn-x", "c1"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaCost {
		t.Fatalf("unknown turn must fail closed: %+v", v)
	}
	spend.Add(quotaTenant, "turn-x", 400)
	if v := r.call(t, "turn-x", "c2"); v.Decision != core.Allow {
		t.Fatalf("under limit: %+v", v)
	}
	spend.Add(quotaTenant, "turn-x", 600)
	if v := r.call(t, "turn-x", "c3"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaCost {
		t.Fatalf("at limit: %+v", v)
	}
	if v := r.call(t, "turn-y", "c4"); v.Decision != core.Deny {
		t.Fatalf("another turn is unknown: %+v", v)
	}
	spend.Forget(quotaTenant, "turn-x")
	if v := r.call(t, "turn-x", "c5"); v.Decision != core.Deny {
		t.Fatalf("forgotten turn is unknown: %+v", v)
	}
}

func TestQuota_CostPerTurnRace(t *testing.T) {
	r := newQuotaRig(t, quotaDB(t, filepath.Join(t.TempDir(), "r.db")), "version: 2\ntools:\n  web_fetch:\n    quotas: {max_cost_micro_usd_per_turn: 1000000}\n")
	spend := budget.NewTurnSpend()
	r.h.TurnCost = func(_ context.Context, turn core.TurnID) (int64, bool) { return spend.Get(quotaTenant, turn) }
	spend.Add(quotaTenant, "t", 0)
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); spend.Add(quotaTenant, "t", 1) }()
		go func() { defer wg.Done(); _ = r.call(t, "t", "c"+string(rune('a'+i))) }()
	}
	wg.Wait()
	if got, ok := spend.Get(quotaTenant, "t"); !ok || got != 16 {
		t.Fatalf("spend=%d ok=%v, want 16", got, ok)
	}
}
