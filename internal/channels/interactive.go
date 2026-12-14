package channels

import (
	"errors"
	"fmt"
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Interactive message kinds.
const (
	InteractiveButtons = "buttons"
	InteractiveList    = "list"
	InteractiveCTAURL  = "cta_url"
)

// WhatsApp Cloud API interactive message limits.
const (
	MaxInteractiveBodyRunes        = 1024
	MaxInteractiveHeaderRunes      = 60
	MaxInteractiveFooterRunes      = 60
	MaxInteractiveButtons          = 3
	MaxInteractiveButtonTitleRunes = 20
	MaxInteractiveButtonIDRunes    = 256
	MaxInteractiveListSections     = 10
	MaxInteractiveListRows         = 10
	MaxInteractiveSectionRunes     = 24
	MaxInteractiveRowIDRunes       = 200
	MaxInteractiveRowTitleRunes    = 24
	MaxInteractiveRowDescRunes     = 72
	MaxInteractiveCTATextRunes     = 20
	MaxInteractiveURLBytes         = 2048
)

// ErrInvalidInteractive marks an interactive message that violates WhatsApp limits or structure.
var ErrInvalidInteractive = errors.New("invalid interactive message")

func invalidInteractive(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalidInteractive, fmt.Sprintf(format, args...))
}

func validText(s string, maxRunes int) bool {
	if !utf8.ValidString(s) {
		return false
	}
	return utf8.RuneCountInString(s) <= maxRunes
}

// ValidateInteractive checks structural and length limits for an outbound
// interactive message. Unknown kinds fail closed.
func ValidateInteractive(iv *core.Interactive) error {
	if iv == nil {
		return invalidInteractive("interactive payload is nil")
	}
	body := strings.TrimSpace(iv.Body)
	if body == "" || !validText(body, MaxInteractiveBodyRunes) {
		return invalidInteractive("body is required and at most %d characters", MaxInteractiveBodyRunes)
	}
	header := strings.TrimSpace(iv.Header)
	if header != "" && !validText(header, MaxInteractiveHeaderRunes) {
		return invalidInteractive("header is at most %d characters", MaxInteractiveHeaderRunes)
	}
	footer := strings.TrimSpace(iv.Footer)
	if footer != "" && !validText(footer, MaxInteractiveFooterRunes) {
		return invalidInteractive("footer is at most %d characters", MaxInteractiveFooterRunes)
	}

	switch iv.Kind {
	case InteractiveButtons:
		if len(iv.Sections) > 0 || strings.TrimSpace(iv.URL) != "" {
			return invalidInteractive("buttons message cannot include sections or url")
		}
		if len(iv.Buttons) == 0 || len(iv.Buttons) > MaxInteractiveButtons {
			return invalidInteractive("buttons requires between 1 and %d buttons", MaxInteractiveButtons)
		}
		seen := make(map[string]bool, len(iv.Buttons))
		for i, b := range iv.Buttons {
			id := strings.TrimSpace(b.ID)
			title := strings.TrimSpace(b.Title)
			if id == "" || !validText(id, MaxInteractiveButtonIDRunes) {
				return invalidInteractive("button %d id is required and at most %d characters", i+1, MaxInteractiveButtonIDRunes)
			}
			if seen[id] {
				return invalidInteractive("duplicate button id %q", id)
			}
			seen[id] = true
			if title == "" || !validText(title, MaxInteractiveButtonTitleRunes) {
				return invalidInteractive("button %d title is required and at most %d characters", i+1, MaxInteractiveButtonTitleRunes)
			}
		}
		return nil

	case InteractiveList:
		if len(iv.Buttons) > 0 || strings.TrimSpace(iv.URL) != "" {
			return invalidInteractive("list message cannot include buttons or url")
		}
		btnText := strings.TrimSpace(iv.ButtonText)
		if btnText == "" || !validText(btnText, MaxInteractiveButtonTitleRunes) {
			return invalidInteractive("button_text is required and at most %d characters", MaxInteractiveButtonTitleRunes)
		}
		if len(iv.Sections) == 0 || len(iv.Sections) > MaxInteractiveListSections {
			return invalidInteractive("list requires between 1 and %d sections", MaxInteractiveListSections)
		}
		seen := map[string]bool{}
		totalRows := 0
		for si, sec := range iv.Sections {
			secTitle := strings.TrimSpace(sec.Title)
			if len(iv.Sections) > 1 && secTitle == "" {
				return invalidInteractive("section %d title is required when multiple sections are used", si+1)
			}
			if secTitle != "" && !validText(secTitle, MaxInteractiveSectionRunes) {
				return invalidInteractive("section %d title is at most %d characters", si+1, MaxInteractiveSectionRunes)
			}
			if len(sec.Rows) == 0 {
				return invalidInteractive("section %d must have at least 1 row", si+1)
			}
			for ri, row := range sec.Rows {
				totalRows++
				if totalRows > MaxInteractiveListRows {
					return invalidInteractive("list allows at most %d rows across all sections", MaxInteractiveListRows)
				}
				id := strings.TrimSpace(row.ID)
				title := strings.TrimSpace(row.Title)
				desc := strings.TrimSpace(row.Description)
				if id == "" || !validText(id, MaxInteractiveRowIDRunes) {
					return invalidInteractive("row %d id is required and at most %d characters", totalRows, MaxInteractiveRowIDRunes)
				}
				if seen[id] {
					return invalidInteractive("duplicate row id %q", id)
				}
				seen[id] = true
				if title == "" || !validText(title, MaxInteractiveRowTitleRunes) {
					return invalidInteractive("row %d (section %d) title is required and at most %d characters", ri+1, si+1, MaxInteractiveRowTitleRunes)
				}
				if desc != "" && !validText(desc, MaxInteractiveRowDescRunes) {
					return invalidInteractive("row %d (section %d) description is at most %d characters", ri+1, si+1, MaxInteractiveRowDescRunes)
				}
			}
		}
		return nil

	case InteractiveCTAURL:
		if len(iv.Buttons) > 0 || len(iv.Sections) > 0 {
			return invalidInteractive("cta_url message cannot include buttons or sections")
		}
		btnText := strings.TrimSpace(iv.ButtonText)
		if btnText == "" || !validText(btnText, MaxInteractiveCTATextRunes) {
			return invalidInteractive("button_text is required and at most %d characters", MaxInteractiveCTATextRunes)
		}
		if _, err := ParseCTAURL(iv.URL); err != nil {
			return err
		}
		return nil

	default:
		return invalidInteractive("unknown kind %q", iv.Kind)
	}
}

// ParseCTAURL parses and validates a CTA URL: it must be an https URL with a
// non-empty host, no userinfo, and no whitespace or control characters.
func ParseCTAURL(raw string) (*url.URL, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" || len(raw) > MaxInteractiveURLBytes {
		return nil, invalidInteractive("url is required and at most %d bytes", MaxInteractiveURLBytes)
	}
	if strings.ContainsFunc(raw, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) {
		return nil, invalidInteractive("url cannot contain spaces or control characters")
	}
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "https") || u.Hostname() == "" || u.User != nil {
		return nil, invalidInteractive("cta url must be a valid https URL")
	}
	return u, nil
}

// FormatInteractiveText renders an interactive message as plain numbered text
// for channels that do not support native interactive payloads (wabridge, webrelay).
func FormatInteractiveText(iv *core.Interactive) (string, error) {
	if err := ValidateInteractive(iv); err != nil {
		return "", err
	}
	var b strings.Builder
	if h := strings.TrimSpace(iv.Header); h != "" {
		b.WriteString(h)
		b.WriteString("\n\n")
	}
	b.WriteString(strings.TrimSpace(iv.Body))

	switch iv.Kind {
	case InteractiveButtons:
		b.WriteString("\n")
		for i, btn := range iv.Buttons {
			fmt.Fprintf(&b, "\n%d. %s", i+1, strings.TrimSpace(btn.Title))
		}
	case InteractiveList:
		n := 0
		for _, sec := range iv.Sections {
			b.WriteString("\n")
			if t := strings.TrimSpace(sec.Title); t != "" {
				fmt.Fprintf(&b, "\n%s:", t)
			}
			for _, row := range sec.Rows {
				n++
				title := strings.TrimSpace(row.Title)
				desc := strings.TrimSpace(row.Description)
				if desc != "" {
					fmt.Fprintf(&b, "\n%d. %s - %s", n, title, desc)
				} else {
					fmt.Fprintf(&b, "\n%d. %s", n, title)
				}
			}
		}
	case InteractiveCTAURL:
		fmt.Fprintf(&b, "\n\n%s: %s", strings.TrimSpace(iv.ButtonText), strings.TrimSpace(iv.URL))
	}

	if f := strings.TrimSpace(iv.Footer); f != "" {
		b.WriteString("\n\n")
		b.WriteString(f)
	}
	return b.String(), nil
}
