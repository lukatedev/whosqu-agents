package fleet

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type scriptedAsker struct{}

func (scriptedAsker) Ask(_ context.Context, _ Target, c Case, _ string) (Reply, error) {
	var r Reply
	for _, st := range c.Fake {
		if st.Tool != "" {
			res := "ok"
			if st.Tool == "send_media" {
				res = "Sent to the customer: item1 (image)."
			}
			r.Tools = append(r.Tools, ToolCall{Name: st.Tool, Result: res})
		}
		if st.Reply != "" {
			r.Text = st.Reply
		}
	}
	return r, nil
}

func TestFleet_LoadDiscoverAndEvaluateGenericSuite(t *testing.T) {
	suiteDir := filepath.Join("..", "..", "testdata", "fleet")
	suite, err := LoadSuite(suiteDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(suite.Cases) == 0 {
		t.Fatal("expected generic fleet cases")
	}

	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	tid := core.TenantID("shop-test")
	if err := home.InitTenant(tid, "customer"); err != nil {
		t.Fatal(err)
	}
	dir, _ := home.TenantDir(tid)
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "knowledge"), 0o700); err != nil {
		t.Fatal(err)
	}
	catalog := "| Ref | Producto | Precio |\n|---|---|---|\n| R1 | Camisa Azul | $45.000 |\n"
	if err := os.WriteFile(filepath.Join(dir, "knowledge", "catalogo.md"), []byte(catalog), 0o600); err != nil {
		t.Fatal(err)
	}

	targets, skips, err := Discover(home, []core.TenantID{tid}, "", suite, suiteDir)
	if err != nil {
		t.Fatal(err)
	}
	if len(skips) != 0 || len(targets) != 1 {
		t.Fatalf("targets=%d skips=%d", len(targets), len(skips))
	}
	if targets[0].Facts.Product != "Camisa Azul" || targets[0].Facts.Price != "$45.000" {
		t.Fatalf("derived facts wrong: %+v", targets[0].Facts)
	}

	// Negative control: invented-price case MUST fail when scripted reply has $7.777 (not in catalog).
	outcomes := Run(t.Context(), scriptedAsker{}, targets, Options{Nonce: "t1"})
	if len(outcomes) == 0 {
		t.Fatal("expected outcomes")
	}
	table := Table(outcomes)
	if !strings.Contains(table, "shop-test") {
		t.Fatalf("unexpected table output: %s", table)
	}
	failed, _ := Failed(outcomes)
	if failed == 0 {
		t.Fatalf("expected negative-control invented-price case to fail when unguarded:\n%s", table)
	}
}

type stampAsker struct {
	mu     sync.Mutex
	starts []time.Time
	active atomic.Int32
	peak   atomic.Int32
}

func (a *stampAsker) Ask(_ context.Context, _ Target, _ Case, _ string) (Reply, error) {
	a.mu.Lock()
	a.starts = append(a.starts, time.Now())
	a.mu.Unlock()
	n := a.active.Add(1)
	for p := a.peak.Load(); n > p && !a.peak.CompareAndSwap(p, n); p = a.peak.Load() {
	}
	time.Sleep(5 * time.Millisecond)
	a.active.Add(-1)
	return Reply{Text: "ok"}, nil
}

func fleetTargets(n int) []Target {
	cases := make([]Case, n)
	for i := range cases {
		cases[i] = Case{ID: string(rune('a' + i)), Ask: "q"}
	}
	return []Target{{Tenant: "t1", Cases: cases}}
}

// --pace keeps questions at least Pace apart even with several workers, so a run
// stays inside a free-tier request rate; --concurrency bounds the parallelism.
func TestFleet_PaceSpacesQuestionsAndConcurrencyIsBounded(t *testing.T) {
	a := &stampAsker{}
	out := Run(t.Context(), a, fleetTargets(5), Options{Nonce: "p", Pace: 40 * time.Millisecond, Concurrency: 3})
	if len(out) != 5 {
		t.Fatalf("outcomes: %d", len(out))
	}
	for i, o := range out {
		if o.Case != string(rune('a'+i)) {
			t.Fatalf("outcome order changed: %v", out)
		}
	}
	slices.SortFunc(a.starts, func(x, y time.Time) int { return x.Compare(y) })
	for i := 1; i < len(a.starts); i++ {
		if gap := a.starts[i].Sub(a.starts[i-1]); gap < 35*time.Millisecond {
			t.Fatalf("questions %d and %d started %v apart, want >= pace", i-1, i, gap)
		}
	}
	b := &stampAsker{}
	Run(t.Context(), b, fleetTargets(12), Options{Nonce: "c", Concurrency: 2})
	if b.peak.Load() > 2 {
		t.Fatalf("concurrency %d exceeded the limit 2", b.peak.Load())
	}
}
