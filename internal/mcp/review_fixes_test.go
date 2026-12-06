package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type logBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *logBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestToolName_IsBoundedAndStable(t *testing.T) {
	if got := toolName("local", "echo"); got != "mcp.local.echo" {
		t.Fatalf("a short name must stay readable: %q", got)
	}
	long := strings.Repeat("a", 120)
	a, b := toolName("server", long+"1"), toolName("server", long+"2")
	if len(a) > 64 || len(b) > 64 {
		t.Fatalf("names exceed 64 characters: %d, %d", len(a), len(b))
	}
	if a == b {
		t.Fatal("two long names collided")
	}
	if a != toolName("server", long+"1") {
		t.Fatal("the shortened name is not stable")
	}
	if !validTool.MatchString(a) {
		t.Fatalf("the shortened name uses invalid characters: %q", a)
	}
}

func TestServerValidate_BearerRequiresHTTPS(t *testing.T) {
	err := Server{URL: "http://mcp.example.com/mcp", Bearer: "token_ref"}.Validate("remote")
	if err == nil {
		t.Fatal("a bearer token was accepted on a cleartext URL")
	}
	if err := (Server{URL: "https://mcp.example.com/mcp", Bearer: "token_ref"}).Validate("remote"); err != nil {
		t.Fatalf("a bearer token over https was refused: %v", err)
	}
}

func connected(t *testing.T, srv *sdk.Server) *sdk.ClientSession {
	t.Helper()
	a, b := sdk.NewInMemoryTransports()
	session, err := srv.Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { session.Close() })
	client, err := sdk.NewClient(&sdk.Implementation{Name: "local-client"}, nil).Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	return client
}

// Review sfh #5: a call that times out (or loses its transport) keeps its cause,
// is logged and tells the model that the outcome of a write is unknown.
func TestToolCall_TransportFailureKeepsCauseAndSaysOutcomeUnknown(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "crashy", Version: "1"}, nil)
	srv.AddTool(&sdk.Tool{Name: "boom", Description: "dies mid call", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(ctx context.Context, _ *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			select {
			case <-ctx.Done():
			case <-time.After(5 * time.Second):
			}
			return &sdk.CallToolResult{}, nil
		})
	client := connected(t, srv)
	list, sum, err := manifest(t.Context(), client)
	if err != nil {
		t.Fatal(err)
	}
	logs := &logBuffer{}
	const secret = "fixture-vault-value"
	p := &process{stderr: &tailBuffer{}}
	_, _ = p.stderr.Write([]byte("call failed with " + secret + " and bearer synthetic-credential"))
	s := &server{tenant: "test-tenant", name: "local", log: slog.New(slog.NewTextHandler(logs, nil)),
		profiles: map[core.ProfileID]core.Profile{"one": {ID: "one", TenantID: "test-tenant", Kind: core.ProfileOwner, Tools: []string{"mcp:local:boom"}}},
		cfg:      Server{Manifest: sum, Timeout: 200 * time.Millisecond}, conn: &conn{ClientSession: client, proc: p, secrets: []string{secret}}}
	defer s.drop()
	wrapped, err := s.wrap(list[0])
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity("test-tenant", s.profiles["one"], "p", core.TrustOwner, core.OriginDirect, "conv", "turn")
	if err != nil {
		t.Fatal(err)
	}
	_, err = wrapped.Call(t.Context(), core.Invocation{Identity: id, CallID: "c", Args: json.RawMessage(`{}`)})
	if err == nil {
		t.Fatal("a dropped connection was reported as success")
	}
	if !strings.Contains(err.Error(), "outcome is unknown") || !strings.Contains(err.Error(), "do not retry") {
		t.Fatalf("the model is not told the outcome is unknown: %v", err)
	}
	if strings.Count(err.Error(), ":") < 3 {
		t.Fatalf("the underlying cause was dropped: %v", err)
	}
	if !strings.Contains(logs.String(), "tool call failed") || !strings.Contains(logs.String(), "server=local") {
		t.Fatalf("the failure was not logged: %s", logs.String())
	}
	if got := logs.String(); strings.Contains(got, secret) || strings.Contains(got, "synthetic-credential") ||
		!strings.Contains(got, "call failed with [secret] and bearer [REDACTED]") {
		t.Fatalf("server stderr was not redacted: %s", got)
	}
}

// Review sfh #17: a manifest mismatch is logged at Error and stays blocked.
func TestVerified_ManifestMismatchLogsErrorAndBlocks(t *testing.T) {
	srv := sdk.NewServer(&sdk.Implementation{Name: "changed", Version: "1"}, nil)
	srv.AddTool(&sdk.Tool{Name: "echo", Description: "x", InputSchema: json.RawMessage(`{"type":"object"}`)},
		func(context.Context, *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
			return &sdk.CallToolResult{}, nil
		})
	client := connected(t, srv)
	logs := &logBuffer{}
	s := &server{tenant: "test-tenant", name: "local", log: slog.New(slog.NewTextHandler(logs, nil)),
		cfg: Server{Manifest: strings.Repeat("0", 64)}, conn: &conn{ClientSession: client}}
	if _, _, err := s.verified(t.Context()); err == nil {
		t.Fatal("a changed manifest was accepted")
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "mcp server blocked") {
		t.Fatalf("the mismatch was not logged at Error: %s", logs.String())
	}
	if _, _, err := s.verified(t.Context()); err == nil {
		t.Fatal("the block is not sticky")
	}
}
