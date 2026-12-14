package engine

import (
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"path/filepath"
)

func TestOrders_HintOnlyWhenADraftOrderExists(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := core.Profile{ID: "customer", TenantID: "shop-hint", Kind: core.ProfileCustomer}
	id, err := core.NewIdentity("shop-hint", p, "alice", core.TrustCustomer, core.OriginDirect, "c1", "t1")
	if err != nil {
		t.Fatal(err)
	}
	hint := orderHint(db)
	if got := hint(t.Context(), id); got != "" {
		t.Fatalf("hint without a draft: %q", got)
	}
	st := orders.New(db)
	o, err := st.CreateDraft(t.Context(), id, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	if got := hint(t.Context(), id); !strings.Contains(got, "suggest_related") || !strings.Contains(got, o.ID) {
		t.Fatalf("hint with a draft: %q", got)
	}
	other, _ := core.NewIdentity("shop-hint", p, "bob", core.TrustCustomer, core.OriginDirect, "c2", "t2")
	if got := hint(t.Context(), other); got != "" {
		t.Fatalf("another customer's draft leaked into the hint: %q", got)
	}
	if _, _, err := st.SetStatus(t.Context(), o.ID, "", orders.OrderCancelled); err != nil {
		t.Fatal(err)
	}
	if got := hint(t.Context(), id); got != "" {
		t.Fatalf("hint after the draft closed: %q", got)
	}
}
