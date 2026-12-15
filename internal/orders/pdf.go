package orders

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"time"
)

// RenderOrderPDF generates a minimal, valid PDF 1.4 quote (for draft orders) or
// receipt (for confirmed/paid/shipped/delivered orders) using only the Go standard
// library. Prices come solely from the order's stored catalog-priced items.
func RenderOrderPDF(o Order, businessName string, loc *time.Location) ([]byte, error) {
	if strings.TrimSpace(o.ID) == "" {
		return nil, invalid("order id is required")
	}
	if loc == nil {
		loc = time.UTC
	}
	biz := strings.TrimSpace(businessName)
	if biz == "" {
		biz = "Business"
	}
	currency := strings.TrimSpace(o.Currency)
	if currency == "" {
		currency = "COP"
	}
	heading := "COMPROBANTE DE PEDIDO"
	if o.Status == OrderDraft {
		heading = "COTIZACION"
	} else if o.Status == OrderCancelled {
		heading = "PEDIDO CANCELADO"
	}

	dateStr := o.CreatedAt.In(loc).Format("2006-01-02 15:04")
	var pages []*bytes.Buffer
	var stream *bytes.Buffer
	y := 0
	line := func(font string, size, x int, text string) {
		fmt.Fprintf(stream, "BT /%s %d Tf %d %d Td (%s) Tj ET\n", font, size, x, y, pdfEscape(text))
	}
	rule := func() {
		fmt.Fprintf(stream, "0.5 w 50 %d m 562 %d l S\n", y, y)
		y -= 16
	}
	// newPage starts a page with the document and table headers, so every page
	// of a long order reads on its own.
	newPage := func() {
		stream = new(bytes.Buffer)
		pages = append(pages, stream)
		y = 750
		line("F2", 16, 50, truncatePDF(biz, 60))
		y -= 20
		line("F2", 12, 50, heading)
		y -= 18
		rule()
		line("F1", 10, 50, "Pedido: "+o.ID)
		line("F1", 10, 340, "Fecha: "+dateStr)
		y -= 15
		line("F1", 10, 50, "Estado: "+o.Status)
		line("F1", 10, 340, "Moneda: "+currency)
		y -= 18
		rule()
		line("F2", 10, 50, "SKU")
		line("F2", 10, 130, "Producto")
		line("F2", 10, 330, "Cant.")
		line("F2", 10, 380, "Unitario")
		line("F2", 10, 470, "Subtotal")
		y -= 14
		rule()
	}
	newPage()

	// Items (prices from stored order / catalog only)
	var computed int64
	for _, it := range o.Items {
		if it.Qty < 0 || it.UnitPrice < 0 {
			return nil, invalid("item quantity and price cannot be negative")
		}
		if y < 70 {
			newPage()
		}
		name := strings.TrimSpace(it.Name)
		if name == "" {
			name = it.SKU
		}
		if v := strings.TrimSpace(it.Variant); v != "" {
			name += " (" + v + ")"
		}
		sub, ok := mulInt64(int64(it.Qty), it.UnitPrice)
		if !ok {
			return nil, invalid("item line total overflows")
		}
		if computed > math.MaxInt64-sub {
			return nil, invalid("order total overflows")
		}
		computed += sub

		unitStr := "Por cotizar"
		subStr := "Por cotizar"
		if it.UnitPrice > 0 {
			unitStr = formatMoney(currency, it.UnitPrice)
			subStr = formatMoney(currency, sub)
		}

		line("F1", 9, 50, truncatePDF(it.SKU, 14))
		line("F1", 9, 130, truncatePDF(name, 34))
		line("F1", 9, 335, fmt.Sprintf("%d", it.Qty))
		line("F1", 9, 380, unitStr)
		line("F1", 9, 470, subStr)
		y -= 15
	}

	if y < 90 {
		newPage()
	}
	y -= 6
	rule()

	total := o.Total
	if total == 0 && computed > 0 {
		total = computed
	}
	if total > 0 {
		line("F2", 12, 340, "TOTAL: "+formatMoney(currency, total))
	} else {
		line("F2", 11, 340, "TOTAL: Por cotizar")
	}

	contents := make([][]byte, len(pages))
	for i, pg := range pages {
		stream, y = pg, 40
		line("F1", 8, 500, fmt.Sprintf("Pagina %d de %d", i+1, len(pages)))
		contents[i] = pg.Bytes()
	}
	return buildPDF(contents), nil
}

// buildPDF wraps Letter-size content streams, one per page, into a valid PDF
// 1.4 document with exact byte offsets in the xref table.
func buildPDF(pages [][]byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("%PDF-1.4\n")

	// 1 catalog, 2 page tree, 3-4 fonts, then a page and its content per page.
	n := 4 + 2*len(pages)
	offsets := make([]int, n+1)
	writeObj := func(num int, body string) {
		offsets[num] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n%s\nendobj\n", num, body)
	}
	kids := make([]string, len(pages))
	for i := range pages {
		kids[i] = fmt.Sprintf("%d 0 R", 5+2*i)
	}
	writeObj(1, "<< /Type /Catalog /Pages 2 0 R >>")
	writeObj(2, fmt.Sprintf("<< /Type /Pages /Kids [%s] /Count %d >>", strings.Join(kids, " "), len(pages)))
	writeObj(3, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica /Encoding /WinAnsiEncoding >>")
	writeObj(4, "<< /Type /Font /Subtype /Type1 /BaseFont /Helvetica-Bold /Encoding /WinAnsiEncoding >>")
	for i, content := range pages {
		page, cont := 5+2*i, 6+2*i
		writeObj(page, fmt.Sprintf("<< /Type /Page /Parent 2 0 R /MediaBox [0 0 612 792] /Resources << /Font << /F1 3 0 R /F2 4 0 R >> >> /Contents %d 0 R >>", cont))
		offsets[cont] = buf.Len()
		fmt.Fprintf(&buf, "%d 0 obj\n<< /Length %d >>\nstream\n", cont, len(content))
		buf.Write(content)
		buf.WriteString("endstream\nendobj\n")
	}

	xrefPos := buf.Len()
	fmt.Fprintf(&buf, "xref\n0 %d\n0000000000 65535 f \n", n+1)
	for i := 1; i <= n; i++ {
		fmt.Fprintf(&buf, "%010d 00000 n \n", offsets[i])
	}
	fmt.Fprintf(&buf, "trailer\n<< /Size %d /Root 1 0 R >>\nstartxref\n%d\n%%%%EOF\n", n+1, xrefPos)
	return buf.Bytes()
}

// formatMoney formats minor units (hundredths) with thousands separators,
// e.g. 4500000 -> "COP 45,000", 4500050 -> "COP 45,000.50".
func formatMoney(currency string, minor int64) string {
	neg := minor < 0
	if neg {
		minor = -minor
	}
	whole := minor / 100
	frac := minor % 100
	s := fmt.Sprintf("%d", whole)
	var b strings.Builder
	if neg {
		b.WriteByte('-')
	}
	b.WriteString(currency)
	b.WriteByte(' ')
	rem := len(s) % 3
	if rem > 0 {
		b.WriteString(s[:rem])
	}
	for i := rem; i < len(s); i += 3 {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s[i : i+3])
	}
	if frac != 0 {
		fmt.Fprintf(&b, ".%02d", frac)
	}
	return b.String()
}

// pdfEscape encodes a UTF-8 string into a PDF WinAnsi string literal, escaping
// PDF delimiters and stripping control characters.
func pdfEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch {
		case r == '\\' || r == '(' || r == ')':
			b.WriteByte('\\')
			b.WriteByte(byte(r))
		case r >= 0x20 && r <= 0x7E:
			b.WriteByte(byte(r))
		case r >= 0xA0 && r <= 0xFF:
			// ISO-8859-1 / WinAnsi printable Latin-1 (Spanish accents, ñ, ¿, ¡).
			b.WriteByte(byte(r))
		case r == '\t' || r == '\n' || r == '\r':
			b.WriteByte(' ')
		default:
			b.WriteByte('?')
		}
	}
	return b.String()
}

func truncatePDF(s string, maxRunes int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= maxRunes {
		return string(r)
	}
	if maxRunes <= 3 {
		return string(r[:maxRunes])
	}
	return string(r[:maxRunes-3]) + "..."
}

// mulInt64 multiplies non-negative a and b, reporting false on overflow.
func mulInt64(a, b int64) (int64, bool) {
	if a == 0 || b == 0 {
		return 0, true
	}
	if a > math.MaxInt64/b {
		return 0, false
	}
	return a * b, true
}
