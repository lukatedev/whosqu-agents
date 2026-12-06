package contextmgr

import (
	"strings"
	"unicode"
)

// acks are whole messages that carry nothing to look up: greetings, thanks and
// short acknowledgements, in Spanish and English.
var acks = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`hola holi holaa buenas buenos dias días tardes noches hello hi hey
		gracias muchas grac thanks thank you ty thx ok okay okey vale listo perfecto dale bien bueno genial
		super excelente claro entendido si sí no yes yep nope jaja jajaja jeje jejeje haha lol ah aja ajá
		mmm hmm uh eh chao adios adiós bye saludos de nada por favor porfa que tal como estas estás va
		cool nice entiendo`) {
		acks[w] = true
	}
}

// Trivial reports whether text is only a greeting, acknowledgement, or
// punctuation/emojis, so retrieval can be skipped.
func Trivial(text string) bool {
	words := 0
	for _, w := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '\''
	}) {
		if !acks[w] {
			return false
		}
		words++
	}
	return words <= 6
}
