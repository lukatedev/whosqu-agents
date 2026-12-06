package config

import (
	"errors"
	"fmt"
	"unicode/utf8"
)

// ErrHostileText means a string holds characters that can forge or hide structure.
var ErrHostileText = errors.New("config: text contains forbidden control or direction characters")

// isHostileRune reports C1 controls, Unicode bidirectional controls, line and paragraph
// separators and the byte order mark. These can reorder or hide text shown to humans.
func isHostileRune(r rune) bool {
	switch {
	case r >= 0x80 && r <= 0x9f: // C1 controls
		return true
	case r == 0x2028 || r == 0x2029: // line and paragraph separators
		return true
	case r == 0x061c || r == 0x200e || r == 0x200f: // Arabic letter mark, LRM, RLM
		return true
	case r >= 0x202a && r <= 0x202e: // embeddings and overrides
		return true
	case r >= 0x2066 && r <= 0x2069: // isolates
		return true
	case r == 0xfeff:
		return true
	}
	return false
}

// CheckText rejects invalid UTF-8, C0 controls other than tab, newline and carriage
// return, C1 controls, BiDi controls and U+2028 / U+2029.
func CheckText(s string) error {
	if !utf8.ValidString(s) {
		return fmt.Errorf("%w: invalid UTF-8", ErrHostileText)
	}
	for _, r := range s {
		if r == 0x7f || (r < 0x20 && r != '\n' && r != '\r' && r != '\t') || isHostileRune(r) {
			return fmt.Errorf("%w: U+%04X", ErrHostileText, r)
		}
	}
	return nil
}
