package policy_test

import (
	"context"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func execFixture(t *testing.T) (core.Identity, core.Profile, core.ToolDef) {
	t.Helper()
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Tools: []string{"run_shell", "ask_human"}}
	id, err := core.NewIdentity(tenant, prof, "p-1", core.TrustOwner, core.OriginDirect, "c-1", "t-1")
	if err != nil {
		t.Fatal(err)
	}
	return id, prof, core.ToolDef{Name: "run_shell", Effect: core.EffectWriteInternal, Execution: true}
}

const execSpec = "version: 2\ntools:\n  run_shell:\n    exec:\n      arg: command\n      allow:\n        git: {deny_flags: [--no-pager]}\n        ls: {}\n"

func TestPolicySpec_ExecRejectsShellInjection(t *testing.T) {
	id, prof, def := execFixture(t)
	spec := mustSpec(t, execSpec)
	run := func(args map[string]any) (policy.Decision, string) {
		return policy.Evaluate(context.Background(), spec, policy.Env{TenantDir: t.TempDir()}, id, prof, def, call("run_shell", args), false)
	}
	if d, r := run(map[string]any{"command": "ls -la"}); d != policy.DecisionAllow {
		t.Fatalf("plain allowed command: %v %s", d, r)
	}
	denied := map[string]struct {
		args map[string]any
		code string
	}{
		"chain":        {map[string]any{"command": "ls; rm -rf /"}, "exec.construct"},
		"pipe":         {map[string]any{"command": "ls | sh"}, "exec.construct"},
		"subshell":     {map[string]any{"command": "ls $(id)"}, "exec.expansion"},
		"backtick":     {map[string]any{"command": "ls `id`"}, "exec.expansion"},
		"redirect":     {map[string]any{"command": "ls > /etc/passwd"}, "exec.construct"},
		"not listed":   {map[string]any{"command": "curl http://x"}, "exec.argv0"},
		"shell":        {map[string]any{"command": "bash -c id"}, "exec.argv0"},
		"denied flag":  {map[string]any{"command": "git --no-pager log"}, "exec.flag"},
		"builtin flag": {map[string]any{"command": "git -c core.pager=x log"}, "exec.flag"},
		"missing arg":  {map[string]any{"other": "ls"}, policy.ReasonBadArgs},
		"non-string":   {map[string]any{"command": []string{"ls"}}, policy.ReasonBadArgs},
	}
	for name, c := range denied {
		d, r := run(c.args)
		if d != policy.DecisionDeny || r != c.code {
			t.Errorf("%s: got %v %q, want deny %q", name, d, r, c.code)
		}
	}
}

func TestPolicySpec_ExecutionToolWithoutExecRuleNeedsHITL(t *testing.T) {
	id, prof, def := execFixture(t)
	for name, spec := range map[string]*policy.Spec{
		"default spec": policy.DefaultSpec(),
		"no rule":      mustSpec(t, "version: 2\n"),
		"rule no exec": mustSpec(t, "version: 2\ntools:\n  run_shell: {decision: allow}\n"),
	} {
		d, r := policy.Evaluate(context.Background(), spec, policy.Env{}, id, prof, def, call("run_shell", map[string]any{"command": "ls"}), false)
		if d != policy.DecisionAskHuman || !strings.HasPrefix(r, "exec.") {
			t.Errorf("%s: got %v %q, want ask_human exec.*", name, d, r)
		}
	}
	// ask_human is never a stronger allow than an explicit deny.
	deny := mustSpec(t, "version: 2\ntools:\n  run_shell: {decision: deny}\n")
	if d, _ := policy.Evaluate(context.Background(), deny, policy.Env{}, id, prof, def, call("run_shell", nil), false); d != policy.DecisionDeny {
		t.Fatalf("explicit deny weakened to %v", d)
	}
	// A non-execution tool is untouched.
	read := core.ToolDef{Name: "ask_human", Effect: core.EffectRead}
	if d, _ := policy.Evaluate(context.Background(), policy.DefaultSpec(), policy.Env{}, id, prof, read, call("ask_human", nil), false); d != policy.DecisionAllow {
		t.Fatalf("non-execution tool got %v", d)
	}
}
