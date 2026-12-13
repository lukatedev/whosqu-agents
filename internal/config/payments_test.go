package config_test

import (
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

const paymentsAgentHead = "name: Shop\nprofiles:\n  customer:\n    kind: customer\n"

func parseWith(t *testing.T, block string) (config.Agent, error) {
	t.Helper()
	return config.ParseAgent("shop", []byte(paymentsAgentHead+block))
}

func TestPAY08_PaymentsConfigAcceptsAValidBlock(t *testing.T) {
	a, err := parseWith(t, `payments:
  currency: COP
  methods:
    - id: nequi
      label: Nequi
      instructions: Pay to 300 000 0000 and send the screenshot.
    - id: bancolombia
      label: Bancolombia transfer
  trusted_senders:
    - alertas@bank.example.test
`)
	if err != nil {
		t.Fatal(err)
	}
	p := a.Payments
	if p == nil || p.Currency != "COP" || len(p.Methods) != 2 || !p.TrustedSender("alertas@bank.example.test") {
		t.Fatalf("unexpected payments: %+v", p)
	}
	if _, ok := p.Method("nequi"); !ok {
		t.Fatal("method lookup failed")
	}
	if p.TrustedSender("Alertas@bank.example.test") || p.TrustedSender("alertas@bank.example.test.evil.test") || p.TrustedSender("") {
		t.Fatal("trusted sender match is not exact")
	}
}

func TestPAY08_AbsentPaymentsBlockMeansNoPayments(t *testing.T) {
	a, err := parseWith(t, "")
	if err != nil || a.Payments != nil {
		t.Fatalf("payments=%+v err=%v", a.Payments, err)
	}
}

func TestPAY08_PaymentsConfigFailsClosed(t *testing.T) {
	ok := "  currency: COP\n  methods:\n    - id: nequi\n      label: Nequi\n"
	for name, block := range map[string]string{
		"unknown key":          "payments:\n" + ok + "  autoconfirm: true\n",
		"unknown method key":   "payments:\n  currency: COP\n  methods:\n    - id: nequi\n      label: N\n      auto: yes\n",
		"empty block":          "payments: {}\n",
		"no methods":           "payments:\n  currency: COP\n  methods: []\n",
		"missing currency":     "payments:\n  methods:\n    - id: nequi\n      label: N\n",
		"lower-case currency":  "payments:\n  currency: cop\n  methods:\n    - id: nequi\n      label: N\n",
		"bad method id":        "payments:\n  currency: COP\n  methods:\n    - id: Nequi!\n      label: N\n",
		"duplicate method":     "payments:\n  currency: COP\n  methods:\n    - id: a\n      label: N\n    - id: a\n      label: M\n",
		"missing label":        "payments:\n  currency: COP\n  methods:\n    - id: nequi\n",
		"upper-case sender":    "payments:\n" + ok + "  trusted_senders: [Alertas@bank.example.test]\n",
		"wildcard sender":      "payments:\n" + ok + "  trusted_senders: ['*@bank.example.test']\n",
		"domain only sender":   "payments:\n" + ok + "  trusted_senders: [bank.example.test]\n",
		"display name sender":  "payments:\n" + ok + "  trusted_senders: ['Bank <a@bank.example.test>']\n",
		"duplicate sender":     "payments:\n" + ok + "  trusted_senders: [a@bank.example.test, a@bank.example.test]\n",
		"senders not a list":   "payments:\n" + ok + "  trusted_senders: a@bank.example.test\n",
		"too many senders":     "payments:\n" + ok + "  trusted_senders: [" + strings.TrimSuffix(strings.Repeat("a@b.test, ", 17), ", ") + "]\n",
		"hostile instructions": "payments:\n  currency: COP\n  methods:\n    - id: nequi\n      label: N\n      instructions: \"a\\u202Eb\"\n",
	} {
		if _, err := parseWith(t, block); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}
