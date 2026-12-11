package policy_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const tenant = core.TenantID("shop-1")

func testIdent(t *testing.T, kind core.ProfileKind, trust core.Trust) (core.Identity, core.Profile) {
	t.Helper()
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: kind, Tools: []string{"read_file", "web_fetch", "send_file", "mcp:crm:read"}}
	id, err := core.NewIdentity(tenant, prof, "p-1", trust, core.OriginDirect, "c-1", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	return id, prof
}

func call(name string, args map[string]any) core.ToolCall {
	b, _ := json.Marshal(args)
	return core.ToolCall{ID: "1", Name: name, Args: b}
}

func mustSpec(t *testing.T, y string) *policy.Spec {
	t.Helper()
	s, err := policy.ParseSpec([]byte(y))
	if err != nil {
		t.Fatalf("ParseSpec: %v", err)
	}
	return s
}

func TestPolicySpec_StrictDecodeRejectsUnknownFields(t *testing.T) {
	bad := map[string]string{
		"unknown top field":  "version: 2\nbogus: 1\n",
		"unknown rule field": "version: 2\ntools:\n  read_file:\n    decison: deny\n",
		"no version":         "default_decision: allow\n",
		"old version":        "version: 1\n",
		"bad decision":       "version: 2\ndefault_decision: maybe\n",
		"bad reason":         "version: 2\ntools:\n  read_file:\n    reason: Bad Reason\n",
		"bad key":            "version: 2\ntools:\n  'mcp:*:*':\n    decision: allow\n",
		"root outside files": "version: 2\ntools:\n  read_file:\n    paths:\n      args: [path]\n      roots: ['../x']\n",
		"bad port":           "version: 2\ntools:\n  web_fetch:\n    egress:\n      args: [url]\n      allow_ports: [70000]\n",
		"two documents":      "version: 2\n---\nversion: 2\n",
		"empty":              "",
	}
	for name, y := range bad {
		if _, err := policy.ParseSpec([]byte(y)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	s := mustSpec(t, "version: 2\ntools:\n  web_fetch:\n    egress: {args: [url], allow_hosts: [Example.com]}\n    quotas: {max_calls_per_turn: 3}\n    exec: {arg: cmd, allow: {git: {deny_flags: [-c]}}}\n")
	if s.DefaultDecisionValue() != policy.DecisionAllow {
		t.Error("default_decision must default to allow")
	}
	e := s.Tools["web_fetch"].Egress
	if e.AllowHosts[0] != "example.com" || len(e.AllowPorts) != 1 || e.AllowPorts[0] != 443 {
		t.Errorf("egress defaults: %+v", e)
	}
}

func TestPolicySpec_CannotWidenAllowlist(t *testing.T) {
	id, prof := testIdent(t, core.ProfileOwner, core.TrustOwner)
	spec := mustSpec(t, "version: 2\ndefault_decision: allow\ntools:\n  delete_all:\n    decision: allow\n  'mcp:crm:*':\n    decision: allow\n")
	ctx := context.Background()
	d, reason := policy.Evaluate(ctx, spec, policy.Env{}, id, prof, core.ToolDef{Name: "delete_all", Effect: core.EffectRead}, call("delete_all", nil), false)
	if d != policy.DecisionDeny || reason != policy.ReasonNotAllowlisted {
		t.Fatalf("tool outside allowlist: %v %s", d, reason)
	}
	d, _ = policy.Evaluate(ctx, spec, policy.Env{}, id, prof, core.ToolDef{Name: "mcp:crm:drop", Effect: core.EffectRead}, call("mcp:crm:drop", nil), false)
	if d != policy.DecisionDeny {
		t.Fatal("mcp pattern widened the allowlist")
	}
	d, reason = policy.Evaluate(ctx, spec, policy.Env{}, id, prof, core.ToolDef{Name: "mcp:crm:read", Effect: core.EffectRead}, call("mcp:crm:read", nil), false)
	if d != policy.DecisionAllow || reason != policy.ReasonToolRule {
		t.Fatalf("allowlisted mcp tool: %v %s", d, reason)
	}
	deny := mustSpec(t, "version: 2\ndefault_decision: deny\ntools:\n  read_file: {decision: allow, reason: ok.read}\n")
	d, _ = policy.Evaluate(ctx, deny, policy.Env{}, id, prof, core.ToolDef{Name: "web_fetch", Effect: core.EffectRead}, call("web_fetch", nil), false)
	if d != policy.DecisionDeny {
		t.Fatal("default deny not applied")
	}
	d, reason = policy.Evaluate(ctx, deny, policy.Env{}, id, prof, core.ToolDef{Name: "read_file", Effect: core.EffectRead}, call("read_file", nil), false)
	if d != policy.DecisionAllow || reason != "ok.read" {
		t.Fatalf("rule override: %v %s", d, reason)
	}
}

func TestPathJail_RejectsTraversalSymlinkAndSecrets(t *testing.T) {
	id, prof := testIdent(t, core.ProfileOwner, core.TrustOwner)
	tenantDir := t.TempDir()
	files := filepath.Join(tenantDir, "files")
	outside := t.TempDir()
	mk := func(p, body string) {
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mk(filepath.Join(files, "ok.txt"), "x")
	mk(filepath.Join(files, "sub", "deep.txt"), "x")
	mk(filepath.Join(outside, "secret.txt"), "x")
	mk(filepath.Join(tenantDir, "agent.db"), "x")
	if err := os.Symlink(outside, filepath.Join(files, "link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(outside, "secret.txt"), filepath.Join(files, "flink.txt")); err != nil {
		t.Fatal(err)
	}
	spec := mustSpec(t, "version: 2\ntools:\n  read_file:\n    paths: {args: [path]}\n")
	def := core.ToolDef{Name: "read_file", Effect: core.EffectRead}
	env := policy.Env{TenantDir: tenantDir}
	eval := func(p string) (policy.Decision, string) {
		return policy.Evaluate(context.Background(), spec, env, id, prof, def, call("read_file", map[string]any{"path": p}), false)
	}
	allow := []string{"ok.txt", "sub/deep.txt", "new-file.txt", filepath.Join(files, "ok.txt"), "sub/not/yet/there.txt"}
	for _, p := range allow {
		if d, r := eval(p); d != policy.DecisionAllow {
			t.Errorf("%q denied: %s", p, r)
		}
	}
	deny := []struct{ path, reason string }{
		{"../agent.yaml", policy.ReasonPathOutside},
		{"sub/../../x", policy.ReasonPathOutside},
		{"/etc/passwd", policy.ReasonPathOutside},
		{filepath.Join(tenantDir, "agent.yaml"), policy.ReasonPathOutside},
		{files + "-evil/x", policy.ReasonPathOutside}, // sibling sharing the prefix
		{filepath.Join(outside, "secret.txt"), policy.ReasonPathOutside},
		{"ok.txt\x00.png", policy.ReasonPathOutside},
		{"", policy.ReasonPathOutside},
		{"link/secret.txt", policy.ReasonPathSymlink},
		{"flink.txt", policy.ReasonPathSymlink},
		{".env", policy.ReasonPathForbidden},
		{"sub/.env.local", policy.ReasonPathForbidden},
		{"id_rsa", policy.ReasonPathForbidden},
		{"id_ed25519.pub", policy.ReasonPathForbidden},
		{"a/server.PEM", policy.ReasonPathForbidden},
		{"tls.key", policy.ReasonPathForbidden},
		{"secrets.age", policy.ReasonPathForbidden},
		{"x.age", policy.ReasonPathForbidden},
		{"agent.db", policy.ReasonPathForbidden},
		{"agent.db-wal", policy.ReasonPathForbidden},
		{"data.sqlite3", policy.ReasonPathForbidden},
		{"authorized_keys", policy.ReasonPathForbidden},
		{"known_hosts", policy.ReasonPathForbidden},
		{".ssh/config", policy.ReasonPathForbidden},
		{"home/.ssh/anything.txt", policy.ReasonPathForbidden},
	}
	for _, tc := range deny {
		if d, r := eval(tc.path); d != policy.DecisionDeny || r != tc.reason {
			t.Errorf("%q: got %v %q want deny %q", tc.path, d, r, tc.reason)
		}
	}
	// A non-string value for a jailed argument fails closed.
	d, _ := policy.Evaluate(context.Background(), spec, env, id, prof, def, call("read_file", map[string]any{"path": 7}), false)
	if d != policy.DecisionDeny {
		t.Error("non-string path accepted")
	}
}

func TestEgress_RejectsPrivateAndMetadataIPs(t *testing.T) {
	id, prof := testIdent(t, core.ProfileOwner, core.TrustOwner)
	spec := mustSpec(t, "version: 2\ntools:\n  web_fetch:\n    egress:\n      args: [url]\n      allow_hosts: ['api.example.com', '*.cdn.example.com', '127.0.0.1', '169.254.169.254']\n      allow_ports: [443, 8443]\n")
	def := core.ToolDef{Name: "web_fetch", Effect: core.EffectRead}
	eval := func(u string) (policy.Decision, string) {
		return policy.Evaluate(context.Background(), spec, policy.Env{}, id, prof, def, call("web_fetch", map[string]any{"url": u}), false)
	}
	for _, u := range []string{"https://api.example.com/x", "https://a.cdn.example.com:8443/x"} {
		if d, r := eval(u); d != policy.DecisionAllow {
			t.Errorf("%s denied: %s", u, r)
		}
	}
	deny := []struct{ url, reason string }{
		{"https://127.0.0.1/", policy.ReasonEgressPrivate}, // listed, still refused
		{"https://169.254.169.254/latest/meta-data", policy.ReasonEgressPrivate},
		{"https://10.1.2.3/", policy.ReasonEgressPrivate},
		{"https://172.16.0.1/", policy.ReasonEgressPrivate},
		{"https://172.31.255.255/", policy.ReasonEgressPrivate},
		{"https://192.168.1.1/", policy.ReasonEgressPrivate},
		{"https://100.64.0.1/", policy.ReasonEgressPrivate},
		{"https://0.0.0.0/", policy.ReasonEgressPrivate},
		{"https://[::1]/", policy.ReasonEgressPrivate},
		{"https://[fc00::1]/", policy.ReasonEgressPrivate},
		{"https://[fd12:3456::1]/", policy.ReasonEgressPrivate},
		{"https://[fe80::1]/", policy.ReasonEgressPrivate},
		{"https://[::ffff:127.0.0.1]/", policy.ReasonEgressPrivate},
		{"https://evil.example.org/", policy.ReasonEgressHost},
		{"https://cdn.example.com/", policy.ReasonEgressHost},
		{"https://api.example.com.evil.org/", policy.ReasonEgressHost},
		{"https://localhost/", policy.ReasonEgressHost},
		{"https://api.example.com:22/", policy.ReasonEgressPort},
		{"http://api.example.com/", policy.ReasonEgressPort}, // default port 80 not allowed
		{"ftp://api.example.com/", policy.ReasonEgressScheme},
		{"file:///etc/passwd", policy.ReasonEgressScheme},
		{"https://user:" + "pw@api.example.com/", policy.ReasonEgressScheme},
		{"not a url", policy.ReasonEgressScheme},
	}
	for _, tc := range deny {
		if d, r := eval(tc.url); d != policy.DecisionDeny || r != tc.reason {
			t.Errorf("%s: got %v %q want deny %q", tc.url, d, r, tc.reason)
		}
	}
}

func TestPolicySpec_TaintedExternalRequiresHITL(t *testing.T) {
	spec := mustSpec(t, "version: 2\ntools:\n  web_fetch: {decision: allow}\n  send_file: {decision: allow}\n  read_file: {decision: allow}\n  mcp:crm:read: {decision: deny, reason: crm.off}\n")
	owner, prof := testIdent(t, core.ProfileOwner, core.TrustOwner)
	ctx := context.Background()
	ev := func(id core.Identity, name string, eff core.Effect, tainted bool) (policy.Decision, string) {
		return policy.Evaluate(ctx, spec, policy.Env{}, id, prof, core.ToolDef{Name: name, Effect: eff}, call(name, nil), tainted)
	}
	cases := []struct {
		name  string
		eff   core.Effect
		taint bool
		want  policy.Decision
	}{
		{"web_fetch", core.EffectExternal, true, policy.DecisionAskHuman},
		{"send_file", core.EffectWriteSensitive, true, policy.DecisionAskHuman},
		{"read_file", core.EffectRead, true, policy.DecisionAllow},
		{"web_fetch", core.EffectExternal, false, policy.DecisionAllow},
		{"mcp:crm:read", core.EffectExternal, true, policy.DecisionDeny}, // deny > ask_human
	}
	for _, tc := range cases {
		d, r := ev(owner, tc.name, tc.eff, tc.taint)
		if d != tc.want {
			t.Errorf("%s taint=%v: got %v (%s) want %v", tc.name, tc.taint, d, r, tc.want)
		}
		if tc.want == policy.DecisionAskHuman && r != policy.ReasonTaint {
			t.Errorf("reason %q", r)
		}
	}
	// A spec ask_human is never downgraded; an untrusted stranger counts as tainted.
	ask := mustSpec(t, "version: 2\ndefault_decision: ask_human\n")
	if d, _ := policy.Evaluate(ctx, ask, policy.Env{}, owner, prof, core.ToolDef{Name: "read_file", Effect: core.EffectRead}, call("read_file", nil), false); d != policy.DecisionAskHuman {
		t.Error("default ask_human lost")
	}
}
