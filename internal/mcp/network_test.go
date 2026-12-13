package mcp

import (
	"context"
	"errors"
	"log/slog"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestMCPNetwork_ToolsTaintTurn(t *testing.T) {
	cfg := Server{Command: "/usr/bin/helper", Network: true,
		ReadTools: []string{"lookup"}, WriteTools: []string{"save"}}
	s := &server{name: "web", cfg: cfg}
	cases := map[string]core.Effect{
		"lookup": core.EffectExternal,       // a read declaration cannot lower a network tool
		"save":   core.EffectWriteSensitive, // the stricter declaration is kept
		"other":  core.EffectExternal,
	}
	for name, want := range cases {
		w, err := s.wrap(&sdk.Tool{Name: name})
		if err != nil {
			t.Fatal(err)
		}
		if got := w.def.Effect; got != want {
			t.Errorf("%s: effect %v, want %v", name, got, want)
		}
		if !want.RequiresApprovalWhenTainted() {
			t.Errorf("%s: effect does not require approval when tainted", name)
		}
	}
	// Without the opt-in a declared read tool stays a read.
	plain := &server{name: "web", cfg: Server{Command: "/usr/bin/helper", ReadTools: []string{"lookup"}}}
	w, err := plain.wrap(&sdk.Tool{Name: "lookup"})
	if err != nil || w.def.Effect != core.EffectRead {
		t.Fatalf("default read tool changed: %v %v", w.def.Effect, err)
	}
}

func TestMCPNetwork_ValidateOnlyForCommandServers(t *testing.T) {
	if err := (Server{URL: "https://example.com/mcp", Network: true}).Validate("web"); err == nil {
		t.Error("network accepted on a url server")
	}
	if err := (Server{Command: "/usr/bin/helper", Network: true}).Validate("web"); err != nil {
		t.Errorf("network refused on a command server: %v", err)
	}
}

func TestMCPNetwork_AuditFailureBlocksStart(t *testing.T) {
	var called string
	s := &server{name: "web", log: slog.Default(), cfg: Server{Command: "/usr/bin/helper", Network: true, Manifest: "00"},
		netAudit: func(_ context.Context, name string) error { called = name; return errors.New("disk full") }}
	if _, _, err := s.verified(t.Context()); err == nil || called != "web" {
		t.Fatalf("start proceeded without a recorded audit event: %v %q", err, called)
	}
	s = &server{name: "web", log: slog.Default(), cfg: Server{Command: "/usr/bin/helper", Network: true, Manifest: "00"}}
	if _, _, err := s.verified(t.Context()); err == nil {
		t.Fatal("network server started without an audit sink")
	}
}

func TestMCPNetwork_NotClientEditable(t *testing.T) {
	for _, k := range []string{"network", "mcp", "mcp.web.network"} {
		if config.IsClientSettingKey(k) {
			t.Errorf("%q is a client-editable setting", k)
		}
	}
}
