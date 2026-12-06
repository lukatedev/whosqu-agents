package safehttp

import (
	"errors"
	"testing"
	"time"

	"code.dny.dev/ssrf"
)

func TestSSRFDialer_P6_BlocksResolvedSpecialUseAddresses(t *testing.T) {
	client := NewClient(time.Second)
	defer client.CloseIdleConnections()
	for _, addr := range []string{
		"http://localhost/",
		"http://127.0.0.1/",
		"http://[::ffff:127.0.0.1]/",
		"http://169.254.169.254/",
		"http://100.64.1.2/",
		"http://192.168.1.3/",
	} {
		t.Run(addr, func(t *testing.T) {
			req, err := client.Get(addr)
			if req != nil {
				req.Body.Close()
			}
			if !errors.Is(err, ssrf.ErrProhibitedIP) {
				t.Fatalf("expected blocked IP, got %v", err)
			}
		})
	}
	if _, err := ValidateURL("https://user:pass@example.invalid"); err == nil {
		t.Fatal("accepted URL credentials")
	}
}
