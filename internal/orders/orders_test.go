package orders_test

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const demoCatalog = `# Catálogo

| Código | Producto | Precio | Variante | Categoría | Etiquetas |
|---|---|---|---|---|---|
| CAM-1 | Camiseta demo | $45.000 | S, M, L | ropa | verano, algodon |
| GOR-1 | Gorra demo | 25000 | | ropa | verano |
| TAZ-1 | Taza demo | 18.000 | | hogar | regalo |
| [CÓDIGO] | [PRODUCTO: reemplazar] | [PRECIO: reemplazar] | | | |
`

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func ident(t *testing.T, tenant core.TenantID, principal, conv string) core.Identity {
	t.Helper()
	p := core.Profile{ID: "customer", TenantID: tenant, Kind: core.ProfileCustomer}
	id, err := core.NewIdentity(tenant, p, core.PrincipalID(principal), core.TrustCustomer, core.OriginDirect, core.ConversationID(conv), "turn-1")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestOrders_CatalogParsesVariantsAndSkipsPlaceholders(t *testing.T) {
	cat := orders.ParseCatalog(demoCatalog)
	if got := len(cat.Products()); got != 5 { // 3 variants + gorra + taza
		t.Fatalf("products: %d %+v", got, cat.Products())
	}
	p, err := cat.Lookup("cam-1", "m")
	if err != nil || p.Price != 4500000 || p.Variant != "M" {
		t.Fatalf("lookup: %+v %v", p, err)
	}
	if _, err := cat.Lookup("CAM-1", ""); !errors.Is(err, orders.ErrInvalid) || !strings.Contains(err.Error(), "S, M, L") {
		t.Fatalf("variant required: %v", err)
	}
	if _, err := cat.Lookup("CAM-1", "XXL"); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("unknown variant: %v", err)
	}
	if _, err := cat.Lookup("GOR-1", "rojo"); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("variant on a product without variants: %v", err)
	}
	if _, err := cat.Lookup("NOPE", ""); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("unknown sku: %v", err)
	}
}

func TestOrders_PricesComeFromCatalogNeverFromInput(t *testing.T) {
	cat := orders.ParseCatalog(demoCatalog)
	items, total, err := orders.Price(cat, []orders.ItemInput{{SKU: "CAM-1", Variant: "L", Qty: 2}, {SKU: "gor-1", Qty: 1}, {SKU: "GOR-1", Qty: 2}})
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 2 || items[1].Qty != 3 || items[0].UnitPrice != 4500000 || total != 2*4500000+3*2500000 {
		t.Fatalf("items %+v total %d", items, total)
	}
	for name, in := range map[string][]orders.ItemInput{
		"no items":   nil,
		"zero qty":   {{SKU: "GOR-1", Qty: 0}},
		"huge qty":   {{SKU: "GOR-1", Qty: 1000}},
		"unknown":    {{SKU: "XYZ", Qty: 1}},
		"empty sku":  {{SKU: " ", Qty: 1}},
		"merged big": {{SKU: "GOR-1", Qty: 60}, {SKU: "GOR-1", Qty: 60}},
	} {
		if _, _, err := orders.Price(cat, in); !errors.Is(err, orders.ErrInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// With no catalog there is nothing to price from: lines stay unpriced.
	items, total, err = orders.Price(orders.Catalog{}, []orders.ItemInput{{SKU: "ANY", Qty: 1}})
	if err != nil || total != 0 || items[0].UnitPrice != 0 {
		t.Fatalf("no catalog: %+v %d %v", items, total, err)
	}
}

func TestOrders_RelatedUsesTagsAndCategoryMaxThree(t *testing.T) {
	cat := orders.ParseCatalog(demoCatalog + "| BUF-1 | Bufanda | 30000 | | ropa | invierno |\n| MED-1 | Medias | 9000 | | ropa | verano |\n")
	rel := cat.Related("CAM-1", 3)
	if len(rel) != 3 || rel[0].SKU != "GOR-1" && rel[0].SKU != "MED-1" {
		t.Fatalf("related: %+v", rel)
	}
	for _, p := range rel {
		if p.SKU == "CAM-1" || p.SKU == "TAZ-1" {
			t.Fatalf("unrelated or self: %+v", rel)
		}
	}
	if got := cat.Related("TAZ-1", 3); len(got) != 0 {
		t.Fatalf("nothing shares: %+v", got)
	}
}

func TestOrders_StateMachine(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	id := ident(t, "shop-a", "alice", "c1")
	o, err := st.CreateDraft(t.Context(), id, []orders.Item{{SKU: "A", Qty: 1, UnitPrice: 100}}, 100, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetStatus(t.Context(), o.ID, "", orders.OrderShipped); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("draft to shipped: %v", err)
	}
	if _, _, err := st.SetStatus(t.Context(), o.ID, "", "bogus"); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("unknown status: %v", err)
	}
	for _, to := range []string{orders.OrderConfirmed, orders.OrderPaid, orders.OrderShipped, orders.OrderDelivered} {
		got, _, err := st.SetStatus(t.Context(), o.ID, "", to)
		if err != nil || got.Status != to {
			t.Fatalf("to %s: %+v %v", to, got, err)
		}
	}
	for _, to := range []string{orders.OrderCancelled, orders.OrderDraft, orders.OrderConfirmed} {
		if _, _, err := st.SetStatus(t.Context(), o.ID, "", to); !errors.Is(err, orders.ErrInvalid) {
			t.Fatalf("delivered is final, moved to %s: %v", to, err)
		}
	}
	if _, err := st.UpdateDraft(t.Context(), o.ID, "", orders.Change{}); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("only drafts change: %v", err)
	}
	// Cancelled is final too, and a draft can be cancelled.
	d, _ := st.CreateDraft(t.Context(), id, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if _, _, err := st.SetStatus(t.Context(), d.ID, "", orders.OrderCancelled); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetStatus(t.Context(), d.ID, "", orders.OrderConfirmed); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("cancelled is final: %v", err)
	}
	if _, _, err := st.SetStatus(t.Context(), "ord_missing", "", orders.OrderConfirmed); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown order: %v", err)
	}
}

func TestOrders_OwnerScopeHidesOtherContactsOrders(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	a := ident(t, "shop-a", "alice", "c1")
	o, err := st.CreateDraft(t.Context(), a, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(t.Context(), o.ID, "bob"); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("bob reads alice's order: %v", err)
	}
	if _, err := st.UpdateDraft(t.Context(), o.ID, "bob", orders.Change{}); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("bob updates alice's order: %v", err)
	}
	if _, _, err := st.SetStatus(t.Context(), o.ID, "bob", orders.OrderCancelled); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("bob cancels alice's order: %v", err)
	}
	if got, err := st.Get(t.Context(), o.ID, "alice"); err != nil || got.Contact != "alice" {
		t.Fatalf("alice: %+v %v", got, err)
	}
	// At most five open drafts per contact.
	for i := 0; i < 4; i++ {
		if _, err := st.CreateDraft(t.Context(), a, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", ""); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := st.CreateDraft(t.Context(), a, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", ""); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("sixth draft: %v", err)
	}
}

func TestOrders_TenantIsolationSeparateDatabases(t *testing.T) {
	dbA, dbB := openDB(t), openDB(t)
	a := ident(t, "shop-a", "alice", "c1")
	o, err := orders.New(dbA).CreateDraft(t.Context(), a, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := orders.New(dbB).Get(t.Context(), o.ID, ""); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("tenant b reads tenant a's order: %v", err)
	}
	if list, err := orders.New(dbB).List(t.Context(), orders.OrderFilter{}); err != nil || len(list) != 0 {
		t.Fatalf("tenant b list: %+v %v", list, err)
	}
}

var weekdayHours = config.WeekHours{
	Monday:    config.DayHours{Open: "09:00", Close: "17:00"},
	Tuesday:   config.DayHours{Open: "09:00", Close: "17:00"},
	Wednesday: config.DayHours{Open: "09:00", Close: "17:00"},
	Thursday:  config.DayHours{Open: "09:00", Close: "17:00"},
	Friday:    config.DayHours{Open: "09:00", Close: "17:00"},
	Saturday:  config.DayHours{Closed: true},
	Sunday:    config.DayHours{Closed: true},
}

func nextWeekday(from time.Time, wd time.Weekday) time.Time {
	d := time.Date(from.Year(), from.Month(), from.Day(), 0, 0, 0, 0, time.UTC).AddDate(0, 0, 1)
	for d.Weekday() != wd {
		d = d.AddDate(0, 0, 1)
	}
	return d
}

func TestAppointments_RejectsOverlapAndClosedHours(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	now := time.Now().UTC()
	mon := nextWeekday(now, time.Monday)
	at := func(day time.Time, h, m int) time.Time {
		return day.Add(time.Duration(h)*time.Hour + time.Duration(m)*time.Minute)
	}
	req := func(who string, start, end time.Time) orders.AppointmentRequest {
		return orders.AppointmentRequest{Identity: ident(t, "shop-a", who, "c-"+who), Service: "Corte", Start: start, End: end,
			Hours: &weekdayHours, Location: time.UTC}
	}
	first, err := st.RequestAppointment(t.Context(), req("alice", at(mon, 10, 0), at(mon, 11, 0)))
	if err != nil || first.Status != orders.ApptRequested {
		t.Fatalf("first: %+v %v", first, err)
	}
	for name, r := range map[string]orders.AppointmentRequest{
		"same slot":       req("bob", at(mon, 10, 0), at(mon, 11, 0)),
		"overlaps start":  req("bob", at(mon, 9, 30), at(mon, 10, 30)),
		"overlaps end":    req("bob", at(mon, 10, 30), at(mon, 11, 30)),
		"inside":          req("bob", at(mon, 10, 15), at(mon, 10, 45)),
		"before opening":  req("bob", at(mon, 8, 0), at(mon, 8, 30)),
		"crosses closing": req("bob", at(mon, 16, 30), at(mon, 17, 30)),
		"after closing":   req("bob", at(mon, 18, 0), at(mon, 19, 0)),
		"sunday":          req("bob", at(nextWeekday(now, time.Sunday), 10, 0), at(nextWeekday(now, time.Sunday), 11, 0)),
		"in the past":     req("bob", now.Add(-2*time.Hour), now.Add(-time.Hour)),
		"too short":       req("bob", at(mon, 12, 0), at(mon, 12, 2)),
		"too long":        req("bob", at(mon, 1, 0), at(mon, 12, 0)),
	} {
		if _, err := st.RequestAppointment(t.Context(), r); !errors.Is(err, orders.ErrInvalid) {
			t.Errorf("%s accepted: %v", name, err)
		}
	}
	// A touching slot is fine, and the rejection text is the same whoever holds the slot.
	if _, err := st.RequestAppointment(t.Context(), req("bob", at(mon, 11, 0), at(mon, 12, 0))); err != nil {
		t.Fatalf("adjacent slot: %v", err)
	}
	// A cancelled appointment frees its slot.
	if _, _, err := st.SetAppointmentStatus(t.Context(), first.ID, orders.ApptCancelled); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RequestAppointment(t.Context(), req("carol", at(mon, 10, 0), at(mon, 11, 0))); err != nil {
		t.Fatalf("freed slot: %v", err)
	}
}

func TestAppointments_StateMachineAndPerContactCap(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	mon := nextWeekday(time.Now().UTC(), time.Monday)
	var ids []string
	for i := 0; i < 3; i++ {
		start := mon.Add(time.Duration(9+i) * time.Hour)
		a, err := st.RequestAppointment(t.Context(), orders.AppointmentRequest{Identity: ident(t, "shop-a", "alice", "c1"), Service: "Corte", Start: start, End: start.Add(time.Hour)})
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, a.ID)
	}
	start := mon.Add(14 * time.Hour)
	if _, err := st.RequestAppointment(t.Context(), orders.AppointmentRequest{Identity: ident(t, "shop-a", "alice", "c1"), Service: "Corte", Start: start, End: start.Add(time.Hour)}); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("fourth upcoming appointment: %v", err)
	}
	if _, _, err := st.SetAppointmentStatus(t.Context(), ids[0], orders.ApptDone); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("requested to done: %v", err)
	}
	if _, _, err := st.SetAppointmentStatus(t.Context(), ids[0], orders.ApptConfirmed); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetAppointmentStatus(t.Context(), ids[0], orders.ApptDone); err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetAppointmentStatus(t.Context(), ids[0], orders.ApptCancelled); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("done is final: %v", err)
	}
	if _, _, err := st.SetAppointmentStatus(t.Context(), "apt_missing", orders.ApptConfirmed); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("unknown appointment: %v", err)
	}
}

func TestOrders_EraseAndMergeSubject(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	a, b := ident(t, "shop-a", "alice", "c1"), ident(t, "shop-a", "bob", "c2")
	if _, err := st.CreateDraft(t.Context(), a, []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "nota de alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateDraft(t.Context(), b, []orders.Item{{SKU: "B", Qty: 1}}, 0, "COP", ""); err != nil {
		t.Fatal(err)
	}
	start := nextWeekday(time.Now().UTC(), time.Monday).Add(10 * time.Hour)
	if _, err := st.RequestAppointment(t.Context(), orders.AppointmentRequest{Identity: a, Service: "Corte", Start: start, End: start.Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	os, as, err := orders.SubjectData(t.Context(), db, "alice")
	if err != nil || len(os) != 1 || len(as) != 1 {
		t.Fatalf("export: %d orders %d appointments %v", len(os), len(as), err)
	}
	if err := orders.EraseSubject(t.Context(), db, "alice"); err != nil {
		t.Fatal(err)
	}
	os, as, _ = orders.SubjectData(t.Context(), db, "alice")
	if len(os) != 0 || len(as) != 0 {
		t.Fatalf("alice data left: %d %d", len(os), len(as))
	}
	if os, _, _ := orders.SubjectData(t.Context(), db, "bob"); len(os) != 1 {
		t.Fatal("erasure touched another contact")
	}
	if err := orders.MergeSubject(t.Context(), db, "bob", "carol"); err != nil {
		t.Fatal(err)
	}
	if os, _, _ := orders.SubjectData(t.Context(), db, "carol"); len(os) != 1 {
		t.Fatal("merge did not move the order")
	}
}

func TestOrders_UpdateDraftConflictWhenRowNotUpdated(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	o, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "alice", "c1"), []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	// A trigger that swallows the update simulates a concurrent writer winning.
	if _, err := db.ExecContext(t.Context(), "CREATE TRIGGER skip_upd BEFORE UPDATE ON orders BEGIN SELECT RAISE(IGNORE); END"); err != nil {
		t.Fatal(err)
	}
	notes := "nuevo"
	if _, err := st.UpdateDraft(t.Context(), o.ID, "alice", orders.Change{Notes: &notes}); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("update that touched no row: %v", err)
	}
}

func TestOrders_SetStatusFromChecksExpectedStatus(t *testing.T) {
	st := orders.New(openDB(t))
	o, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "alice", "c1"), []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := st.SetStatusFrom(t.Context(), o.ID, "alice", orders.OrderConfirmed, orders.OrderCancelled); !errors.Is(err, orders.ErrInvalid) {
		t.Fatalf("wrong expected status: %v", err)
	}
	if got, _, err := st.SetStatusFrom(t.Context(), o.ID, "alice", orders.OrderDraft, orders.OrderCancelled); err != nil || got.Status != orders.OrderCancelled {
		t.Fatalf("draft cancel: %+v %v", got, err)
	}
}

func TestOrders_EraseSubjectRemovesRowsLinkedByConversation(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	// The order's contact differs from the conversation owner (e.g. after a merge).
	linked, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "ghost", "conv-alice"), []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "bob", "conv-bob"), []orders.Item{{SKU: "B", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range [][2]string{{"conv-alice", "alice"}, {"conv-bob", "bob"}} {
		if _, err := db.ExecContext(t.Context(), "INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES (?, 'fake', 'a', ?, 'customer', ?, 0, 0)", c[0], c[0], c[1]); err != nil {
			t.Fatal(err)
		}
	}
	if err := orders.EraseSubject(t.Context(), db, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Get(t.Context(), linked.ID, ""); !errors.Is(err, orders.ErrNotFound) {
		t.Fatalf("order linked to alice's conversation survived: %v", err)
	}
	if _, err := st.Get(t.Context(), other.ID, ""); err != nil {
		t.Fatalf("erasure removed another conversation's order: %v", err)
	}
}

func TestOrders_EraseSubjectPDFsRemovesOnlyTheSubjectsPDFs(t *testing.T) {
	db := openDB(t)
	st := orders.New(db)
	a, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "alice", "c1"), []orders.Item{{SKU: "A", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.CreateDraft(t.Context(), ident(t, "shop-a", "bob", "c2"), []orders.Item{{SKU: "B", Qty: 1}}, 0, "COP", "")
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	pdfs := filepath.Join(dir, filepath.FromSlash(orders.PDFDir))
	if err := os.MkdirAll(pdfs, 0o700); err != nil {
		t.Fatal(err)
	}
	alice := []string{orders.PDFPrefix(a.ID) + "-0011223344556677.pdf", orders.PDFPrefix(a.ID) + "-8899aabbccddeeff.pdf"}
	kept := []string{orders.PDFPrefix(b.ID) + "-0011223344556677.pdf", "other.pdf"}
	for _, name := range append(append([]string{}, alice...), kept...) {
		if err := os.WriteFile(filepath.Join(pdfs, name), []byte("%PDF-1.4"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	if err := orders.EraseSubjectPDFs(t.Context(), db, root, "alice"); err != nil {
		t.Fatal(err)
	}
	for _, name := range alice {
		if _, err := os.Stat(filepath.Join(pdfs, name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("alice PDF %s left: %v", name, err)
		}
	}
	for _, name := range kept {
		if _, err := os.Stat(filepath.Join(pdfs, name)); err != nil {
			t.Errorf("erasure removed %s: %v", name, err)
		}
	}
	// A tenant that never sent a PDF has no directory: nothing to do.
	empty, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer empty.Close()
	if err := orders.EraseSubjectPDFs(t.Context(), db, empty, "alice"); err != nil {
		t.Fatal(err)
	}
}
