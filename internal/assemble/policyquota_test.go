package assemble

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const quotaTenant = core.TenantID("shop-q")

func quotaDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), path, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

type quotaRig struct {
	h    *PolicySpecHook
	log  *memAudit
	prof core.Profile
}

func newQuotaRig(t *testing.T, db *sql.DB, y string) *quotaRig {
	t.Helper()
	spec, err := policy.ParseSpec([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	prof := core.Profile{ID: "owner", TenantID: quotaTenant, Kind: core.ProfileOwner, Tools: []string{"web_fetch"}}
	log := &memAudit{}
	return &quotaRig{log: log, prof: prof, h: &PolicySpecHook{
		Tenant: quotaTenant, TenantDir: t.TempDir(), Audit: log,
		Profiles: map[core.ProfileID]ProfileSpec{"owner": {Spec: spec}},
		Quotas:   &QuotaStore{DB: db},
	}}
}

func (r *quotaRig) call(t *testing.T, turn core.TurnID, callID string) ext.Verdict {
	t.Helper()
	id, err := core.NewIdentity(quotaTenant, r.prof, "p-1", core.TrustOwner, core.OriginDirect, "c-1", turn)
	if err != nil {
		t.Fatal(err)
	}
	def := core.ToolDef{Name: "web_fetch", Effect: core.EffectRead}
	v, err := r.h.Check(context.Background(), ext.Event{
		Stage: ext.StagePreTool, Identity: id, Profile: r.prof,
		ToolDef: &def, ToolCall: &core.ToolCall{ID: callID, Name: "web_fetch", Args: []byte("{}")},
	})
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestQuota_MaxCallsPerTurn(t *testing.T) {
	r := newQuotaRig(t, quotaDB(t, filepath.Join(t.TempDir(), "a.db")), "version: 2\ntools:\n  web_fetch:\n    quotas: {max_calls_per_turn: 2}\n")
	for i, want := range []core.Decision{core.Allow, core.Allow, core.Deny} {
		v := r.call(t, "turn-1", fmt.Sprintf("c%d", i))
		if v.Decision != want || (want == core.Deny && v.Reason != policy.ReasonQuotaTurn) {
			t.Fatalf("call %d: %+v", i, v)
		}
	}
	if v := r.call(t, "turn-1", "c0"); v.Decision != core.Allow {
		t.Fatalf("a resumed call must not be counted twice: %+v", v)
	}
	if v := r.call(t, "turn-2", "c0"); v.Decision != core.Allow {
		t.Fatalf("another turn has its own budget: %+v", v)
	}
	if got := r.log.ev[2]; got.Decision != core.Deny || !strings.HasPrefix(got.Reason, policy.ReasonQuotaTurn) {
		t.Fatalf("quota denial not audited: %+v", got)
	}
}

func TestQuota_MaxCallsPerHourPersists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "a.db")
	y := "version: 2\ntools:\n  web_fetch:\n    quotas: {max_calls_per_hour: 2}\n"
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	db := quotaDB(t, path)
	r := newQuotaRig(t, db, y)
	r.h.Quotas.Now = func() time.Time { return now }
	r.call(t, "t-1", "a")
	r.call(t, "t-2", "b")
	if v := r.call(t, "t-3", "c"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaHour {
		t.Fatalf("third call in the hour: %+v", v)
	}
	// Restart: a new store on the reopened database still sees the persisted calls.
	_ = db.Close()
	r2 := newQuotaRig(t, quotaDB(t, path), y)
	r2.h.Quotas.Now = func() time.Time { return now.Add(30 * time.Minute) }
	if v := r2.call(t, "t-4", "d"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaHour {
		t.Fatalf("quota lost on restart: %+v", v)
	}
	// Sliding window: after the first two calls leave the hour the quota frees up.
	r2.h.Quotas.Now = func() time.Time { return now.Add(61 * time.Minute) }
	if v := r2.call(t, "t-5", "e"); v.Decision != core.Allow {
		t.Fatalf("window did not slide: %+v", v)
	}
	r2.h.Quotas.Now = func() time.Time { return now.Add(26 * time.Hour) }
	r2.call(t, "t-6", "f")
	var n int
	if err := r2.h.Quotas.DB.QueryRow("SELECT COUNT(*) FROM policy_tool_calls").Scan(&n); err != nil || n != 1 {
		t.Fatalf("old rows not pruned: %d %v", n, err)
	}
}

func TestQuota_CostPerTurnFailsClosed(t *testing.T) {
	y := "version: 2\ntools:\n  web_fetch:\n    quotas: {max_cost_micro_usd_per_turn: 1000}\n"
	r := newQuotaRig(t, quotaDB(t, filepath.Join(t.TempDir(), "a.db")), y)
	if v := r.call(t, "turn-1", "a"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaCost {
		t.Fatalf("unknown cost must deny: %+v", v)
	}
	spent := int64(999)
	known := true
	r.h.TurnCost = func(context.Context, core.TurnID) (int64, bool) { return spent, known }
	if v := r.call(t, "turn-1", "a"); v.Decision != core.Allow {
		t.Fatalf("under the limit: %+v", v)
	}
	spent = 1000
	if v := r.call(t, "turn-1", "b"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaCost {
		t.Fatalf("at the limit: %+v", v)
	}
	known = false
	if v := r.call(t, "turn-1", "c"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaCost {
		t.Fatalf("cost became unknown: %+v", v)
	}
	// A rule without quotas never consults the cost source.
	r2 := newQuotaRig(t, nil, "version: 2\n")
	if v := r2.call(t, "turn-1", "a"); v.Decision != core.Allow {
		t.Fatalf("no quota rule: %+v", v)
	}
	// A missing quota store with a call quota fails closed.
	r3 := newQuotaRig(t, nil, "version: 2\ntools:\n  web_fetch:\n    quotas: {max_calls_per_turn: 5}\n")
	r3.h.Quotas = nil
	if v := r3.call(t, "turn-1", "a"); v.Decision != core.Deny || v.Reason != policy.ReasonQuotaUnavailable {
		t.Fatalf("no store: %+v", v)
	}
}

func TestQuota_ConcurrentCallsRace(t *testing.T) {
	r := newQuotaRig(t, quotaDB(t, filepath.Join(t.TempDir(), "a.db")), "version: 2\ntools:\n  web_fetch:\n    quotas: {max_calls_per_turn: 5, max_calls_per_hour: 7}\n")
	var wg sync.WaitGroup
	var allowed atomic.Int32
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// Turns 1 and 2 share the hour budget of 7; each turn is capped at 5.
			turn := core.TurnID(fmt.Sprintf("turn-%d", i%2+1))
			if r.call(t, turn, fmt.Sprintf("c%d", i)).Decision == core.Allow {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()
	if allowed.Load() != 7 {
		t.Fatalf("admitted %d calls, want exactly the hourly limit of 7", allowed.Load())
	}
}

func TestPolicySpec_DefaultSpecStillAudits(t *testing.T) {
	r := newQuotaRig(t, nil, "version: 2\n")
	r.h.Profiles["owner"] = ProfileSpec{} // no policy.yaml
	if v := r.call(t, "turn-1", "a"); v.Decision != core.Allow {
		t.Fatalf("allowlisted tool under the default spec: %+v", v)
	}
	if len(r.log.ev) != 1 || r.log.ev[0].Stage != AuditStagePolicyEvaluate || !strings.HasPrefix(r.log.ev[0].Reason, policy.ReasonDefault+" args_hash=") {
		t.Fatalf("default spec evaluation not audited: %+v", r.log.ev)
	}
	// Execution tools still need a human under the default spec.
	id, _ := core.NewIdentity(quotaTenant, r.prof, "p-1", core.TrustOwner, core.OriginDirect, "c-1", "turn-1")
	def := core.ToolDef{Name: "web_fetch", Effect: core.EffectRead, Execution: true}
	v, _ := r.h.Check(context.Background(), ext.Event{Stage: ext.StagePreTool, Identity: id, Profile: r.prof, ToolDef: &def, ToolCall: &core.ToolCall{ID: "x", Name: "web_fetch", Args: []byte("{}")}})
	if v.Decision != core.HITL {
		t.Fatalf("execution tool under default spec: %+v", v)
	}
}
