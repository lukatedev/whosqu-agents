package panel

import (
	"net/http"
	"os"
	"testing"
	"time"
)

// TestPanelDemoServer serves the panel over the synthetic stub Admin API so a
// screenshotter can capture the screens. It is skipped unless
// WHOSQU_PANEL_DEMO=127.0.0.1:PORT is set, and then runs until the process is
// killed (use -timeout 0). Sign in at /panel/login with one of the fixture
// tokens: demo-studio (unscoped studio), demo-client-hosted (client on a
// studio_hosted plan) or demo-client-byok (client managing its own keys).
func TestPanelDemoServer(t *testing.T) {
	addr := os.Getenv("WHOSQU_PANEL_DEMO")
	if addr == "" {
		t.Skip("set WHOSQU_PANEL_DEMO=127.0.0.1:PORT to serve the panel with synthetic data")
	}
	stub := newStubAdmin()
	stub.pair["main"] = "pending" // ?pair=main shows a QR; ?pair=backup shows an expired code
	p, err := New(Options{AdminHandler: stub})
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Addr: addr, Handler: p, ReadHeaderTimeout: 10 * time.Second}
	t.Logf("panel demo on http://%s/panel/login (tokens: demo-studio, demo-client-hosted, demo-client-byok)", addr)
	if err := srv.ListenAndServe(); err != nil {
		t.Fatal(err)
	}
}
