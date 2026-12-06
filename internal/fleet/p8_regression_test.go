package fleet

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestP8FleetDiscoveryReportsBrokenInputs(t *testing.T) {
	const tenant core.TenantID = "shop"
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant(tenant, "customer"); err != nil {
		t.Fatal(err)
	}
	dir, err := home.TenantDir(tenant)
	if err != nil {
		t.Fatal(err)
	}
	write := func(file, data string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	discover := func() ([]Target, []Skip, error) {
		return Discover(home, []core.TenantID{tenant}, "", Suite{}, t.TempDir())
	}
	write("agent.yaml", "[")
	if _, skipped, err := discover(); err != nil || len(skipped) != 1 || !skipped[0].Failed {
		t.Fatalf("broken agent file vanished: skips=%v err=%v", skipped, err)
	}
	write("agent.yaml", "name: Shop\nprofiles:\n  customer:\n    kind: public\n")
	write("runtime.yaml", "unsupported_field: true")
	if _, _, err := discover(); err == nil || !strings.Contains(err.Error(), "runtime configuration") {
		t.Fatalf("broken runtime file was accepted: %v", err)
	}
	write("runtime.yaml", "{}")
	if err := os.MkdirAll(filepath.Join(dir, catmedia.Dir), 0o700); err != nil {
		t.Fatal(err)
	}
	write(filepath.Join(catmedia.Dir, catmedia.IndexFile), "[")
	if _, _, err := discover(); err == nil || !strings.Contains(err.Error(), "media") {
		t.Fatalf("broken media library was accepted: %v", err)
	}
}

type p8BudgetAsker struct{ calls int }

func (a *p8BudgetAsker) Ask(context.Context, Target, Case, string) (Reply, error) {
	a.calls++
	return Reply{CostMicroUSD: 11,
			Tools: []ToolCall{{Name: "send_media", Result: "Sent to the customer: image."}}},
		nil
}

func TestP8FleetEnforcesCostAndRecognizesToolResults(t *testing.T) {
	asker := new(p8BudgetAsker)
	outcomes := Run(t.Context(), asker, []Target{{Tenant: "shop", Cases: []Case{{ID: "first"}, {ID: "second"}}}},
		Options{BudgetMicroUSD: 10})
	if len(outcomes) != 2 || outcomes[0].Status != Fail || outcomes[0].Cost != 11 ||
		outcomes[1].Status != Skp || asker.calls != 1 {
		t.Fatalf("budget results=%+v, calls=%d", outcomes, asker.calls)
	}
	if !sentMedia(Reply{Tools: []ToolCall{{Name: "send_media", Result: "Sent to the customer: image."}}}) {
		t.Fatal("successful media tool result was ignored")
	}
	if sentMedia(Reply{Tools: []ToolCall{{Name: "send_media", Result: "Sent to the customer: image.", IsError: true}}}) {
		t.Fatal("erroneous tool result was reported as delivery")
	}
}
