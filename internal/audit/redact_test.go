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
