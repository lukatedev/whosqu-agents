package scheduler

import (
	"context"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type noAudit struct{ n int }

func (a *noAudit) Record(context.Context, audit.Event) error       { a.n++; return nil }
func (a *noAudit) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

func TestCatalogAutotag_DisabledHandlerNeverCallsTheModelRunner(t *testing.T) {
	calls := 0
	log := &noAudit{}
	run := func(context.Context, core.Identity) (catmedia.TagReport, error) {
		calls++
		return catmedia.TagReport{Tagged: 1}, nil
	}
	for _, enabled := range []bool{false, true} {
		calls = 0
		h, err := CatalogTagHandler(CatalogTagConfig{Tenant: "shop", Policy: config.CatalogAutotag{Enabled: enabled}, Run: run, Audit: log})
		if err != nil {
			t.Fatal(err)
		}
		if err := h(t.Context(), core.Identity{Tenant: "shop", Principal: "job:x"}, Job{}); err != nil {
			t.Fatal(err)
		}
		if want := map[bool]int{false: 0, true: 1}[enabled]; calls != want {
			t.Fatalf("enabled=%v: runner called %d times", enabled, calls)
		}
	}
	if log.n != 1 {
		t.Fatalf("audit events = %d", log.n)
	}
}
