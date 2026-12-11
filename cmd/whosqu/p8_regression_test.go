package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/fleet"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
)

type p8RoundTrip func(*http.Request) (*http.Response, error)

func (f p8RoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestP8CLIAdminOperationsReachTheirRoutes(t *testing.T) {
	file := filepath.Join(t.TempDir(), "test.pdf")
	content := []byte{0x25, 0x50, 0x44, 0xff}
	if err := os.WriteFile(file, content, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		args         []string
		method, path string
	}{
		{[]string{"agent", "reload", "shop"}, "POST", "/v1/agents/shop/reload"},
		{[]string{"agent", "delete", "shop", "--yes"}, "DELETE", "/v1/agents/shop"},
		{[]string{"kb", "add", "shop", "catalog", file}, "POST", "/v1/agents/shop/kb/upload"},
		{[]string{"kb", "ingest", "shop"}, "POST", "/v1/agents/shop/kb/ingest"},
		{[]string{"kb", "delete", "shop", "document"}, "DELETE", "/v1/agents/shop/kb/document"},
		{[]string{"handoff", "list", "shop"}, "GET", "/v1/agents/shop/handoffs"},
		{[]string{"handoff", "start", "shop", "fixture"}, "POST", "/v1/agents/shop/handoffs/fixture"},
		{[]string{"handoff", "reply", "shop", "fixture", "hello"}, "POST", "/v1/agents/shop/handoffs/fixture/messages"},
		{[]string{"handoff", "release", "shop", "fixture"}, "DELETE", "/v1/agents/shop/handoffs/fixture"},
		{[]string{"contact", "list", "shop"}, "GET", "/v1/agents/shop/contacts"},
		{[]string{"contact", "correct", "shop", "fixture", "--name", "New name"}, "PATCH", "/v1/agents/shop/contacts/fixture"},
		{[]string{"template", "send", "shop", "primary", "123", "template:fixture", "order", "es"}, "POST", "/v1/agents/shop/cloudapi/templates"},
		{[]string{"approve", "shop"}, "GET", "/v1/agents/shop/approvals"},
		{[]string{"approve", "shop", "fixture", "--deny"}, "POST", "/v1/agents/shop/approvals/fixture"},
		{[]string{"logs", "shop", "--n", "20"}, "GET", "/v1/agents/shop/logs"},
		{[]string{"usage", "shop"}, "GET", "/v1/agents/shop/usage"},
		{[]string{"report", "shop"}, "GET", "/v1/agents/shop/report"},
	} {
		t.Run(strings.Join(test.args[:2], "_"), func(t *testing.T) {
			var out bytes.Buffer
			c := &cliApp{out: &out, adminURL: "http://127.0.0.1:7878", adminToken: "fixture-token"}
			response := "{\"ok\":true}\n"
			switch test.path {
			case "/v1/agents/shop/approvals":
				response = `{"approvals":[{"id":"fixture","state":"pending","tool":"send_file","expires_at":"2026-12-07T12:00:00Z"}]}` + "\n"
			case "/v1/agents/shop/approvals/fixture":
				response = `{"id":"fixture","state":"denied","tool":"send_file","decided_by":"admin:fixture","decided_at":"2026-12-07T11:00:00Z"}` + "\n"
			}
			c.adminClient = &http.Client{Transport: p8RoundTrip(func(r *http.Request) (*http.Response, error) {
				if r.Method != test.method || r.URL.Path != test.path || r.Header.Get("Authorization") != "Bearer fixture-token" {
					t.Fatalf("request = %s %s", r.Method, r.URL.Path)
				}
				if strings.HasSuffix(test.path, "/upload") {
					var body struct {
						Content []byte `json:"content"`
					}
					if err := json.NewDecoder(r.Body).Decode(&body); err != nil || !bytes.Equal(body.Content, content) {
						t.Fatalf("binary upload=%x %v", body.Content, err)
					}
				}
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(response))}, nil
			})}
			cmd := test.args[0]
			args := test.args[1:]
			var err error
			switch cmd {
			case "agent":
				err = c.cmdAgent(t.Context(), args)
			case "kb":
				err = c.cmdKB(t.Context(), args)
			case "handoff":
				err = c.cmdHandoff(t.Context(), args)
			case "contact":
				err = c.cmdContact(t.Context(), args)
			case "template":
				err = c.cmdTemplate(t.Context(), args)
			case "approve":
				err = c.cmdApprove(t.Context(), args)
			default:
				err = c.cmdAdminView(t.Context(), cmd, args)
			}
			if err != nil || out.String() != response {
				t.Fatalf("output=%q err=%v", out.String(), err)
			}
		})
	}
}

func TestP8CLIReportsTokenCreateUsage(t *testing.T) {
	var out bytes.Buffer
	err := execute(t.Context(), []string{"--home", t.TempDir(), "token", "create"}, strings.NewReader(""), &out)
	if !errors.Is(err, errUsage) || !strings.Contains(err.Error(), "token create NAME [--role studio|lead|client] [--agent ID]") {
		t.Fatalf("usage error = %v", err)
	}
}

func TestP8PrivacyReplayRetainsPendingMarkerOnFailure(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(string(home), ledger.Pending)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	entry := ledger.New(ledger.Erase, "missing", "test-contact", nil, time.Now())
	if err := ledger.Append(home, entry); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	if err := c.cmdPrivacy(t.Context(), []string{"apply"}); err == nil || out.Len() != 0 {
		t.Fatalf("failed replay was reported as applied: %s %v", out.String(), err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("pending marker removed: %v", err)
	}
	if err := home.InitTenant("missing", "owner"); err != nil {
		t.Fatal(err)
	}
	if err := c.cmdPrivacy(t.Context(), []string{"apply"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("successful replay left marker: %v", err)
	}
}

func TestP8CLIOperatorMemoryAndMedia(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "owner"); err != nil {
		t.Fatal(err)
	}
	dir, err := home.TenantDir("shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: Shop\nprofiles:\n  owner:\n    kind: owner\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	ctx := context.Background()
	for _, args := range [][]string{{"search", "shop", "owner", "synthetic"}, {"pending", "shop", "owner"}} {
		if err := c.cmdMemory(ctx, args); err != nil {
			t.Fatalf("memory %s: %v", args[0], err)
		}
	}
	out.Reset()
	if err := c.cmdMedia(ctx, []string{"add", "shop", "Test Product", "https://example.invalid/test", "Fixture"}); err != nil {
		t.Fatal(err)
	}
	var item struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(out.Bytes(), &item); err != nil || item.ID == "" {
		t.Fatalf("media add=%s %v", out.String(), err)
	}
	if err := c.cmdMedia(ctx, []string{"remove", "shop", item.ID, "--yes"}); err != nil {
		t.Fatal(err)
	}
}

func TestCLIAskAndFleetUseAdminAPIWhenAdminGiven(t *testing.T) {
	var gotPath, gotAuth string
	var gotBody map[string]string
	rt := p8RoundTrip(func(r *http.Request) (*http.Response, error) {
		gotPath, gotAuth = r.URL.Path, r.Header.Get("Authorization")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"reply":"hola","tool_calls":["kb_search"],"tool_results":[{"call_id":"c","name":"kb_search","content":"x","trust":"system"}],"cost_micro_usd":5}`))}, nil
	})
	var out bytes.Buffer
	c := &cliApp{home: config.Home(t.TempDir()), out: &out, adminURL: "http://127.0.0.1:7878", adminSet: true, adminToken: "tok",
		adminClient: &http.Client{Transport: rt}}
	if err := c.cmdAsk(t.Context(), []string{"shop", "--profile", "customer", "--sender", "s1", "hola", "ahi"}); err != nil {
		t.Fatal(err)
	}
	if out.String() != "hola\n" || gotPath != "/v1/agents/shop/ask" || gotAuth != "Bearer tok" ||
		gotBody["profile"] != "customer" || gotBody["sender"] != "s1" || gotBody["message"] != "hola ahi" {
		t.Fatalf("out=%q path=%s auth=%s body=%v", out.String(), gotPath, gotAuth, gotBody)
	}
	rep, err := (&adminFleetAsker{c: c}).Ask(t.Context(), fleet.Target{Tenant: "shop", Profile: "customer"}, fleet.Case{Ask: "q"}, "s2")
	if err != nil || rep.Text != "hola" || len(rep.Tools) != 1 || rep.Tools[0].Name != "kb_search" || rep.CostMicroUSD != 5 {
		t.Fatalf("reply=%+v err=%v", rep, err)
	}
}

func TestCLIAskWithoutAdminFlagDoesNotCallAdminAPI(t *testing.T) {
	c := &cliApp{home: config.Home(t.TempDir()), out: io.Discard, adminToken: "tok",
		adminClient: &http.Client{Transport: p8RoundTrip(func(*http.Request) (*http.Response, error) {
			t.Fatal("admin API must not be used without --admin")
			return nil, nil
		})}}
	_ = c.cmdAsk(t.Context(), []string{"shop", "--profile", "customer", "hola"}) // in-process path fails on the empty home
}

func TestCLIHelpFlagNeverBecomesAPositional(t *testing.T) {
	for _, args := range [][]string{
		{"token", "create", "--help"}, {"token", "create", "-h"},
		{"agent", "create", "--help"}, {"key", "set", "-h"}, {"fleet", "test", "--help"},
	} {
		home := t.TempDir()
		var out bytes.Buffer
		if err := execute(t.Context(), append([]string{"--home", home}, args...), strings.NewReader(""), &out); err != nil {
			t.Fatalf("%v: %v", args, err)
		}
		if !strings.Contains(out.String(), "--pace DURATION") || !strings.Contains(out.String(), "--concurrency N") {
			t.Fatalf("%v: usage missing fleet flags: %q", args, out.String())
		}
		if _, err := os.Stat(filepath.Join(home, "engine.db")); err == nil {
			t.Fatalf("%v: opened the home instead of printing help", args)
		}
	}
}

func TestCLITokenCreateRejectsDashName(t *testing.T) {
	var out bytes.Buffer
	err := execute(t.Context(), []string{"--home", t.TempDir(), "token", "create", "--bogus"}, strings.NewReader(""), &out)
	if !errors.Is(err, errUsage) {
		t.Fatalf("err = %v", err)
	}
}
