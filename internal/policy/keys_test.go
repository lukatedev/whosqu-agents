package policy_test

import (
	"context"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func evalRaw(t *testing.T, spec, tool string, def core.ToolDef, raw string) (policy.Decision, string) {
	t.Helper()
	id, prof := testIdent(t, core.ProfileOwner, core.TrustOwner)
	c := core.ToolCall{ID: "1", Name: tool, Args: []byte(raw)}
	return policy.Evaluate(context.Background(), mustSpec(t, spec), policy.Env{TenantDir: t.TempDir()}, id, prof, def, c, false)
}

func TestPathJail_RejectsCaseVariantArgKeys(t *testing.T) {
	spec := "version: 2\ntools:\n  read_file:\n    paths: {args: [path]}\n"
	def := core.ToolDef{Name: "read_file", Effect: core.EffectRead}
	for _, raw := range []string{
		`{"Path":"/etc/passwd"}`, `{"PATH":"/etc/passwd"}`, `{"path":"ok.txt","Path":"/etc/passwd"}`,
		`{"path":null}`, `{"path":{"a":1}}`, `{"path":true}`,
	} {
		if d, r := evalRaw(t, spec, "read_file", def, raw); d != policy.DecisionDeny || r != policy.ReasonBadArgs {
			t.Errorf("%s: got %v %q, want deny bad_args", raw, d, r)
		}
	}
	if d, r := evalRaw(t, spec, "read_file", def, `{"path":"ok.txt"}`); d != policy.DecisionAllow {
		t.Errorf("exact key denied: %s", r)
	}
}

func TestEgress_RejectsCaseVariantArgKeys(t *testing.T) {
	spec := "version: 2\ntools:\n  web_fetch:\n    egress: {args: [url, skink], allow_hosts: [api.example.com]}\n"
	def := core.ToolDef{Name: "web_fetch", Effect: core.EffectRead}
	for _, raw := range []string{
		`{"URL":"https://evil.example.org/"}`, `{"Url":"https://evil.example.org/"}`,
		`{"url":"https://api.example.com/","\u017f\u212ain\u212a":"x"}`, `{"\u017f\u212ain\u212a":"https://evil.example.org/"}`, `{"url":null}`, `{"url":5}`,
	} {
		if d, r := evalRaw(t, spec, "web_fetch", def, raw); d != policy.DecisionDeny || r != policy.ReasonBadArgs {
			t.Errorf("%s: got %v %q, want deny bad_args", raw, d, r)
		}
	}
	execSpec := "version: 2\ntools:\n  run_shell:\n    exec: {arg: command, allow: {ls: {}}}\n"
	edef := core.ToolDef{Name: "run_shell", Effect: core.EffectWriteInternal, Execution: true}
	id, prof, _ := execFixture(t)
	c := core.ToolCall{ID: "1", Name: "run_shell", Args: []byte(`{"command":"ls","Command":"ls"}`)}
	if d, r := policy.Evaluate(context.Background(), mustSpec(t, execSpec), policy.Env{TenantDir: t.TempDir()}, id, prof, edef, c, false); d != policy.DecisionDeny || r != policy.ReasonBadArgs {
		t.Errorf("exec case variant: got %v %q", d, r)
	}
}
