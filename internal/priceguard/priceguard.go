// Package priceguard finds the money amounts of a text and checks a reply
// against an operator price list (F-067): every amount must be a listed price,
// a listed price times a quantity named in the reply, or a sum of the other amounts of the same reply
// plus at most one listed price (a delivery fee, for instance). Amounts are
// whole Colombian pesos.
package priceguard

import (
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// MaxQuantity is the largest multiple of a listed price a reply may state; the
// reply must also name that quantity.
const MaxQuantity = 50

// maxTerms bounds the amounts of a reply that may add up to a total.
const maxTerms = 12

// amount: an optional currency mark, a number and an optional scale or unit.
var amount = regexp.MustCompile(`(?i)(\$|\bcop\s*\$?|\bcol\$)?\s*(\d(?:[\d.,'’]*\d)?)(\s*(?:mil\b|millones\b|millón\b|millon\b|lucas?\b|k\b))?(\s*(?:pesos\b|cop\b))?`)

var (
	grouped = regexp.MustCompile(`^\d{1,3}(?:[.,'’]\d{3})+$`)
	decimal = regexp.MustCompile(`^\d+[.,]\d{1,2}$`)
	cents   = regexp.MustCompile(`^(\d{1,3}(?:[.'’]\d{3})+),00$`)
	// measure follows a number that is a size, not money.
	measure = regexp.MustCompile(`(?i)^\s*(?:ml|cc|gr?|kg|cm|mm|km|oz|litros?|gramos|mililitros)\b`)
	// spelled is money written in words, which cannot be checked.
	spelled = regexp.MustCompile(`(?i)(?:^|[^\p{L}])(?:dos|tres|cuatro|cinco|seis|siete|ocho|nueve|diez|once|doce|trece|catorce|quince|dieci\p{L}+|veinte|veinti\p{L}+|treinta|cuarenta|cincuenta|sesenta|setenta|ochenta|noventa|cien|ciento|\p{L}+cientos|quinientos)\s+(?:mil|millones|pesos|lucas)(?:[^\p{L}]|$)|(?:^|\p{L}\s+|[^\p{L}\d\s]\s*)(?:mil|un millón)\s+pesos(?:[^\p{L}]|$)`)
)

// bareMin and bareMax bound the digits of a number without mark or separators
// that is read as money when it is a multiple of 100, as in "vale 40000".
const (
	bareMin = 4
	bareMax = 7
)

// Amounts returns the money amounts of text. A number counts as money when it
// has a currency mark ($, COP, pesos), a scale (mil, millones, lucas, k),
// thousands separators (45.000), or four to seven digits ending in 00 and no
// unit of measure; other plain numbers such as quantities, years, sizes or phone
// numbers do not. Ambiguous money, such as "$1.2.3", and money written in words
// are returned as -1 so that a check fails closed.
func Amounts(text string) []int64 {
	var out []int64
	for _, m := range amount.FindAllStringSubmatchIndex(text, -1) {
		mark, num := m[2] >= 0, text[m[4]:m[5]]
		scale := ""
		if m[6] >= 0 {
			scale = strings.ToLower(strings.TrimSpace(text[m[6]:m[7]]))
		}
		unit := m[8] >= 0
		// A digit or letter glued after the match is another token (an id, a code).
		marked := mark || unit || scale != ""
		if end := m[1]; !marked && end < len(text) && isWordByte(text[end]) {
			continue
		}
		if start := m[4]; !mark && start > 0 && isWordByte(text[start-1]) {
			continue
		}
		if c := cents.FindStringSubmatch(num); c != nil {
			num = c[1]
		}
		multiplier := int64(1)
		switch scale {
		case "mil", "k", "luca", "lucas":
			multiplier = 1000
		case "millones", "millón", "millon":
			multiplier = 1_000_000
		}
		money := marked
		var value int64 = -1
		switch {
		case grouped.MatchString(num):
			money = true
			value = digits(num) * multiplier
		case !strings.ContainsAny(num, ".,'’"):
			value = digits(num) * multiplier
			if !money && len(num) >= bareMin && len(num) <= bareMax && value%100 == 0 && !measure.MatchString(text[m[1]:]) {
				money = true
			}
		case decimal.MatchString(num) && multiplier > 1:
			f, err := strconv.ParseFloat(strings.ReplaceAll(num, ",", "."), 64)
			if err == nil {
				value = int64(f*float64(multiplier) + 0.5)
			}
		}
		if money {
			out = append(out, value)
		}
	}
	for range spelled.FindAllString(text, -1) {
		out = append(out, -1)
	}
	return out
}

func isWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b == '_'
}

func digits(s string) int64 {
	n, err := strconv.ParseInt(strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s), 10, 64)
	if err != nil {
		return -1
	}
	return n
}

// Catalog is the set of listed prices.
type Catalog map[int64]bool

// Parse returns the amounts of the price list text as a catalog.
func Parse(text string) Catalog {
	c := Catalog{}
	for _, a := range Amounts(text) {
		if a > 0 {
			c[a] = true
		}
	}
	return c
}

var (
	quantity = regexp.MustCompile(`(?i)(?:^|[^\p{L}\d.,$])(\d{1,2}|una?|uno|dos|tres|cuatro|cinco|seis|siete|ocho|nueve|diez|once|doce)(?:[^\p{L}\d]|[.,](?:\D|$)|$)`)
	words    = map[string]int64{"un": 1, "una": 1, "uno": 1, "dos": 2, "tres": 3, "cuatro": 4, "cinco": 5, "seis": 6,
		"siete": 7, "ocho": 8, "nueve": 9, "diez": 10, "once": 11, "doce": 12}
)

// quantities returns the small counts a text names, in digits or words.
func quantities(text string) map[int64]bool {
	out := map[int64]bool{1: true}
	for _, m := range quantity.FindAllStringSubmatch(text, -1) {
		w := strings.ToLower(m[1])
		n, ok := words[w]
		if !ok {
			n, _ = strconv.ParseInt(w, 10, 64)
		}
		if n >= 1 && n <= MaxQuantity {
			out[n] = true
		}
	}
	return out
}

// listed reports whether a is a price, or a price times a quantity named in
// the same reply.
func (c Catalog) listed(a int64, counts map[int64]bool) bool {
	if a <= 0 {
		return false
	}
	for p := range c {
		if a%p == 0 && counts[a/p] {
			return true
		}
	}
	return false
}

// Unknown returns the amounts of reply that the catalog does not support. An
// amount that is not listed passes when it equals a sum of two or more listed
// amounts of the same reply, optionally plus one listed price.
func (c Catalog) Unknown(reply string) []int64 {
	all := Amounts(reply)
	counts := quantities(reply)
	var terms []int64
	for _, a := range all {
		if c.listed(a, counts) && len(terms) < maxTerms {
			terms = append(terms, a)
		}
	}
	var unknown []int64
	for _, a := range all {
		if !c.listed(a, counts) && !c.total(a, terms) {
			unknown = append(unknown, a)
		}
	}
	return unknown
}

func (c Catalog) total(a int64, terms []int64) bool {
	if a <= 0 {
		return false
	}
	extras := []int64{0}
	for p := range c {
		extras = append(extras, p)
	}
	for mask := 1; mask < 1<<len(terms); mask++ {
		var sum int64
		n := 0
		for i, t := range terms {
			if mask&(1<<i) != 0 {
				sum += t
				n++
			}
		}
		if slices.ContainsFunc(extras, func(e int64) bool { return (n >= 2 || e > 0) && sum+e == a }) {
			return true
		}
	}
	return false
}

// TextPriceUnknown replaces any generated price that cannot be confirmed.
const TextPriceUnknown = "Para no darle un valor equivocado, le pido confirmar el precio directamente con el negocio."
