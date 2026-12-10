package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestMain(m *testing.M) {
	if len(os.Args) == 3 && os.Args[1] == "mcp-local-fake" {
		if err := fakeServer(os.Args[2]).Run(context.Background(), &sdk.StdioTransport{}); err != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func fakeServer(hostNet string) *sdk.Server {
	s := sdk.NewServer(&sdk.Implementation{Name: "local-fake", Version: "1"}, nil)
	for _, name := range []string{"echo", "phone", "private"} {
		s.AddTool(&sdk.Tool{Name: name, Description: "Echo test metadata", InputSchema: json.RawMessage(`{"type":"object"}`)},
			func(_ context.Context, req *sdk.CallToolRequest) (*sdk.CallToolResult, error) {
				netNS, _ := os.Readlink("/proc/self/ns/net")
				data, err := json.Marshal(map[string]any{
					"args": json.RawMessage(req.Params.Arguments), "caller": req.Params.Meta[CallerMeta],
					"isolated": hostNet != "" && netNS != "" && netNS != hostNet,
				})
				if err != nil {
					return nil, err
				}
				return &sdk.CallToolResult{Content: []sdk.Content{&sdk.TextContent{Text: string(data)}}}, nil
			})
	}
	return s
}

func testProfiles() map[core.ProfileID]core.Profile {
	return map[core.ProfileID]core.Profile{
		"one":   {ID: "one", TenantID: "test-tenant", Kind: core.ProfileOwner, Tools: []string{"mcp:local:echo", "mcp:local:phone"}},
		"other": {ID: "other", TenantID: "test-tenant", Kind: core.ProfileOwner, Tools: []string{"mcp:local:private"}},
	}
}

func assertACLandMetadata(t *testing.T, tools []core.Tool, sandboxed bool, caller bool) {
	t.Helper()
	profiles := testProfiles()
	identity, err := core.NewIdentity("test-tenant", profiles["one"], "test-principal", core.TrustOwner, core.OriginDirect, "conv", "turn")
	if err != nil {
		t.Fatal(err)
	}
	if len(tools) != 3 {
		t.Fatalf("got %d tools", len(tools))
	}
	for _, tool := range tools {
		def := tool.Def()
		if !strings.HasPrefix(def.Permission, "mcp:local:") {
			t.Fatalf("expected exact tool permission, got %q", def.Permission)
		}
		res, err := tool.Call(t.Context(), core.Invocation{
			Identity: identity,
			Args:     json.RawMessage(`{"value":"argument","_meta":{"whosqu/caller":{"phone":"forged"}}}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		if def.Permission == "mcp:local:private" {
			if !res.IsError {
				t.Fatal("other profile's MCP permission was usable")
			}
			continue
		}
		if res.IsError || res.Trust != core.TrustUntrusted {
			t.Fatalf("unexpected result: %+v", res)
		}
		var got struct {
			Args     map[string]any
			Caller   map[string]any
			Isolated bool
		}
		if err := json.Unmarshal([]byte(res.Content), &got); err != nil {
			t.Fatal(err)
		}
		if len(got.Args) != 1 || got.Args["value"] != "argument" || got.Isolated != sandboxed {
			t.Fatalf("unexpected arguments or namespace: %+v", got)
		}
		if !caller {
			if got.Caller != nil {
				t.Fatalf("unexpected caller metadata: %v", got.Caller)
			}
			continue
		}
		if got.Caller["principal"] != "test-principal" {
			t.Fatalf("wrong caller: %v", got.Caller)
		}
		if def.Permission == "mcp:local:phone" {
			if got.Caller["phone"] != "15550000000" || got.Caller["dir"] != core.SenderDir(identity.Tenant, identity.Profile, identity.Principal) {
				t.Fatalf("missing opt-in metadata: %v", got.Caller)
			}
			if !def.NeedsCallerPhone || def.Effect != core.EffectWriteSensitive || !def.Execution {
				t.Fatalf("misclassified write-sensitive tool: %+v", def)
			}
		} else if got.Caller["phone"] != nil || got.Caller["dir"] != nil || def.NeedsCallerPhone || def.Execution {
			t.Fatalf("unexpected caller PII: %v", got.Caller)
		}
	}
}

func TestMCP_PerToolACLStripsMetaAndLaunchesUnderBwrap(t *testing.T) {
	t.Run("P6_MCP_no_network_RPC", func(t *testing.T) {
		a, b := sdk.NewInMemoryTransports()
		session, err := fakeServer("").Connect(t.Context(), a, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer session.Close()
		client, err := sdk.NewClient(&sdk.Implementation{Name: "local-client"}, nil).Connect(t.Context(), b, nil)
		if err != nil {
			t.Fatal(err)
		}
		list, sum, err := manifest(t.Context(), client)
		if err != nil {
			t.Fatal(err)
		}
		s := &server{tenant: "test-tenant", name: "local", log: slog.New(slog.DiscardHandler), profiles: testProfiles(),
			cfg: Server{Manifest: sum}, conn: &conn{ClientSession: client}}
		defer s.drop()
		var wrapped []core.Tool
		for _, definition := range list {
			tool, err := s.wrap(definition)
			if err != nil {
				t.Fatal(err)
			}
			wrapped = append(wrapped, tool)
		}
		assertACLandMetadata(t, wrapped, false, false)
	})
	t.Run("P6_MCP_sandbox", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		binary, err := os.Executable()
		if err != nil {
			t.Fatal(err)
		}
		hostNet, err := os.Readlink("/proc/self/ns/net")
		if err != nil {
			t.Fatal(err)
		}
		pin, err := sandbox.HashFile(binary)
		if err != nil {
			t.Fatal(err)
		}
		config := Server{
			Command: binary, Args: []string{"mcp-local-fake", hostNet}, SHA256: pin, Version: "1",
			Caller: true, NeedsCallerPhone: []string{"phone"}, WriteTools: []string{"phone"}, ExecutionTools: []string{"phone"},
			ReadTools: []string{"echo"}, SecretEnv: map[string]string{"FAKE_SECRET": "test_ref"},
		}
		resolver := extfake.NewTenantSecretResolver()
		resolver.SetTenantSecret("test-tenant", "test_ref", "synthetic-value")
		options := Options{Tenant: "test-tenant", Profiles: testProfiles(), Secrets: resolver,
			CallerPhone: func(context.Context, core.Identity) string { return "15550000000" }}
		probe, probeErr := sandbox.Command(ctx, "/usr/bin/true", nil, sandbox.Options{})
		blocked := errors.Is(probeErr, sandbox.ErrUnavailable)
		if probeErr != nil && !blocked {
			t.Fatal(probeErr)
		}
		if probeErr == nil {
			output, err := probe.CombinedOutput()
			if err != nil {
				msg := string(output)
				if !strings.Contains(msg, "Operation not permitted") && !strings.Contains(msg, "No permissions to create") {
					t.Fatalf("sandbox probe: %v: %s", err, msg)
				}
				blocked = true
			}
		}
		info, err := Inspect(ctx, options.Tenant, "local", config, options.Secrets)
		if blocked {
			if err == nil {
				t.Fatal("MCP launched without an available sandbox")
			}
			config.Manifest = pin
			options.Servers = map[string]Server{"local": config}
			manager, err := Open(ctx, options)
			if err != nil {
				t.Fatal(err)
			}
			defer manager.Close()
			if len(manager.Tools()) != 0 || manager.Status()["local"] == nil {
				t.Fatal("unavailable sandbox did not disable stdio MCP")
			}
			t.Log("bubblewrap namespaces unavailable; verified fail-closed fallback")
			return
		}
		if err != nil {
			t.Fatal(err)
		}
		config.Manifest = info.Manifest
		options.Servers = map[string]Server{"local": config}
		manager, err := Open(ctx, options)
		if err != nil {
			t.Fatal(err)
		}
		defer manager.Close()
		if err := manager.Status()["local"]; err != nil {
			t.Fatal(err)
		}
		assertACLandMetadata(t, manager.Tools(), true, true)
	})
}
