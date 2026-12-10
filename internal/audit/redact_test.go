package audit

import (
	"strings"
	"testing"
)

// All credential-shaped values are synthetic and assembled at run time.
func TestRedact_Patterns(t *testing.T) {
	filler := strings.Repeat("a1B2", 10)
	upper := strings.ToUpper(filler)
	akid := "AK" + "IA" + "ABCDEFGHIJKLMNOP"
	pem := "-----BEGIN " + "PRIVATE KEY-----\n" + filler + "\n-----END " + "PRIVATE KEY-----"
	for _, secret := range []string{
		"AIza" + filler, "sk-" + filler, "sk_" + "live_" + filler, "123456789:" + filler, "Bearer " + filler,
		"https://x.test/v1?key=" + filler, "api_key: " + filler, `{"access_token":"` + filler + `"}`,
		"postgres://user:" + filler + "@host/db", "eyJ" + filler + "." + filler + "." + filler,
		"someone@example.test", "+573000000000", "+57 300 123 4567", akid,
		"gh" + "p_" + filler, "AGE-SECRET-" + "KEY-1" + upper, pem,
	} {
		got := Redact("failed: " + secret)
		for _, leak := range []string{filler, upper, "example.test", "573000000000", "300 123 4567", "ABCDEFGHIJKLMNOP"} {
			if strings.Contains(got, leak) {
				t.Errorf("%q -> %q leaks %q", secret, got, leak)
			}
		}
	}
	if got := Redact("provider status 503"); got != "provider status 503" {
		t.Error(got)
	}
}

func TestRedact_WhosquTokens(t *testing.T) {
	for _, token := range []string{"wsq_" + strings.Repeat("aB1_-", 4), "wsq_" + strings.Repeat("z", 16)} {
		if got := Redact(token); got != "[REDACTED]" {
			t.Errorf("token: %q", got)
		}
	}
	if got := Redact("wsq_short"); got != "wsq_short" {
		t.Errorf("short token: %q", got)
	}
}

func TestRedact_PEMAndOpenSSHPrivateKeys(t *testing.T) {
	for _, kind := range []string{"", "RSA ", "OPENSSH ", "ENCRYPTED "} {
		block := "-----BEGIN " + kind + "PRIVATE KEY-----\nsynthetic\nkey material\n-----END " + kind + "PRIVATE KEY-----"
		if got := Redact("before " + block + " after"); got != "before [REDACTED] after" {
			t.Errorf("%s: %q", kind, got)
		}
	}
}

func TestRedact_AgeSecretKey(t *testing.T) {
	secret := "AGE-SECRET-KEY-1" + strings.Repeat("A2", 20)
	if got := Redact(secret); got != "[REDACTED]" {
		t.Errorf("age key: %q", got)
	}
}

func TestRedact_BearerAndAPIKeyHeaders(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Authorization: Bearer short", "Authorization: Bearer [REDACTED]"},
		{"bearer short", "bearer [REDACTED]"},
		{"bEaReR short", "bEaReR [REDACTED]"},
		{"x-api-key: fake-value", "x-api-key: [REDACTED]"},
		{"apikey: fake-value", "apikey: [REDACTED]"},
		{`{"api_key": "fake-value"}`, `{"api_key": [REDACTED]"}`},
		{"sk-ant-" + strings.Repeat("a", 20), "[REDACTED]"},
	} {
		if got := Redact(tc.input); got != tc.want {
			t.Errorf("%q: got %q, want %q", tc.input, got, tc.want)
		}
	}
}

func TestRedactSecrets_KeepsEmailsAndPhones(t *testing.T) {
	input := "customer@example.test +57 300 000 0000 wsq_" + strings.Repeat("a", 16)
	want := "customer@example.test +57 300 000 0000 [REDACTED]"
	if got := RedactSecrets(input); got != want {
		t.Errorf("got %q, want %q", got, want)
	}
	if got := Redact(input); strings.Contains(got, "customer@example.test") || strings.Contains(got, "+57 300 000 0000") {
		t.Errorf("identifiers remain: %q", got)
	}
}

func TestRedactSecrets_Deterministic(t *testing.T) {
	input := "bearer fake-token and wsq_" + strings.Repeat("a", 16)
	want := RedactSecrets(input)
	for i := 0; i < 10; i++ {
		if got := RedactSecrets(input); got != want {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
}
