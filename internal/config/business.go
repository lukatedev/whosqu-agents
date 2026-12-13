package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	MaxBusinessName        = 120
	MaxBusinessDescription = 500
	MaxBusinessAddress     = 200
	MaxBusinessPhone       = 40
	MaxBusinessPayment     = 300
	MaxBusinessDelivery    = 500
	MaxFAQItems            = 25
	MaxFAQQuestion         = 200
	MaxFAQAnswer           = 1000
)

var toneTexts = map[string]string{
	"formal":  "Tono de respuesta: formal, respetuoso y claro. Atiende con cortesía profesional y precisión.",
	"cercano": "Tono de respuesta: cercano, amable y cálido, manteniendo siempre el respeto y la claridad.",
	"breve":   "Tono de respuesta: breve, directo y conciso. Responde al grano con información útil.",
}

// ValidTones returns the allowed business tone identifiers in display order.
func ValidTones() []string {
	return []string{"formal", "cercano", "breve"}
}

// ToneText returns the fixed operator-written Spanish instruction for tone.
func ToneText(tone string) (string, bool) {
	t, ok := toneTexts[tone]
	return t, ok
}

// DayHours describes opening hours for one weekday.
type DayHours struct {
	Closed bool   `json:"closed"`
	Open   string `json:"open,omitempty"`
	Close  string `json:"close,omitempty"`
}

// WeekHours describes opening hours from Monday to Sunday.
type WeekHours struct {
	Monday    DayHours `json:"monday"`
	Tuesday   DayHours `json:"tuesday"`
	Wednesday DayHours `json:"wednesday"`
	Thursday  DayHours `json:"thursday"`
	Friday    DayHours `json:"friday"`
	Saturday  DayHours `json:"saturday"`
	Sunday    DayHours `json:"sunday"`
}

// FAQItem is one question-and-answer pair in the business profile.
type FAQItem struct {
	Question string `json:"question"`
	Answer   string `json:"answer"`
}

// Business is the closed customer-editable business profile for one agent.
type Business struct {
	Name           string    `json:"name"`
	Description    string    `json:"description"`
	Address        string    `json:"address"`
	Phone          string    `json:"phone"`
	PaymentMethods string    `json:"payment_methods"`
	DeliveryInfo   string    `json:"delivery_info"`
	Hours          WeekHours `json:"hours"`
	FAQ            []FAQItem `json:"faq"`
	Tone           string    `json:"tone"`
}

// clientSettingKeys is the one whitelist of business settings a client may be
// allowed to edit, in display order: exactly the JSON keys of Business. Nothing
// else (timezone, plan, models, tools, approvers, budget) is ever client-editable.
var clientSettingKeys = []string{
	"name", "description", "address", "phone", "payment_methods", "delivery_info", "hours", "faq", "tone",
}

// ClientSettingKeys returns a copy of the client-editable settings whitelist.
func ClientSettingKeys() []string { return append([]string(nil), clientSettingKeys...) }

// IsClientSettingKey reports whether key is on the client settings whitelist.
func IsClientSettingKey(key string) bool {
	for _, k := range clientSettingKeys {
		if k == key {
			return true
		}
	}
	return false
}

// DefaultBusiness returns an empty closed business profile with default tone and closed days.
func DefaultBusiness() Business {
	closed := DayHours{Closed: true}
	return Business{
		Hours: WeekHours{
			Monday: closed, Tuesday: closed, Wednesday: closed, Thursday: closed,
			Friday: closed, Saturday: closed, Sunday: closed,
		},
		FAQ:  []FAQItem{},
		Tone: "formal",
	}
}

// ParseBusiness decodes and strictly validates a business.json payload.
func ParseBusiness(data []byte) (Business, error) {
	var b Business
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&b); err != nil {
		return Business{}, fmt.Errorf("business: invalid JSON: %w", err)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return Business{}, errors.New("business: body must contain one JSON object")
	}
	if err := b.Validate(); err != nil {
		return Business{}, err
	}
	return b, nil
}

// Validate normalizes and validates all fields of b.
func (b *Business) Validate() error {
	var err error
	if b.Name, err = cleanText("name", b.Name, 1, MaxBusinessName, false); err != nil {
		return err
	}
	if b.Description, err = cleanText("description", b.Description, 0, MaxBusinessDescription, true); err != nil {
		return err
	}
	if b.Address, err = cleanText("address", b.Address, 0, MaxBusinessAddress, false); err != nil {
		return err
	}
	if b.Phone, err = cleanText("phone", b.Phone, 0, MaxBusinessPhone, false); err != nil {
		return err
	}
	if b.PaymentMethods, err = cleanText("payment_methods", b.PaymentMethods, 0, MaxBusinessPayment, false); err != nil {
		return err
	}
	if b.DeliveryInfo, err = cleanText("delivery_info", b.DeliveryInfo, 0, MaxBusinessDelivery, true); err != nil {
		return err
	}
	for _, day := range []struct {
		name string
		d    *DayHours
	}{
		{"monday", &b.Hours.Monday},
		{"tuesday", &b.Hours.Tuesday},
		{"wednesday", &b.Hours.Wednesday},
		{"thursday", &b.Hours.Thursday},
		{"friday", &b.Hours.Friday},
		{"saturday", &b.Hours.Saturday},
		{"sunday", &b.Hours.Sunday},
	} {
		if err := validateDayHours(day.name, day.d); err != nil {
			return err
		}
	}
	if len(b.FAQ) > MaxFAQItems {
		return fmt.Errorf("business: faq cannot exceed %d items", MaxFAQItems)
	}
	if b.FAQ == nil {
		b.FAQ = []FAQItem{}
	}
	for i := range b.FAQ {
		q, err := cleanText(fmt.Sprintf("faq[%d].question", i), b.FAQ[i].Question, 1, MaxFAQQuestion, false)
		if err != nil {
			return err
		}
		a, err := cleanText(fmt.Sprintf("faq[%d].answer", i), b.FAQ[i].Answer, 1, MaxFAQAnswer, true)
		if err != nil {
			return err
		}
		b.FAQ[i] = FAQItem{Question: q, Answer: a}
	}
	b.Tone = strings.TrimSpace(b.Tone)
	if _, ok := ToneText(b.Tone); !ok {
		return errors.New("business: tone must be formal, cercano or breve")
	}
	return nil
}

func cleanText(field, s string, minLen, maxLen int, multiline bool) (string, error) {
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("business: %s must be valid UTF-8", field)
	}
	if multiline {
		s = strings.ReplaceAll(s, "\r\n", "\n")
	}
	s = strings.TrimSpace(s)
	for _, r := range s {
		if r == 0x7f || (r < 0x20 && (!multiline || r != '\n')) {
			return "", fmt.Errorf("business: %s contains invalid control characters", field)
		}
		if isHostileRune(r) {
			return "", fmt.Errorf("business: %s contains forbidden Unicode control or direction characters", field)
		}
	}
	n := utf8.RuneCountInString(s)
	if n < minLen {
		return "", fmt.Errorf("business: %s is required", field)
	}
	if n > maxLen {
		return "", fmt.Errorf("business: %s exceeds %d characters", field, maxLen)
	}
	return s, nil
}

func validateDayHours(name string, d *DayHours) error {
	d.Open = strings.TrimSpace(d.Open)
	d.Close = strings.TrimSpace(d.Close)
	if d.Closed {
		if d.Open != "" || d.Close != "" {
			return fmt.Errorf("business: hours.%s must not set open/close when closed", name)
		}
		return nil
	}
	if err := validClock(d.Open); err != nil {
		return fmt.Errorf("business: hours.%s.open: %w", name, err)
	}
	if err := validClock(d.Close); err != nil {
		return fmt.Errorf("business: hours.%s.close: %w", name, err)
	}
	// Close before open is an overnight range that ends the next day (see IsOpen).
	if d.Open == d.Close {
		return fmt.Errorf("business: hours.%s open must differ from close", name)
	}
	return nil
}

func validClock(v string) error {
	if len(v) != 5 || v[2] != ':' {
		return errors.New("must be HH:MM")
	}
	if _, err := time.Parse("15:04", v); err != nil {
		return errors.New("must be HH:MM")
	}
	return nil
}

// Markdown renders the business data, hours and FAQ into an untrusted knowledge
// document. Single-line fields are collapsed to one line and multi-line fields
// are prefixed and neutralized so client values cannot forge document structure.
func (b Business) Markdown() string {
	var out strings.Builder
	out.WriteString("# Información del negocio\n\n")
	out.WriteString("## Datos generales\n")
	fmt.Fprintf(&out, "- Nombre: %s\n", collapseSingleLine(b.Name))
	if b.Description != "" {
		fmt.Fprintf(&out, "- Descripción:\n%s\n", neutralizeMultiline(b.Description, "  > "))
	}
	if b.Address != "" {
		fmt.Fprintf(&out, "- Dirección: %s\n", collapseSingleLine(b.Address))
	}
	if b.Phone != "" {
		fmt.Fprintf(&out, "- Teléfono de contacto: %s\n", collapseSingleLine(b.Phone))
	}
	if b.PaymentMethods != "" {
		fmt.Fprintf(&out, "- Métodos de pago: %s\n", collapseSingleLine(b.PaymentMethods))
	}
	if b.DeliveryInfo != "" {
		fmt.Fprintf(&out, "- Domicilios y entregas:\n%s\n", neutralizeMultiline(b.DeliveryInfo, "  > "))
	}

	out.WriteString("\n## Horarios de atención\n")
	for _, day := range []struct {
		label string
		h     DayHours
	}{
		{"Lunes", b.Hours.Monday},
		{"Martes", b.Hours.Tuesday},
		{"Miércoles", b.Hours.Wednesday},
		{"Jueves", b.Hours.Thursday},
		{"Viernes", b.Hours.Friday},
		{"Sábado", b.Hours.Saturday},
		{"Domingo", b.Hours.Sunday},
	} {
		if day.h.Closed {
			fmt.Fprintf(&out, "- %s: Cerrado\n", day.label)
		} else {
			fmt.Fprintf(&out, "- %s: %s - %s\n", day.label, day.h.Open, day.h.Close)
		}
	}

	if len(b.FAQ) > 0 {
		out.WriteString("\n## Preguntas frecuentes\n")
		for _, item := range b.FAQ {
			fmt.Fprintf(&out, "\n### %s\n%s\n", collapseSingleLine(item.Question), neutralizeMultiline(item.Answer, "> "))
		}
	}
	return out.String()
}

func collapseSingleLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// neutralizeMultiline prefixes every line of a multi-line client value and
// escapes leading markdown block markers so values stay plain data.
func neutralizeMultiline(s, prefix string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	lines := strings.Split(s, "\n")
	for i, l := range lines {
		lines[i] = prefix + neutralizeLine(l)
	}
	return strings.Join(lines, "\n")
}

func neutralizeLine(l string) string {
	trimmed := strings.TrimLeft(l, " \t")
	if trimmed == "" {
		return l
	}
	pad := l[:len(l)-len(trimmed)]
	switch trimmed[0] {
	case '#', '<', '`', '~', '-', '=', '*', '+':
		return pad + `\` + trimmed
	}
	if i, ok := orderedListPrefixLen(trimmed); ok {
		return pad + trimmed[:i-1] + `\` + trimmed[i-1:]
	}
	return l
}

func orderedListPrefixLen(s string) (int, bool) {
	i := 0
	for i < len(s) && s[i] >= '0' && s[i] <= '9' {
		i++
	}
	if i == 0 || i >= len(s) {
		return 0, false
	}
	if (s[i] == '.' || s[i] == ')') && (i+1 == len(s) || s[i+1] == ' ' || s[i+1] == '\t') {
		return i + 1, true
	}
	return 0, false
}

// Business reads and validates agents/<id>/business.json through the tenant root.
func (h Home) Business(id core.TenantID) (Business, error) {
	b, err := h.ReadTenantFile(id, "business.json")
	if err != nil {
		return Business{}, err
	}
	return ParseBusiness(b)
}
