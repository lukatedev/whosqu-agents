package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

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
