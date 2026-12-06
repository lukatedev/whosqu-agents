package webrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const tenant core.TenantID = "tenant-a"

func testDeps(t *testing.T) (channels.Deps, *extfake.TenantSecretResolver) {
	t.Helper()
	res := extfake.NewTenantSecretResolver()
	res.SetTenantSecret(tenant, "relay_token", "test-only")
	return channels.Deps{Secrets: res, Outbound: channels.OutboundGuard{Root: t.TempDir(), Key: bytes.Repeat([]byte{1}, 32), Tenant: tenant}}, res
}

func cfg(endpoint string) ext.ChannelConfig {
	return ext.ChannelConfig{Name: "webrelay", Account: "studio", Tenant: tenant, Options: map[string]any{
		"url": endpoint, "poll_timeout": "1s", "secrets": map[string]any{"token": "relay_token"}}}
}

func build(t *testing.T, endpoint string) (*Channel, channels.Deps) {
	t.Helper()
	deps, _ := testDeps(t)
	ch, err := New(context.Background(), cfg(endpoint), deps)
	if err != nil {
		t.Fatal(err)
	}
	return ch, deps
}

func TestPollDurableAcknowledgmentAndCancellation(t *testing.T) {
	id := strings.Repeat("a", 64)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var polls, deliveries atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-only" {
			t.Error("missing auth")
		}
		if polls.Add(1) == 1 {
			json.NewEncoder(w).Encode(map[string]any{"messages": []incoming{{Tenant: string(tenant), ID: "message-1", Conversation: id, Text: "Hola", TS: 123456789, Name: "Ana"}}})
			return
		}
		if r.URL.Query().Get("ack") != "message-1" {
			t.Error("missing durable acknowledgment")
		}
		cancel()
		json.NewEncoder(w).Encode(map[string]any{"messages": []incoming{}})
	}))
	defer server.Close()
	c, _ := build(t, server.URL)
	err := c.Run(ctx, func(_ context.Context, m core.InboundMessage) error {
		if m.SenderID != "web:"+id || m.ChatID != id || m.Channel != "webrelay" || m.SenderName != "Ana" || m.SentAt.UnixMilli() != 123456789 {
			t.Errorf("bad mapping: %+v", m)
		}
		if deliveries.Add(1) == 1 {
			return errors.New("retry persistence")
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || deliveries.Load() != 2 {
		t.Fatalf("err=%v deliveries=%d", err, deliveries.Load())
	}
}

func TestReplyFilesAndPermanentFailure(t *testing.T) {
	var received struct {
		Tenant       string `json:"tenant"`
		Conversation string `json:"conversation_id"`
		ID           string `json:"id"`
		Text         string `json:"text"`
		Attachments  []file `json:"attachments"`
	}
	status := 200
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/relay/reply" || r.Method != "POST" {
			t.Error("wrong request")
		}
		json.NewDecoder(r.Body).Decode(&received)
		w.WriteHeader(status)
		json.NewEncoder(w).Encode(map[string]string{"id": "out-1"})
	}))
	defer server.Close()
	c, deps := build(t, server.URL)
	path := filepath.Join(deps.Outbound.Root, "sample.pdf")
	os.WriteFile(path, []byte("%PDF-1.4\nexample"), 0600)
	att := core.Attachment{Path: path, MIME: "application/pdf", Name: "sample.pdf", Caption: "Pie de foto"}
	att.HandleToken, _ = deps.Outbound.Sign(att)
	msg := core.OutboundMessage{TenantID: tenant, ChatID: strings.Repeat("b", 64), IdempotencyKey: "out-1", Text: "Documento", Attachments: []core.Attachment{att}}
	id, err := c.Send(context.Background(), msg)
	if err != nil || id != "out-1" || received.Text != msg.Text || string(received.Attachments[0].Data) != "%PDF-1.4\nexample" {
		t.Fatalf("reply %s %v %+v", id, err, received)
	}
	if received.Attachments[0].Caption != "Pie de foto" || received.Tenant != string(tenant) {
		t.Fatalf("caption or tenant not sent: %+v", received)
	}
	status = 401
	if _, err = c.Send(context.Background(), msg); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected permanent: %v", err)
	}
	os.WriteFile(path, append([]byte("%PDF-1.4\n"), make([]byte, maxFiles)...), 0600)
	att.HandleToken, _ = deps.Outbound.Sign(att)
	msg.Attachments = []core.Attachment{att}
	if _, err = c.Send(context.Background(), msg); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected size refusal: %v", err)
	}
}

func TestConfigurationAndBackoff(t *testing.T) {
	deps, _ := testDeps(t)
	for _, endpoint := range []string{"http://example.com", "https://example.com?x=1", ""} {
		if _, err := New(context.Background(), cfg(endpoint), deps); err == nil {
			t.Fatal("accepted invalid endpoint", endpoint)
		}
	}
	bad := cfg("https://example.com")
	bad.Options["poll_timeout"] = "31s"
	if _, err := New(context.Background(), bad, deps); err == nil {
		t.Fatal("accepted invalid poll_timeout")
	}
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1); w.WriteHeader(503) }))
	defer server.Close()
	c, _ := build(t, server.URL)
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	c.Run(ctx, func(context.Context, core.InboundMessage) error { return nil })
	if calls.Load() != 1 {
		t.Fatalf("busy polling on failure: %d", calls.Load())
	}
}

// Security test #2: the relay never reads the host environment, rejects token_env,
// resolves its credential from the tenant vault only, and binds the tenant claim.
func TestWebRelay_NeverReadsHostEnvAndBindsTenant(t *testing.T) {
	t.Setenv("HOST_ONLY_SECRET", "sentinel")
	deps, res := testDeps(t)
	id := strings.Repeat("c", 64)

	// token_env pointing at a host variable is refused outright.
	withEnv := cfg("https://relay.example")
	withEnv.Options["token_env"] = "HOST_ONLY_SECRET"
	if _, err := New(context.Background(), withEnv, deps); err == nil {
		t.Fatal("token_env accepted")
	}
	// A secret reference that is not in the tenant vault does not fall back to the host env or operator secrets.
	res.SetOperatorSecret("operator_only", "operator-sentinel")
	opRef := cfg("https://relay.example")
	opRef.Options["secrets"] = map[string]any{"token": "operator_only"}
	if _, err := New(context.Background(), opRef, deps); err == nil {
		t.Fatal("operator secret resolved for a channel")
	}
	missing := cfg("https://relay.example")
	missing.Options["secrets"] = map[string]any{"token": "HOST_ONLY_SECRET"}
	if _, err := New(context.Background(), missing, deps); err == nil {
		t.Fatal("host env value resolved")
	}

	var seenAuth atomic.Value
	var polls atomic.Int32
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenAuth.Store(r.Header.Get("Authorization"))
		if polls.Add(1) > 3 {
			cancel()
		}
		json.NewEncoder(w).Encode(map[string]any{"messages": []incoming{
			{Tenant: "tenant-b", ID: "foreign", Conversation: id, Text: "x", TS: 1},
			{ID: "noclaim", Conversation: id, Text: "x", TS: 1},
		}})
	}))
	defer server.Close()
	c, _ := build(t, server.URL)
	c.timeout = time.Second
	var delivered atomic.Int32
	_ = c.Run(ctx, func(context.Context, core.InboundMessage) error { delivered.Add(1); return nil })
	if delivered.Load() != 0 {
		t.Fatal("a foreign or unclaimed tenant message was delivered")
	}
	if a, _ := seenAuth.Load().(string); a != "Bearer test-only" || strings.Contains(a, "sentinel") {
		t.Fatalf("unexpected credential %q", a)
	}
	// Outbound for another tenant is refused before any request.
	var requests atomic.Int32
	out := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { requests.Add(1) }))
	defer out.Close()
	c2, _ := build(t, out.URL)
	_, err := c2.Send(context.Background(), core.OutboundMessage{TenantID: "tenant-b", ChatID: id, Text: "hi"})
	if !errors.Is(err, channels.ErrPermanent) || requests.Load() != 0 {
		t.Fatalf("foreign tenant send: %v requests=%d", err, requests.Load())
	}
	// The package source must not call os.Getenv.
	src, err := os.ReadFile("webrelay.go")
	if err != nil || strings.Contains(string(src), "os.Getenv") || strings.Contains(string(src), "LookupEnv") {
		t.Fatal("webrelay reads the host environment", err)
	}
}
