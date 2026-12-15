package orders

import (
	"bytes"
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestOrderPDF_ValidHeaderTrailerAndCatalogPrices(t *testing.T) {
	cat := ParseCatalog(`| Código | Producto | Precio | Variante |
|---|---|---|---|
| CAM-1 | Camiseta Demo | $45.000 | M |
| GOR-1 | Gorra Azul | 25000 | |
`)
	items, total, err := Price(cat, []ItemInput{
		{SKU: "CAM-1", Variant: "M", Qty: 2},
		{SKU: "GOR-1", Qty: 1},
	})
	if err != nil {
		t.Fatalf("Price: %v", err)
	}
	if total != 11500000 { // 2*45000 + 25000 = 115000 COP in minor units
		t.Fatalf("total = %d, want 11500000", total)
	}

	loc := time.FixedZone("COT", -5*3600)
	ord := Order{
		ID:        "ord_test123456",
		Status:    OrderDraft,
		Items:     items,
		Total:     total,
		Currency:  "COP",
		CreatedAt: time.Date(2026, 12, 13, 19, 30, 0, 0, time.UTC),
	}

	pdf, err := RenderOrderPDF(ord, "Tienda Sintetica S.A.S.", loc)
	if err != nil {
		t.Fatalf("RenderOrderPDF: %v", err)
	}
	if !bytes.HasPrefix(pdf, []byte("%PDF-1.4\n")) {
		t.Fatalf("missing PDF header: %q", pdf[:min(20, len(pdf))])
	}
	if !bytes.HasSuffix(pdf, []byte("%%EOF\n")) {
		t.Fatalf("missing PDF EOF trailer: %q", pdf[max(0, len(pdf)-20):])
	}
	for _, marker := range [][]byte{[]byte("xref\n"), []byte("trailer\n"), []byte("startxref\n")} {
		if !bytes.Contains(pdf, marker) {
			t.Errorf("PDF missing %q", marker)
		}
	}
	if mime := http.DetectContentType(pdf); mime != "application/pdf" {
		t.Errorf("sniffed MIME = %q, want application/pdf", mime)
	}
	for _, want := range []string{
		"COTIZACION",
		"Tienda Sintetica S.A.S.",
		"ord_test123456",
		"2026-12-13 14:30",
		"CAM-1",
		"Camiseta Demo",
		"GOR-1",
		"COP 45,000",
		"COP 90,000",
		"COP 25,000",
		"COP 115,000",
	} {
		if !bytes.Contains(pdf, []byte(want)) {
			t.Errorf("PDF missing %q", want)
		}
	}

	// Confirmed order renders as a receipt (not quote).
	ord.Status = OrderConfirmed
	receipt, err := RenderOrderPDF(ord, "Tienda Sintetica S.A.S.", loc)
	if err != nil {
		t.Fatalf("RenderOrderPDF receipt: %v", err)
	}
	if !bytes.Contains(receipt, []byte("COMPROBANTE")) {
		t.Errorf("confirmed order PDF missing COMPROBANTE heading")
	}
}

func TestOrderPDF_RejectsNegativeAndOverflowingLines(t *testing.T) {
	base := Order{ID: "o1", Status: OrderDraft, Currency: "COP"}
	for name, items := range map[string][]Item{
		"negative_qty":   {{SKU: "A", Qty: -1, UnitPrice: 100}},
		"negative_price": {{SKU: "A", Qty: 1, UnitPrice: -100}},
		"line_overflow":  {{SKU: "A", Qty: 3, UnitPrice: 1 << 62}},
		"sum_overflow":   {{SKU: "A", Qty: 1, UnitPrice: 1<<63 - 1}, {SKU: "B", Qty: 1, UnitPrice: 1}},
	} {
		o := base
		o.Items = items
		if _, err := RenderOrderPDF(o, "Biz", nil); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestOrderPDF_PaginatesLongOrdersWithHeaderAndPageNumbers(t *testing.T) {
	o := Order{ID: "ord_long", Status: OrderConfirmed, Currency: "COP", CreatedAt: time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)}
	for i := 1; i <= 120; i++ {
		o.Items = append(o.Items, Item{SKU: fmt.Sprintf("SKU-%03d", i), Name: "Producto demo", Qty: 1, UnitPrice: 100})
	}
	pdf, err := RenderOrderPDF(o, "Tienda Sintetica", nil)
	if err != nil {
		t.Fatal(err)
	}
	pages := bytes.Count(pdf, []byte("/Type /Page "))
	if pages < 3 || !bytes.Contains(pdf, []byte(fmt.Sprintf("/Count %d", pages))) {
		t.Fatalf("pages = %d", pages)
	}
	for i := 1; i <= 120; i++ {
		if !bytes.Contains(pdf, []byte(fmt.Sprintf("(SKU-%03d)", i))) {
			t.Fatalf("item %d missing", i)
		}
	}
	for i := 1; i <= pages; i++ {
		if !bytes.Contains(pdf, []byte(fmt.Sprintf("(Pagina %d de %d)", i, pages))) {
			t.Fatalf("page number %d of %d missing", i, pages)
		}
	}
	if n := bytes.Count(pdf, []byte("(Subtotal)")); n != pages {
		t.Fatalf("table header on %d of %d pages", n, pages)
	}
	if n := bytes.Count(pdf, []byte("(Pedido: ord_long)")); n != pages {
		t.Fatalf("order header on %d of %d pages", n, pages)
	}
	if bytes.Contains(pdf, []byte("mas articulos")) || bytes.Count(pdf, []byte("TOTAL: COP 120")) != 1 {
		t.Fatal("items truncated or total missing")
	}
	short, err := RenderOrderPDF(Order{ID: "o1", Status: OrderDraft, Items: o.Items[:2]}, "Biz", nil)
	if err != nil || !bytes.Contains(short, []byte("/Count 1 ")) || !bytes.Contains(short, []byte("(Pagina 1 de 1)")) {
		t.Fatalf("short order: %v", err)
	}
}
