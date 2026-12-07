package builtin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// syncBuffer collects slog output from any goroutine.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func captureLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	return buf
}

func searchSetup(t *testing.T, searxURL string, fallback bool) (core.Tool, core.Identity, *extfake.Gateway) {
	t.Helper()
	p := core.Profile{ID: "search", TenantID: tenant, Kind: core.ProfileCustomer, Tools: []string{"web_search"}, Grounding: true}
	id := identity(t, p, "customer-s", "s-chat", "turn-s", core.TrustCustomer)
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "grounded answer"}}}}, nil
	}
	sx, err := builtin.NewSearXNG(searxURL)
	if err != nil {
		t.Fatal(err)
	}
	r := tools.New()
	err = builtin.Register(r, builtin.Deps{Tenant: tenant, Gateway: gw, SearXNG: sx, SearchFallback: fallback,
		Profiles: map[core.ProfileID]core.Profile{p.ID: p}})
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := r.Get(id, p, "web_search")
	if !ok {
		t.Fatal("web_search is not registered")
	}
	return tool, id, gw
}

func callSearch(t *testing.T, tool core.Tool, id core.Identity) core.ToolResult {
	t.Helper()
	res, err := tool.Call(t.Context(), core.Invocation{Identity: id, CallID: "s", Args: json.RawMessage(`{"query":"synthetic query"}`)})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// Review sfh #2: a failing private search must not leak the query to Gemini by default.
func TestWebSearch_SearXNGFailureDoesNotFallBackToGeminiByDefault(t *testing.T) {
	logs := captureLog(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }))
	defer srv.Close()
	tool, id, gw := searchSetup(t, srv.URL, false)
	res := callSearch(t, tool, id)
	if !res.IsError || strings.Contains(res.Content, "grounded answer") {
		t.Fatalf("a failed private search must be reported, got %+v", res)
	}
	if n := len(gw.GenerateCalls()); n != 0 {
		t.Fatalf("the query reached the external provider %d times without the fallback flag", n)
	}
	if !strings.Contains(logs.String(), "status 502") {
		t.Fatalf("the SearXNG failure was not logged: %s", logs.String())
	}
}

func TestWebSearch_EmptySearXNGResultIsNotAFailureAndDoesNotFallBack(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"results":[]}`)) }))
	defer srv.Close()
	tool, id, gw := searchSetup(t, srv.URL, false)
	res := callSearch(t, tool, id)
	if res.IsError || !strings.Contains(res.Content, "no results") || len(gw.GenerateCalls()) != 0 {
		t.Fatalf("unexpected result %+v, provider calls %d", res, len(gw.GenerateCalls()))
	}
}

func TestWebSearch_ExplicitFallbackFlagUsesGroundingAfterFailure(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) }))
	defer srv.Close()
	tool, id, gw := searchSetup(t, srv.URL, true)
	res := callSearch(t, tool, id)
	if res.IsError || !strings.Contains(res.Content, "grounded answer") || len(gw.GenerateCalls()) != 1 {
		t.Fatalf("fallback flag did not use grounding: %+v, calls %d", res, len(gw.GenerateCalls()))
	}
}

type stubGuard struct{}

func (stubGuard) Sign(core.Attachment) (string, error) { return "token", nil }
func (stubGuard) OpenOutbound(att core.Attachment) (*os.File, error) {
	return os.Open(att.Path)
}

func mediaSetup(t *testing.T, index string, send func(context.Context, core.Identity, core.OutboundMessage) error) (core.Tool, core.Identity) {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.InitTenant(tenant); err != nil {
		t.Fatal(err)
	}
	base, err := home.TenantDir(tenant)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(base, catmedia.Dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(base, catmedia.Dir, catmedia.IndexFile), []byte(index), 0o600); err != nil {
		t.Fatal(err)
	}
	p := core.Profile{ID: "shop", TenantID: tenant, Kind: core.ProfileCustomer, Tools: []string{"send_media"}}
	id := identity(t, p, "customer-m", "m-chat", "turn-m", core.TrustCustomer)
	db := openDB(t)
	conversation(t, db, id, "webrelay")
	r := tools.New()
	err = builtin.Register(r, builtin.Deps{Tenant: tenant, DB: db, Media: &builtin.Media{
		Guard:   stubGuard{},
		Library: func() (*catmedia.Library, error) { return catmedia.Open(home, tenant) },
		Send:    send,
	}})
	if err != nil {
		t.Fatal(err)
	}
	tool, ok := r.Get(id, p, "send_media")
	if !ok {
		t.Fatal("send_media is not registered")
	}
	return tool, id
}

// Review sfh #1: when nothing could be sent, the tool must say so.
func TestSendMedia_AllItemsFailingIsAnErrorNotSuccess(t *testing.T) {
	logs := captureLog(t)
	var sent int
	tool, id := mediaSetup(t, "items:\n- id: ghost\n  product: Ghost\n  kind: image\n  file: missing.jpg\n",
		func(context.Context, core.Identity, core.OutboundMessage) error { sent++; return nil })
	res, err := tool.Call(t.Context(), core.Invocation{Identity: id, CallID: "m", IdempotencyKey: "k", Args: json.RawMessage(`{"id":"ghost"}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !res.IsError || strings.Contains(res.Content, "Sent to the customer") || sent != 0 {
		t.Fatalf("a total failure was reported as success: %+v (sends %d)", res, sent)
	}
	if !strings.Contains(logs.String(), "ghost") {
		t.Fatalf("the cause was not logged: %s", logs.String())
	}
}

func TestSendMedia_PartialFailureReportsSentAndNotSent(t *testing.T) {
	tool, id := mediaSetup(t, "items:\n- id: ghost\n  product: Demo item\n  kind: image\n  file: missing.jpg\n"+
		"- id: site\n  product: Demo item\n  kind: link\n  url: https://example.com/demo\n",
		func(context.Context, core.Identity, core.OutboundMessage) error { return nil })
	res, err := tool.Call(t.Context(), core.Invocation{Identity: id, CallID: "m", IdempotencyKey: "k2", Args: json.RawMessage(`{"query":"demo item"}`)})
	if err != nil || res.IsError {
		t.Fatalf("partial success must succeed: %+v %v", res, err)
	}
	if !strings.Contains(res.Content, "Sent to the customer: site (link)") || !strings.Contains(res.Content, "Not sent: ghost") {
		t.Fatalf("sent and not sent items are not told apart: %s", res.Content)
	}
}

// A test run (Engine.Ask) has no customer chat: send_media describes what it would
// send and delivers nothing.
func TestSendMedia_DryRunDescribesWithoutDelivering(t *testing.T) {
	var sent int
	tool, id := mediaSetup(t, "items:\n- id: site\n  product: Demo item\n  kind: link\n  url: https://example.com/demo\n",
		func(context.Context, core.Identity, core.OutboundMessage) error { sent++; return nil })
	res, err := tool.Call(builtin.WithDryRun(t.Context()), core.Invocation{Identity: id, CallID: "m", IdempotencyKey: "k3", Args: json.RawMessage(`{"query":"demo item"}`)})
	if err != nil || res.IsError || !strings.Contains(res.Content, "Would send to the customer") || !strings.Contains(res.Content, "site (link)") || sent != 0 {
		t.Fatalf("dry run: %+v err=%v sends=%d", res, err, sent)
	}
}

func sendMessageSetup(t *testing.T, o *builtin.Outbound) (core.Tool, core.Invocation) {
	t.Helper()
	db := openDB(t)
	p := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Tools: []string{"send_message"}}
	id := identity(t, p, "operator", "owner-chat", "owner-turn", core.TrustOwner)
	gate := extfake.NewApprovalGate()
	gate.SetAllowAll(true, "synthetic-approver")
	o.Approval, o.PerHour = gate, 3
	o.Accounts = []builtin.Account{{Channel: "webrelay", Account: "test"}}
	r := tools.New()
	if err := builtin.Register(r, builtin.Deps{Tenant: tenant, DB: db, Outbound: o}); err != nil {
		t.Fatal(err)
	}
	tool, ok := r.Get(id, p, "send_message")
	if !ok {
		t.Fatal("send_message not registered")
	}
	return tool, core.Invocation{Identity: id, CallID: "send", IdempotencyKey: "fix-key", Approved: true,
		Args: json.RawMessage(`{"chat":"synthetic-target","text":"Synthetic approved note."}`)}
}

// Review sfh #6: a failed audit write after a queued send must be visible.
func TestSendMessage_AuditFailureIsLogged(t *testing.T) {
	logs := captureLog(t)
	tool, inv := sendMessageSetup(t, &builtin.Outbound{
		Send:  func(context.Context, core.Identity, core.OutboundMessage) error { return nil },
		Audit: func(context.Context, core.Identity, core.Decision, string) error { return errors.New("disk full") },
	})
	res, err := tool.Call(t.Context(), inv)
	if err != nil || res.IsError {
		t.Fatalf("a queued message must stay queued: %+v %v", res, err)
	}
	if !strings.Contains(logs.String(), "audit write failed") || !strings.Contains(logs.String(), "disk full") {
		t.Fatalf("the audit failure is invisible: %s", logs.String())
	}
}

// Review sfh #6: the cause of a refused send survives.
func TestSendMessage_RefusalKeepsItsCause(t *testing.T) {
	tool, inv := sendMessageSetup(t, &builtin.Outbound{
		Send: func(context.Context, core.Identity, core.OutboundMessage) error {
			return errors.New("number is on the block list")
		},
	})
	res, err := tool.Call(t.Context(), inv)
	if err != nil || !res.IsError || !strings.Contains(res.Content, "block list") {
		t.Fatalf("the refusal lost its cause: %+v %v", res, err)
	}
}

func TestSendMediaRejectsEmptyIdempotencyKey(t *testing.T) {
	tool, id := mediaSetup(t, "items:\n- id: site\n  product: Demo item\n  kind: link\n  url: https://example.com/demo\n",
		func(context.Context, core.Identity, core.OutboundMessage) error {
			t.Error("queued an outbound message without an idempotency key")
			return nil
		})
	_, err := tool.Call(t.Context(), core.Invocation{Identity: id, CallID: "send", Args: json.RawMessage(`{"id":"site"}`)})
	if !errors.Is(err, core.ErrInvalidArgs) {
		t.Fatalf("missing idempotency key returned %v", err)
	}
}
