package orders

import (
	"bytes"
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
