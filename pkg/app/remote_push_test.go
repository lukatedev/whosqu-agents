package app

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/push"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func freeAddr(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	return ln.Addr().String()
}

// writeTLS writes a self-signed certificate for admin.example and returns the
// cert file, key file and a pool that trusts it.
func writeTLS(t *testing.T, dir string) (certFile, keyFile string, pool *x509.CertPool) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{
		SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "admin.example"}, DNSNames: []string{"admin.example"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true, IsCA: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certFile, keyFile = filepath.Join(dir, "server.pem"), filepath.Join(dir, "server-key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	cert, _ := x509.ParseCertificate(der)
	pool = x509.NewCertPool()
	pool.AddCert(cert)
	return certFile, keyFile, pool
}

type fakeNotifier struct {
	mu   sync.Mutex
	got  []delivery
	ch   chan delivery
	fail error
}

type delivery struct {
	Target push.Target
	Event  push.Event
}

func (f *fakeNotifier) Notify(_ context.Context, tg push.Target, ev push.Event) error {
	d := delivery{tg, ev}
	f.mu.Lock()
	f.got = append(f.got, d)
	fail := f.fail
	f.mu.Unlock()
	select {
	case f.ch <- d:
	default:
	}
	return fail
}

func (f *fakeNotifier) next(t *testing.T) delivery {
	t.Helper()
	select {
	case d := <-f.ch:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("no push delivery")
		return delivery{}
	}
}

func (f *fakeNotifier) none(t *testing.T) {
	t.Helper()
	select {
	case d := <-f.ch:
		t.Fatalf("unexpected push to %s kind %s", d.Target.DeviceID, d.Event.Kind)
	case <-time.After(300 * time.Millisecond):
	}
}

type appEnv struct {
	inst   *Instance
	home   config.Home
	base   string
	client *http.Client
	notif  *fakeNotifier
	cancel context.CancelFunc
	done   chan error
	ds     *devices.Store
}

func leakCount() int {
	runtime.GC()
	p := pprof.Lookup("goroutineleak")
	if p == nil {
		return 0
	}
	return p.Count()
}

func startApp(t *testing.T, mutate func(cfg *string)) *appEnv {
	t.Helper()
	tmp := t.TempDir()
	home := config.Home(filepath.Join(tmp, "home"))
	keyFile := filepath.Join(tmp, "master.key")
	if err := secrets.GenerateMasterKeyFile(keyFile); err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"shop", "other"} {
		if err := home.InitTenant(core.TenantID(id), "customer"); err != nil {
			t.Fatal(err)
		}
		dir, _ := home.TenantDir(core.TenantID(id))
		if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	certFile, keyPEM, pool := writeTLS(t, tmp)
	addr := freeAddr(t)
	cfg := "admin:\n  remote:\n    enabled: true\n    mode: tls\n    listen: \"" + addr + "\"\n    allowed_hosts: [admin.example]\n    tls:\n      cert_file: " + certFile + "\n      key_file: " + keyPEM + "\n"
	if mutate != nil {
		mutate(&cfg)
	}
	if err := os.WriteFile(filepath.Join(string(home), "engine.yaml"), []byte(cfg), 0o600); err != nil {
		t.Fatal(err)
	}
	notif := &fakeNotifier{ch: make(chan delivery, 16)}
	inst, err := New(WithHome(home), WithMasterKeyPath(keyFile), WithPanelAddr("off"),
		WithPushRegistry(push.Registry{push.KindWebhook: notif, push.KindNtfy: notif, push.KindUnifiedPush: notif}),
	).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	env := &appEnv{inst: inst, home: home, notif: notif, cancel: cancel, done: make(chan error, 1)}
	env.ds, err = devices.New(inst.Store().Engine(), devices.Options{})
	if err != nil {
		t.Fatal(err)
	}
	go func() { env.done <- inst.Run(ctx) }()
	tr := &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: pool, ServerName: "admin.example", MinVersion: tls.VersionTLS13},
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
		ForceAttemptHTTP2: true,
	}
	env.client = &http.Client{Transport: tr}
	env.base = "https://admin.example:" + strings.Split(addr, ":")[1]
	t.Cleanup(func() { cancel(); tr.CloseIdleConnections() })
	for range 200 {
		resp, err := env.client.Get(env.base + "/v1/devices")
		if err == nil {
			_ = resp.Body.Close()
			return env
		}
		select {
		case runErr := <-env.done:
			t.Fatalf("Run ended early: %v", runErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	t.Fatal("remote listener never came up")
	return nil
}

func (e *appEnv) stop(t *testing.T) {
	t.Helper()
	e.cancel()
	select {
	case err := <-e.done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not stop")
	}
}

func (e *appEnv) do(t *testing.T, method, path, tok string, body any) (int, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	}
	req, _ := http.NewRequestWithContext(t.Context(), method, e.base+path, rd)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := e.client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, raw
}

// pairAndLogin runs the whole HTTP bootstrap and returns the device id and token.
func (e *appEnv) pairAndLogin(t *testing.T, role devices.Role, tenant string, scopes ...string) (string, string) {
	t.Helper()
	code, err := e.ds.CreateCode(t.Context(), role, tenant, scopes)
	if err != nil {
		t.Fatal(err)
	}
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	enc := base64.RawURLEncoding.EncodeToString
	norm := strings.ReplaceAll(code, "-", "")
	sig := ed25519.Sign(priv, []byte("whosqu-device-pair-v1\n"+norm+"\n"+enc(pub)))
	status, raw := e.do(t, http.MethodPost, "/v1/devices/pair", "", map[string]string{"code": code, "name": "phone", "public_key": enc(pub), "signature": enc(sig)})
	if status != http.StatusOK {
		t.Fatalf("pair: %d %s", status, raw)
	}
	var dev struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal(raw, &dev)
	_, raw = e.do(t, http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": dev.ID})
	var ch struct {
		Nonce string `json:"nonce"`
	}
	_ = json.Unmarshal(raw, &ch)
	sig = ed25519.Sign(priv, []byte("whosqu-device-token-v1\n"+dev.ID+"\n"+ch.Nonce))
	status, raw = e.do(t, http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": dev.ID, "nonce": ch.Nonce, "signature": enc(sig)})
	var tk struct {
		Token string `json:"token"`
	}
	_ = json.Unmarshal(raw, &tk)
	if status != http.StatusOK || tk.Token == "" {
		t.Fatalf("token: %d %s", status, raw)
	}
	return dev.ID, tk.Token
}

func TestApp_RemoteListenerServesDeviceFlowPushAndStopsCleanly(t *testing.T) {
	baseLeaks := leakCount()
	env := startApp(t, nil)
	studioID, studioTok := env.pairAndLogin(t, devices.RoleStudio, "", "events", "read", "push")
	clientID, clientTok := env.pairAndLogin(t, devices.RoleClient, "shop", "events", "read", "push")
	otherID, otherTok := env.pairAndLogin(t, devices.RoleClient, "other", "events", "read", "push")

	// The device stream arrives over TLS 1.3 / h2.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, env.base+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+clientTok)
	resp, err := env.client.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK || resp.ProtoMajor != 2 || resp.TLS.Version != tls.VersionTLS13 {
		t.Fatalf("stream: %v %v", resp, err)
	}
	defer resp.Body.Close()
	br := bufio.NewReader(resp.Body)

	// Register push: webhook for the client (secret returned once), ntfy for studio and other.
	status, raw := env.do(t, http.MethodPost, "/v1/devices/"+clientID+"/push", clientTok, map[string]string{"kind": "webhook", "endpoint": "https://hooks.example/p1"})
	if status != http.StatusOK {
		t.Fatalf("webhook registration: %d %s", status, raw)
	}
	var reg struct {
		Secret string `json:"secret"`
	}
	_ = json.Unmarshal(raw, &reg)
	if len(reg.Secret) != 64 {
		t.Fatalf("secret %q", reg.Secret)
	}
	for id, tok := range map[string]string{studioID: studioTok, otherID: otherTok} {
		if status, raw := env.do(t, http.MethodPost, "/v1/devices/"+id+"/push", tok, map[string]string{"kind": "ntfy", "endpoint": "https://ntfy.example/" + id}); status != http.StatusOK {
			t.Fatalf("ntfy registration: %d %s", status, raw)
		}
	}
	// A device without the push scope that somehow has a row is skipped.
	noPushID, _ := env.pairAndLogin(t, devices.RoleClient, "shop", "events", "read")
	if _, err := env.ds.SetPush(t.Context(), noPushID, devices.PushNtfy, "https://ntfy.example/nopush"); err != nil {
		t.Fatal(err)
	}

	env.inst.Engine().Events().Publish(bus.Event{Kind: bus.ApprovalPending, Identity: core.Identity{Tenant: "shop"}, Ref: "ap1", Conversation: "secret-chat"})
	got := map[string]delivery{}
	for range 2 {
		d := env.notif.next(t)
		got[d.Target.DeviceID] = d
	}
	env.notif.none(t)
	if _, ok := got[otherID]; ok {
		t.Fatal("push crossed tenants")
	}
	if _, ok := got[noPushID]; ok {
		t.Fatal("push went to a device without the push scope")
	}
	cd, sd := got[clientID], got[studioID]
	if cd.Target.Kind != "webhook" || hex.EncodeToString(cd.Target.Secret) != reg.Secret {
		t.Fatalf("webhook target secret mismatch: %+v", cd.Target)
	}
	if sd.Target.Kind != "ntfy" || len(sd.Target.Secret) != 0 {
		t.Fatalf("ntfy target: %+v", sd.Target)
	}
	if cd.Event.Kind != bus.ApprovalPending || cd.Event.Agent != "shop" || cd.Event.ID == "" || cd.Event.ID == "ap1" {
		t.Fatalf("event %+v", cd.Event)
	}
	if b, _ := json.Marshal(cd.Event); strings.Contains(string(b), "secret-chat") || strings.Contains(string(b), "ap1") {
		t.Fatalf("push event leaks content: %s", b)
	}
	// The same event reached the SSE stream too.
	line, _ := br.ReadString('\n')
	for !strings.HasPrefix(line, "event: ") {
		if line, err = br.ReadString('\n'); err != nil {
			t.Fatal(err)
		}
	}
	if !strings.Contains(line, bus.ApprovalPending) {
		t.Fatalf("stream line %q", line)
	}

	// 410 from the push service removes the registration.
	env.notif.mu.Lock()
	env.notif.fail = &push.HTTPError{Host: "hooks.example", Status: 410}
	env.notif.mu.Unlock()
	env.inst.Engine().Events().Publish(bus.Event{Kind: bus.HandoffStarted, Identity: core.Identity{Tenant: "shop"}})
	env.notif.next(t)
	env.notif.next(t)
	deadline := time.Now().Add(3 * time.Second)
	for {
		if _, err := env.ds.GetPush(t.Context(), clientID); errors.Is(err, devices.ErrNotFound) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("gone push row not deleted")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The webhook master key lives in the operator vault, not in the engine DB or logs.
	refs, err := env.inst.Vaults().OperatorRefs(t.Context())
	if err != nil || !contains(refs, pushMasterRef) {
		t.Fatalf("operator refs %v %v", refs, err)
	}

	// Stopping ends the open stream first and leaves no goroutines behind.
	start := time.Now()
	env.stop(t)
	if d := time.Since(start); d > 4*time.Second {
		t.Fatalf("shutdown with an open remote stream took %v", d)
	}
	env.client.CloseIdleConnections()
	deadline = time.Now().Add(3 * time.Second)
	for leakCount() > baseLeaks && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := leakCount(); n > baseLeaks {
		t.Fatalf("goroutine leaks %d > baseline %d", n, baseLeaks)
	}
	// Publishing after stop never blocks the engine.
	finished := make(chan struct{})
	go func() {
		for range 1000 {
			env.inst.Engine().Events().Publish(bus.Event{Kind: bus.ApprovalPending, Identity: core.Identity{Tenant: "shop"}})
		}
		close(finished)
	}()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("publish blocked after stop")
	}
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}

func TestApp_StaticTokensRefusedOnRemoteUnlessConfigured(t *testing.T) {
	for _, allow := range []bool{false, true} {
		env := startApp(t, func(cfg *string) {
			if allow {
				*cfg += "    allow_static_tokens: true\n"
			}
		})
		_, tok, err := admin.CreateToken(t.Context(), env.inst.Store().Engine(), "ops", admin.RoleStudio)
		if err != nil {
			t.Fatal(err)
		}
		status, _ := env.do(t, http.MethodGet, "/v1/devices", tok, nil)
		want := http.StatusUnauthorized
		if allow {
			want = http.StatusOK
		}
		if status != want {
			t.Fatalf("allow_static_tokens=%t: static token status %d, want %d", allow, status, want)
		}
		env.stop(t)
	}
}

func TestApp_DefaultConfigOpensNoRemoteListenerAndBadConfigFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	home := config.Home(filepath.Join(tmp, "home"))
	inst, err := New(WithHome(home), WithOffline(true), WithAdminAddr("off"), WithPanelAddr("off")).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if inst.remote.Enabled {
		t.Fatal("remote listener enabled without engine.yaml")
	}
	_ = inst.Close()

	for name, yml := range map[string]string{
		"unknown field":        "admin:\n  remote:\n    enabled: false\n    bogus: 1\n",
		"enabled without host": "admin:\n  remote:\n    enabled: true\n    mode: vpn\n    listen: \"100.64.0.1:8443\"\n",
		"bad mode":             "admin:\n  remote:\n    enabled: true\n    mode: plain\n    listen: \"100.64.0.1:8443\"\n    allowed_hosts: [a.example]\n",
	} {
		h := config.Home(filepath.Join(t.TempDir(), "home"))
		if err := h.Init(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(string(h), "engine.yaml"), []byte(yml), 0o600); err != nil {
			t.Fatal(err)
		}
		if i, err := New(WithHome(h), WithOffline(true)).Build(t.Context()); err == nil {
			_ = i.Close()
			t.Errorf("%s: Build accepted an invalid engine.yaml", name)
		}
	}
}
