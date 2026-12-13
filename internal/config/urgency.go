package config

import (
	"errors"
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

const (
	maxUrgencyKeywords = 50
	maxUrgencyKeyword  = 40
)

// DefaultUrgentKeywords is the Spanish list used when agent.yaml sets no urgency block.
var DefaultUrgentKeywords = []string{
	"reclamo", "queja", "estafa", "demanda", "urgente", "devolución", "superintendencia", "SIC",
}

type urgencyFile struct {
	Keywords []string `yaml:"keywords"`
}

// Urgency is the deterministic urgent-message detector of one agent. The zero
// value uses DefaultUrgentKeywords. Matching ignores case and accents and
// needs whole words (a plural s or es is accepted); no model is involved.
type Urgency struct {
	keywords []string // normalised, space-joined words
}

func buildUrgency(f *urgencyFile) (Urgency, error) {
	if f == nil || len(f.Keywords) == 0 {
		return Urgency{}, nil
	}
	if len(f.Keywords) > maxUrgencyKeywords {
		return Urgency{}, fmt.Errorf("keywords: more than %d entries", maxUrgencyKeywords)
	}
	u := Urgency{}
	for _, k := range f.Keywords {
		if !utf8.ValidString(k) || utf8.RuneCountInString(strings.TrimSpace(k)) > maxUrgencyKeyword {
			return Urgency{}, fmt.Errorf("keywords: each entry must be valid text of at most %d characters", maxUrgencyKeyword)
		}
		n := strings.Join(urgencyWords(k), " ")
		if n == "" {
			return Urgency{}, errors.New("keywords: empty entry")
		}
		u.keywords = append(u.keywords, n)
	}
	return u, nil
}

// Keywords returns the effective keywords in normalised form.
func (u Urgency) Keywords() []string {
	if len(u.keywords) > 0 {
		return append([]string(nil), u.keywords...)
	}
	out := make([]string, 0, len(DefaultUrgentKeywords))
	for _, k := range DefaultUrgentKeywords {
		out = append(out, strings.Join(urgencyWords(k), " "))
	}
	return out
}

// Detect reports whether text contains an urgent keyword.
func (u Urgency) Detect(text string) bool {
	words := urgencyWords(text)
	if len(words) == 0 {
		return false
	}
	padded := " " + strings.Join(words, " ") + " "
	for _, k := range u.Keywords() {
		for _, suffix := range []string{"", "s", "es"} {
			if strings.Contains(padded, " "+k+suffix+" ") {
				return true
			}
		}
	}
	return false
}

var accentFold = strings.NewReplacer("á", "a", "é", "e", "í", "i", "ó", "o", "ú", "u", "ü", "u", "ñ", "n")

// urgencyWords lower-cases, strips Spanish accents and splits on non-letters.
func urgencyWords(s string) []string {
	s = accentFold.Replace(strings.ToLower(s))
	return strings.FieldsFunc(s, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
}
