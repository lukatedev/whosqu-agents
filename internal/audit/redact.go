package audit

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

// maxText bounds every free-text column.
const maxText = 300

var patterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(-----END [A-Z ]*PRIVATE KEY-----|$)`), "[REDACTED]"},
	{regexp.MustCompile(`AGE-SECRET-KEY-1[A-Z0-9]{20,}`), "[REDACTED]"},
	{regexp.MustCompile(`(?i)(authorization["']?\s*[=:]\s*["']?)(bearer\s+)?[^\s"'&,}]+`), "${1}${2}[REDACTED]"},
	{regexp.MustCompile(`(?i)\b(bearer)\s+[A-Za-z0-9._~+/=:-]+`), "$1 [REDACTED]"},
	{regexp.MustCompile(`(?i)\b(basic|bot)\s+[A-Za-z0-9._~+/=:-]{12,}`), "$1 [REDACTED]"},
	{regexp.MustCompile(`\bwsq_[A-Za-z0-9_-]{16,}`), "[REDACTED]"},
	{regexp.MustCompile(`AIza[A-Za-z0-9_-]{20,}`), "[REDACTED]"},
	{regexp.MustCompile(`\b(sk|rk|pk)[-_][A-Za-z0-9_-]{16,}`), "[REDACTED]"},
	{regexp.MustCompile(`\b(AKIA|ASIA)[A-Z0-9]{16}\b`), "[REDACTED]"},
	{regexp.MustCompile(`\b(gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})`), "[REDACTED]"},
	{regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}`), "[REDACTED]"},
	{regexp.MustCompile(`(bot)?\d{6,}:[A-Za-z0-9_-]{30,}`), "[REDACTED]"},
	{regexp.MustCompile(`[A-Za-z0-9_-]{23,}\.[A-Za-z0-9_-]{6}\.[A-Za-z0-9_-]{27,}`), "[REDACTED]"},
	{regexp.MustCompile(`eyJ[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+\.[A-Za-z0-9_-]+`), "[REDACTED]"},
	{regexp.MustCompile(`EAA[A-Za-z0-9]{30,}`), "[REDACTED]"},
	{regexp.MustCompile(`(?i)([a-z0-9_-]*(?:key|token|secret|password|passwd)["']?\s*[=:]\s*)["']?[^\s"'&,}]+`), "${1}[REDACTED]"},
	{regexp.MustCompile(`://[^/\s@]+@`), "://[REDACTED]@"},
}

var identifierPatterns = []struct {
	re   *regexp.Regexp
	with string
}{
	{regexp.MustCompile(`[\w.+-]+@[\w-]+(\.[\w-]+)+`), "[ID]"}, // e-mail, JID
	{regexp.MustCompile(`\+\d[\d\s().-]{6,}\d`), "[NUMBER]"},   // formatted international phone
	{regexp.MustCompile(`\+?\d{7,}`), "[NUMBER]"},              // phone and account numbers
}

// Redact removes credentials and personal identifiers from free text.
func Redact(s string) string {
	s = RedactSecrets(s)
	for _, p := range identifierPatterns {
		s = p.re.ReplaceAllString(s, p.with)
	}
	return s
}

// RedactSecrets removes credentials while preserving personal identifiers, unlike Redact.
func RedactSecrets(s string) string {
	for _, p := range patterns {
		s = p.re.ReplaceAllString(s, p.with)
	}
	return s
}

// Sanitize applies the pattern redactor, the length cap and UTF-8 repair, for text that
// predates the logger (legacy rows imported by the migrator).
func Sanitize(s string) string { return clean(nil, s) }

// clean applies the literal-secret redactor, the pattern redactor, a length cap that never
// splits a rune, and UTF-8 repair.
func clean(known func(string) string, s string) string {
	if known != nil {
		s = known(s)
	}
	s = strings.ToValidUTF8(s, "?")
	s = Redact(s)
	if len(s) > maxText {
		cut := maxText
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = s[:cut] + "..."
	}
	return strings.ToValidUTF8(s, "?")
}
