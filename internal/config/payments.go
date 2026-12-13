package config

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Limits of the payments block of agent.yaml.
const (
	maxPaymentMethods = 16
	maxTrustedSenders = 16
)

var (
	paymentMethodID = regexp.MustCompile(`^[a-z][a-z0-9_-]{0,31}$`)
	currencyCode    = regexp.MustCompile(`^[A-Z]{3}$`)
	// trustedSender is one exact, lowercase address. No display name, wildcard,
	// domain-only entry or whitespace: a sender is trusted only on an exact match.
	trustedSender = regexp.MustCompile(`^[a-z0-9][a-z0-9._%+-]{0,63}@[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
)

// PaymentMethod is one way the business accepts to be paid.
type PaymentMethod struct {
	ID           string
	Label        string
	Instructions string
}

// Payments is the validated payments block of agent.yaml. A nil *Payments means
// the agent does not take payments: the payment tools are not registered.
type Payments struct {
	Methods        []PaymentMethod
	TrustedSenders []string // exact lowercase addresses of the bank notifications
	Currency       string   // ISO 4217 alphabetic code, upper case
}

// Method returns the configured method with the given id.
func (p *Payments) Method(id string) (PaymentMethod, bool) {
	if p == nil {
		return PaymentMethod{}, false
	}
	for _, m := range p.Methods {
		if m.ID == id {
			return m, true
		}
	}
	return PaymentMethod{}, false
}

// TrustedSender reports whether an address is, exactly, a configured sender.
func (p *Payments) TrustedSender(addr string) bool {
	if p == nil || addr == "" {
		return false
	}
	for _, s := range p.TrustedSenders {
		if s == addr {
			return true
		}
	}
	return false
}

type paymentsFile struct {
	Methods        []paymentMethodFile `yaml:"methods"`
	TrustedSenders []string            `yaml:"trusted_senders"`
	Currency       string              `yaml:"currency"`
}

type paymentMethodFile struct {
	ID           string `yaml:"id"`
	Label        string `yaml:"label"`
	Instructions string `yaml:"instructions"`
}

func buildPayments(f *paymentsFile) (*Payments, error) {
	if f == nil {
		return nil, nil
	}
	if len(f.Methods) == 0 || len(f.Methods) > maxPaymentMethods {
		return nil, fmt.Errorf("methods: between 1 and %d required", maxPaymentMethods)
	}
	if !currencyCode.MatchString(f.Currency) {
		return nil, errors.New("currency: three upper-case letters required (for example COP)")
	}
	if len(f.TrustedSenders) > maxTrustedSenders {
		return nil, fmt.Errorf("trusted_senders: more than %d entries", maxTrustedSenders)
	}
	out := &Payments{Currency: f.Currency}
	seen := map[string]bool{}
	for _, m := range f.Methods {
		if !paymentMethodID.MatchString(m.ID) {
			return nil, fmt.Errorf("methods: invalid id %q", m.ID)
		}
		if seen[m.ID] {
			return nil, fmt.Errorf("methods: duplicate id %q", m.ID)
		}
		seen[m.ID] = true
		// YAML escapes (\u202E) are decoded after CheckText saw the raw file.
		if strings.TrimSpace(m.Label) == "" || len(m.Label) > 80 || CheckText(m.Label) != nil || strings.ContainsAny(m.Label, "\r\n\t") {
			return nil, fmt.Errorf("methods: %q needs a label of at most 80 bytes", m.ID)
		}
		if len(m.Instructions) > 600 || CheckText(m.Instructions) != nil {
			return nil, fmt.Errorf("methods: %q instructions longer than 600 bytes or with hostile characters", m.ID)
		}
		out.Methods = append(out.Methods, PaymentMethod{ID: m.ID, Label: m.Label, Instructions: m.Instructions})
	}
	dup := map[string]bool{}
	for _, s := range f.TrustedSenders {
		if !trustedSender.MatchString(s) || len(s) > 254 {
			return nil, fmt.Errorf("trusted_senders: %q is not an exact lower-case email address", s)
		}
		if dup[s] {
			return nil, fmt.Errorf("trusted_senders: duplicate %q", s)
		}
		dup[s] = true
		out.TrustedSenders = append(out.TrustedSenders, s)
	}
	return out, nil
}
