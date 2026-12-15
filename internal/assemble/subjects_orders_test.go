package assemble

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestLey1581_ErasureRemovesOrderPDFs(t *testing.T) {
	home := config.Home(t.TempDir())
	tid := core.TenantID("tienda-sintetica")
	if err := home.InitTenant(tid, "public"); err != nil {
		t.Fatal(err)
	}
	dbPath, err := home.TenantDB(tid)
	if err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	p := core.Profile{ID: "public", TenantID: tid, Kind: core.ProfileCustomer}
	id, err := core.NewIdentity(tid, p, "alice", core.TrustCustomer, core.OriginDirect, "c1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}
	o, err := orders.New(db).CreateDraft(t.Context(), id, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := home.TenantDir(tid)
	if err != nil {
		t.Fatal(err)
	}
	pdf := filepath.Join(dir, filepath.FromSlash(orders.PDFDir), orders.PDFPrefix(o.ID)+"-0011223344556677.pdf")
	if err := os.MkdirAll(filepath.Dir(pdf), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(pdf, []byte("%PDF-1.4"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := (&ordersSubjectHandler{home: home}).Erase(t.Context(), tid, db, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(pdf); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("order PDF survived erasure: %v", err)
	}
	if left, _, _ := orders.SubjectData(t.Context(), db, "alice"); len(left) != 0 {
		t.Fatalf("orders survived erasure: %d", len(left))
	}
}
