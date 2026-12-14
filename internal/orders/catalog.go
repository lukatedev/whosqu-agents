package orders

import (
	"regexp"
	"sort"
	"strings"
	"unicode"

	"github.com/lukatedev/whosqu-agents/internal/priceguard"
)

// Product is one sellable entry of the catalog. Price is in minor units
// (hundredths of the currency); catalog files hold whole amounts.
type Product struct {
	SKU      string
	Name     string
	Variant  string // empty for a product without variants
	Price    int64
	Category string
	Tags     []string
}

// Catalog is the product list parsed from the tenant's catalog files (the same
// markdown tables the price guard reads). A table needs a code column and a
// price column; optional columns name a variant (variante, talla, color, a list
// separated by commas or slashes), a category and tags. The zero value is an
// empty catalog: orders then carry no prices and no SKU is validated.
type Catalog struct {
	products []Product
}

// Empty reports whether the catalog has no priced product.
func (c Catalog) Empty() bool { return len(c.products) == 0 }

// Products returns a copy of the entries.
func (c Catalog) Products() []Product { return append([]Product(nil), c.products...) }

var (
	skuHeads      = []string{"codigo", "sku", "referencia", "ref"}
	nameHeads     = []string{"producto", "nombre", "articulo", "item", "servicio"}
	priceHeads    = []string{"precio", "valor", "price"}
	variantHeads  = []string{"variante", "variantes", "talla", "tallas", "color", "colores", "presentacion"}
	categoryHeads = []string{"categoria", "category", "linea"}
	tagHeads      = []string{"etiquetas", "tags", "palabras clave", "relacionados"}
	plainWhole    = regexp.MustCompile(`^[0-9]{1,9}$`)
)

func fold(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(strings.TrimSpace(s)) {
		switch r {
		case 'á':
			r = 'a'
		case 'é':
			r = 'e'
		case 'í':
			r = 'i'
		case 'ó':
			r = 'o'
		case 'ú', 'ü':
			r = 'u'
		case 'ñ':
			r = 'n'
		}
		if unicode.IsSpace(r) {
			r = ' '
		}
		b.WriteRune(r)
	}
	return b.String()
}

func column(heads []string, header []string) int {
	for i, h := range header {
		for _, want := range heads {
			if fold(h) == want {
				return i
			}
		}
	}
	return -1
}

func splitRow(line string) []string {
	line = strings.TrimSpace(line)
	line = strings.TrimPrefix(line, "|")
	line = strings.TrimSuffix(line, "|")
	parts := strings.Split(line, "|")
	for i := range parts {
		parts[i] = strings.TrimSpace(parts[i])
	}
	return parts
}

func isSeparator(cells []string) bool {
	for _, c := range cells {
		if strings.Trim(c, "-: ") != "" {
			return false
		}
	}
	return len(cells) > 0
}

// priceMinor reads one whole-amount price cell. Anything ambiguous, a template
// placeholder or a cell holding several amounts is not a price.
func priceMinor(cell string) (int64, bool) {
	if plainWhole.MatchString(strings.TrimSpace(cell)) {
		var n int64
		for _, c := range strings.TrimSpace(cell) {
			n = n*10 + int64(c-'0')
		}
		return n * 100, n > 0
	}
	amounts := priceguard.Amounts(cell)
	if len(amounts) != 1 || amounts[0] <= 0 {
		return 0, false
	}
	return amounts[0] * 100, true
}

func splitList(s string) []string {
	f := func(r rune) bool { return r == ',' || r == '/' || r == ';' }
	var out []string
	for _, p := range strings.FieldsFunc(s, f) {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// ParseCatalog reads the markdown tables of text. Rows without a usable code or
// price (template placeholders in square brackets, for instance) are skipped.
func ParseCatalog(text string) Catalog {
	var c Catalog
	var header []string
	cols := struct{ sku, name, price, variant, category, tags int }{}
	for _, line := range strings.Split(text, "\n") {
		if !strings.HasPrefix(strings.TrimSpace(line), "|") {
			header = nil
			continue
		}
		cells := splitRow(line)
		if header == nil {
			cols.sku, cols.price = column(skuHeads, cells), column(priceHeads, cells)
			if cols.sku < 0 || cols.price < 0 {
				continue
			}
			cols.name, cols.variant = column(nameHeads, cells), column(variantHeads, cells)
			cols.category, cols.tags = column(categoryHeads, cells), column(tagHeads, cells)
			header = cells
			continue
		}
		if isSeparator(cells) {
			continue
		}
		get := func(i int) string {
			if i < 0 || i >= len(cells) {
				return ""
			}
			return cells[i]
		}
		sku := get(cols.sku)
		price, ok := priceMinor(get(cols.price))
		if !ok || sku == "" || strings.ContainsAny(sku, "[]") || len(sku) > 64 {
			continue
		}
		p := Product{SKU: sku, Name: get(cols.name), Price: price, Category: get(cols.category)}
		p.Tags = splitList(get(cols.tags))
		variants := splitList(get(cols.variant))
		if len(variants) == 0 {
			c.products = append(c.products, p)
			continue
		}
		for _, v := range variants {
			pv := p
			pv.Variant = v
			c.products = append(c.products, pv)
		}
	}
	return c
}

// Lookup finds the entry for a SKU and variant. A SKU that lists variants needs
// one; a SKU without variants refuses one. Matching ignores case and accents.
func (c Catalog) Lookup(sku, variant string) (Product, error) {
	var withSKU []Product
	for _, p := range c.products {
		if fold(p.SKU) == fold(sku) {
			withSKU = append(withSKU, p)
		}
	}
	if len(withSKU) == 0 {
		return Product{}, errUnknown("sku")
	}
	if len(withSKU) == 1 && withSKU[0].Variant == "" {
		if strings.TrimSpace(variant) != "" {
			return Product{}, errUnknown("variant")
		}
		return withSKU[0], nil
	}
	if strings.TrimSpace(variant) == "" {
		opts := make([]string, 0, len(withSKU))
		for _, p := range withSKU {
			opts = append(opts, p.Variant)
		}
		return Product{}, errChoose(opts)
	}
	for _, p := range withSKU {
		if fold(p.Variant) == fold(variant) {
			return p, nil
		}
	}
	return Product{}, errUnknown("variant")
}

// Related returns up to max other products that share a tag or the category of
// sku, most shared tags first, one entry per SKU.
func (c Catalog) Related(sku string, max int) []Product {
	var base *Product
	for i := range c.products {
		if fold(c.products[i].SKU) == fold(sku) {
			base = &c.products[i]
			break
		}
	}
	if base == nil || max <= 0 {
		return nil
	}
	tags := map[string]bool{}
	for _, t := range base.Tags {
		tags[fold(t)] = true
	}
	type scored struct {
		p     Product
		score int
	}
	seen := map[string]bool{fold(base.SKU): true}
	var found []scored
	for _, p := range c.products {
		if seen[fold(p.SKU)] {
			continue
		}
		score := 0
		for _, t := range p.Tags {
			if tags[fold(t)] {
				score += 2
			}
		}
		if base.Category != "" && fold(p.Category) == fold(base.Category) {
			score++
		}
		if score == 0 {
			continue
		}
		seen[fold(p.SKU)] = true
		found = append(found, scored{p, score})
	}
	sort.SliceStable(found, func(i, j int) bool { return found[i].score > found[j].score })
	var out []Product
	for _, f := range found {
		if len(out) == max {
			break
		}
		out = append(out, f.p)
	}
	return out
}
