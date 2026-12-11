package admin

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/events"
)

// remoteServer serves RemoteHandler over a real TLS 1.3 listener and returns a
// client pinned to its certificate that dials it for host example.com.
func (e *devEnv) remoteServer(t *testing.T, allowStatic, h2 bool) (base string, client *http.Client) {
	t.Helper()
	ts := httptest.NewUnstartedServer(e.s.RemoteHandler(HostAllowlist([]string{"example.com"}), allowStatic))
	ts.EnableHTTP2 = true
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS13}
	ts.StartTLS()
	t.Cleanup(ts.Close)
	pool := x509.NewCertPool()
	pool.AddCert(ts.Certificate())
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "example.com", MinVersion: tls.VersionTLS13},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, ts.Listener.Addr().String())
		},
		ForceAttemptHTTP2: h2,
	}
	if !h2 {
		tr.TLSClientConfig.NextProtos = []string{"http/1.1"}
		tr.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	}
	t.Cleanup(tr.CloseIdleConnections)
	_, port, _ := net.SplitHostPort(ts.Listener.Addr().String())
	return "https://example.com:" + port, &http.Client{Transport: tr}
}

func doJSON(t *testing.T, c *http.Client, method, url, tok string, body any) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, url, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp, raw
}

func TestRemote_PairChallengeTokenAndEventsOverTLS13(t *testing.T) {
	for _, tc := range []struct {
		name  string
		h2    bool
		major int
	}{{"http1.1", false, 1}, {"h2", true, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			e := newDevEnvWith(t, events.Options{}, 20*time.Millisecond, func(o *Options) {
				o.PairLimiter = devices.NewAttemptLimiter(1000, 1000, time.Minute, 16, nil)
			})
			base, hc := e.remoteServer(t, false, tc.h2)
			e.hc = hc

			code, priv := e.newCodeAndKey(t, devices.RoleClient, "own")
			resp, raw := doJSON(t, hc, http.MethodPost, base+"/v1/devices/pair", "", e.pairBody(code, priv))
			if resp.StatusCode != http.StatusOK || resp.ProtoMajor != tc.major || resp.TLS == nil || resp.TLS.Version != tls.VersionTLS13 {
				t.Fatalf("pair: %d proto %d tls %v: %s", resp.StatusCode, resp.ProtoMajor, resp.TLS, raw)
			}
			var dev struct {
				ID string `json:"id"`
			}
			_ = json.Unmarshal(raw, &dev)

			_, raw = doJSON(t, hc, http.MethodPost, base+"/v1/devices/token", "", map[string]string{"device_id": dev.ID})
			var ch struct {
				Nonce string `json:"nonce"`
			}
			_ = json.Unmarshal(raw, &ch)
			resp, raw = doJSON(t, hc, http.MethodPost, base+"/v1/devices/token", "", map[string]string{
				"device_id": dev.ID, "nonce": ch.Nonce, "signature": b64(tokenSig(priv, dev.ID, ch.Nonce))})
			var tk struct {
				Token string `json:"token"`
			}
			_ = json.Unmarshal(raw, &tk)
			if resp.StatusCode != http.StatusOK || !strings.HasPrefix(tk.Token, "wsd_") {
				t.Fatalf("token: %d %s", resp.StatusCode, raw)
			}

			e.toks["dev"] = tk.Token
			st := e.open(t, base, "dev", "", "")
			if st.resp.ProtoMajor != tc.major {
				t.Fatalf("stream proto %d", st.resp.ProtoMajor)
			}
			e.pub("foreign", bus.AgentStatus, "no")
			e.pub("own", bus.AgentStatus, "paused")
			if f := st.wait(t, 2*time.Second); f.Event != bus.AgentStatus || decode(t, f)["agent"] != "own" {
				t.Fatalf("frame %+v", f)
			}

			// Expiry ends the stream; so does revocation of a fresh login.
			e.advance(devices.TokenTTL + time.Second)
			st.ended(t, 3*time.Second)
			d2 := &testDevice{ID: dev.ID, priv: priv}
			e.toks["dev2"] = e.login(t, d2)
			st2 := e.open(t, base, "dev2", "", "")
			if err := e.ds.Revoke(t.Context(), dev.ID); err != nil {
				t.Fatal(err)
			}
			st2.ended(t, 3*time.Second)
			if resp, _ := doJSON(t, hc, http.MethodGet, base+"/v1/devices", e.toks["dev2"], nil); resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("revoked device: %d", resp.StatusCode)
			}
		})
	}
}

func TestRemote_StaticTokensRefusedUnlessAllowedAndHostAllowlistEnforced(t *testing.T) {
	e := newDevEnv(t)
	d := e.device(t, devices.RoleStudio, "")
	base, hc := e.remoteServer(t, false, true)

	resp, bad := doJSON(t, hc, http.MethodGet, base+"/v1/devices", "wsq_"+strings.Repeat("0", 64), nil)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("bogus static token: %d", resp.StatusCode)
	}
	resp, valid := doJSON(t, hc, http.MethodGet, base+"/v1/devices", e.toks["studio"], nil)
	if resp.StatusCode != http.StatusUnauthorized || !bytes.Equal(bad, valid) {
		t.Fatalf("valid static token must look exactly like a bogus one: %d %q vs %q", resp.StatusCode, valid, bad)
	}
	if resp, _ := doJSON(t, hc, http.MethodGet, base+"/v1/devices", d.tok, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("device token: %d", resp.StatusCode)
	}

	allowBase, allowClient := e.remoteServer(t, true, true)
	if resp, _ := doJSON(t, allowClient, http.MethodGet, allowBase+"/v1/devices", e.toks["studio"], nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("allow_static_tokens: %d", resp.StatusCode)
	}

	// Host allowlist: loopback names and strangers are refused before auth.
	h := e.s.RemoteHandler(HostAllowlist([]string{"example.com", "127.0.0.1"}), true)
	for host, want := range map[string]int{
		"example.com": http.StatusOK, "example.com:8443": http.StatusOK, "EXAMPLE.com": http.StatusOK,
		"evil.example": http.StatusForbidden, "localhost": http.StatusForbidden, "localhost:8080": http.StatusForbidden,
		"127.0.0.1:8080": http.StatusForbidden, "[::1]": http.StatusForbidden, "": http.StatusForbidden,
	} {
		r := httptest.NewRequest(http.MethodGet, "/v1/devices", nil)
		r.Host = host
		r.Header.Set("Authorization", "Bearer "+d.tok)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != want {
			t.Errorf("Host %q: %d, want %d", host, w.Code, want)
		}
	}
	// A nil allowlist never serves.
	r := httptest.NewRequest(http.MethodGet, "/v1/devices", nil)
	r.Host = "example.com"
	w := httptest.NewRecorder()
	e.s.RemoteHandler(nil, true).ServeHTTP(w, r)
	if w.Code != http.StatusForbidden {
		t.Fatalf("nil allowlist: %d", w.Code)
	}
}

func TestRemote_PanelSessionPathIsImpossibleAndLoopbackHandlerKeepsItsRules(t *testing.T) {
	e := newDevEnv(t)
	allow := HostAllowlist([]string{"example.com"})
	r := InProcessSessionRequest(httptest.NewRequest(http.MethodGet, "/v1/devices", nil), e.ids["studio"])
	r.Host = "example.com"
	w := httptest.NewRecorder()
	e.s.RemoteHandler(allow, true).ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("panel session via remote: %d", w.Code)
	}
	// The same request on the loopback handler still authenticates by id.
	r = InProcessSessionRequest(httptest.NewRequest(http.MethodGet, "http://localhost/v1/devices", nil), e.ids["studio"])
	w = httptest.NewRecorder()
	e.s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("loopback session: %d", w.Code)
	}
	// Loopback handler: static tokens and device tokens both work, foreign Host refused.
	d := e.device(t, devices.RoleClient, "own")
	if w := e.call(http.MethodGet, "/v1/devices", e.toks["studio"], nil); w.Code != http.StatusOK {
		t.Fatalf("static on loopback: %d", w.Code)
	}
	if w := e.call(http.MethodGet, "/v1/devices", d.tok, nil); w.Code != http.StatusOK {
		t.Fatalf("device on loopback: %d", w.Code)
	}
}
