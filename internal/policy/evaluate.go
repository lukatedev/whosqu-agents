package policy

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/policy/shellguard"
	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Env carries what Evaluate needs besides the call itself.
type Env struct {
	// TenantDir is the absolute agents/<tenant> directory that path roots are relative to.
	TenantDir string
}

// Evaluate applies spec to one tool call. It only restricts: a tool outside the profile
// allowlist is denied whatever the spec says, and a tainted turn calling an
// EffectExternal or EffectWriteSensitive tool is at least DecisionAskHuman. Precedence is
// deny > ask_human > allow. A nil spec is the permissive default of today's behaviour.
//
// A rule with exec runs the string argument exec.arg through shellguard.Check and denies with
// its exec.* code. A core.ToolDef.Execution tool whose rule has no exec section is at least
// DecisionAskHuman. Evaluate is pure: rule.Quotas is enforced by the caller (it needs state).
func Evaluate(ctx context.Context, spec *Spec, env Env, ident core.Identity, prof core.Profile, def core.ToolDef, call core.ToolCall, tainted bool) (Decision, string) {
	if err := ctx.Err(); err != nil {
		return DecisionDeny, ReasonBadArgs
	}
	if spec == nil {
		return DecisionAllow, ReasonDefault
	}
	if call.Name == "" || call.Name != def.Name || !AllowsTool(prof, def) {
		return DecisionDeny, ReasonNotAllowlisted
	}
	decision, reason := spec.DefaultDecisionValue(), ReasonDefault
	rule, ok := spec.RuleFor(def.Name)
	if ok {
		reason = ReasonToolRule
		if rule.Decision != "" {
			d, err := ParseDecision(rule.Decision)
			if err != nil {
				return DecisionDeny, ReasonInvalidSpec
			}
			decision = d
		}
		if rule.Reason != "" {
			reason = rule.Reason
		}
	}
	if decision == DecisionDeny {
		return DecisionDeny, reason
	}
	if ok {
		if d, r := checkArgs(rule, env, call); d == DecisionDeny {
			return d, r
		}
	}
	if def.Execution && (!ok || rule.Exec == nil) && decision == DecisionAllow {
		decision, reason = DecisionAskHuman, ReasonExecNoRule
	}
	if tainted || ident.EffectiveTrust() == core.TrustUntrusted {
		if def.Effect.RequiresApprovalWhenTainted() && decision == DecisionAllow {
			decision, reason = DecisionAskHuman, ReasonTaint
		}
	}
	return decision, reason
}

func checkArgs(rule ToolRule, env Env, call core.ToolCall) (Decision, string) {
	if rule.Paths == nil && rule.Egress == nil && rule.Exec == nil {
		return DecisionAllow, ""
	}
	var args map[string]json.RawMessage
	if len(call.Args) > 0 {
		if err := json.Unmarshal(call.Args, &args); err != nil {
			return DecisionDeny, ReasonBadArgs
		}
	}
	if keyCaseVariant(args, rule) {
		return DecisionDeny, ReasonBadArgs
	}
	if rule.Paths != nil {
		for _, name := range rule.Paths.Args {
			vals, err := stringArgs(args, name)
			if err != nil {
				return DecisionDeny, ReasonBadArgs
			}
			for _, v := range vals {
				if reason := checkPath(env.TenantDir, rule.Paths.Roots, v); reason != "" {
					return DecisionDeny, reason
				}
			}
		}
	}
	if rule.Egress != nil {
		allow := safehttp.Allowlist{Hosts: rule.Egress.AllowHosts, Ports: rule.Egress.AllowPorts}
		for _, name := range rule.Egress.Args {
			vals, err := stringArgs(args, name)
			if err != nil {
				return DecisionDeny, ReasonBadArgs
			}
			for _, v := range vals {
				if reason := checkEgress(allow, v); reason != "" {
					return DecisionDeny, reason
				}
			}
		}
	}
	if rule.Exec != nil {
		var command string
		raw, present := args[rule.Exec.Arg]
		if !present || json.Unmarshal(raw, &command) != nil {
			return DecisionDeny, ReasonBadArgs
		}
		rules := make(shellguard.Rules, len(rule.Exec.Allow))
		for bin, fl := range rule.Exec.Allow {
			rules[bin] = shellguard.Rule{DenyFlags: fl.DenyFlags}
		}
		if _, code, err := shellguard.Check(command, rules); err != nil {
			if !strings.HasPrefix(code, ReasonExecPrefix) {
				code = ReasonBadArgs
			}
			return DecisionDeny, code
		}
	}
	return DecisionAllow, ""
}

// keyCaseVariant reports a top-level key that equals a governed argument name only under case
// folding: Go's JSON decoding in tools is case-insensitive, so such a key would reach the tool
// while this policy looked at the exact key and saw nothing.
func keyCaseVariant(args map[string]json.RawMessage, rule ToolRule) bool {
	var names []string
	if rule.Paths != nil {
		names = append(names, rule.Paths.Args...)
	}
	if rule.Egress != nil {
		names = append(names, rule.Egress.Args...)
	}
	if rule.Exec != nil {
		names = append(names, rule.Exec.Arg)
	}
	for key := range args {
		for _, name := range names {
			if key != name && strings.EqualFold(key, name) {
				return true
			}
		}
	}
	return false
}

// stringArgs returns the string (or array of strings) value of an argument; an absent argument
// yields nothing, any other type is an error.
func stringArgs(args map[string]json.RawMessage, name string) ([]string, error) {
	raw, ok := args[name]
	if !ok {
		return nil, nil
	}
	if string(raw) == "null" {
		return nil, errors.New("argument is null")
	}
	var one string
	if err := json.Unmarshal(raw, &one); err == nil {
		return []string{one}, nil
	}
	var many []string
	if err := json.Unmarshal(raw, &many); err == nil {
		return many, nil
	}
	return nil, errors.New("argument is not a string")
}

func checkEgress(allow safehttp.Allowlist, raw string) string {
	u, err := safehttp.ValidateURL(raw)
	if err != nil {
		return ReasonEgressScheme
	}
	switch err := allow.Check(u); {
	case err == nil:
		return ""
	case errors.Is(err, safehttp.ErrPrivateAddress):
		return ReasonEgressPrivate
	case errors.Is(err, safehttp.ErrPortNotAllowed):
		return ReasonEgressPort
	default:
		return ReasonEgressHost
	}
}

// forbiddenPatterns match lower-cased path components that are never reachable.
var forbiddenPatterns = []string{
	".env", ".env.*", "id_rsa*", "id_ed25519*", "id_ecdsa*", "*.pem", "*.key", "secrets.age",
	"*.age", "*.db", "*.db-*", "*.sqlite*", "authorized_keys", "known_hosts", ".ssh",
}

func forbiddenComponent(c string) bool {
	c = strings.ToLower(c)
	for _, p := range forbiddenPatterns {
		if ok, _ := path.Match(p, c); ok {
			return true
		}
	}
	return false
}

// checkPath jails raw below one of roots (relative to tenantDir). It returns "" when allowed.
func checkPath(tenantDir string, roots []string, raw string) string {
	if raw == "" || strings.ContainsRune(raw, 0) || tenantDir == "" || len(roots) == 0 {
		return ReasonPathOutside
	}
	for _, part := range strings.Split(filepath.ToSlash(raw), "/") {
		if part == ".." {
			return ReasonPathOutside
		}
	}
	tenantAbs, err := filepath.Abs(tenantDir)
	if err != nil {
		return ReasonPathOutside
	}
	cand := raw
	if !filepath.IsAbs(cand) {
		cand = filepath.Join(tenantAbs, filepath.FromSlash(roots[0]), cand)
	}
	cand, err = filepath.Abs(cand)
	if err != nil {
		return ReasonPathOutside
	}
	inRoot := false
	for _, r := range roots {
		rootAbs := filepath.Join(tenantAbs, filepath.FromSlash(r))
		if cand == rootAbs || strings.HasPrefix(cand, rootAbs+string(filepath.Separator)) {
			inRoot = true
			break
		}
	}
	if !inRoot {
		return ReasonPathOutside
	}
	rel, err := filepath.Rel(tenantAbs, cand)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ReasonPathOutside
	}
	parts := strings.Split(rel, string(filepath.Separator))
	for _, c := range parts {
		if forbiddenComponent(c) {
			return ReasonPathForbidden
		}
	}
	return symlinkReason(tenantAbs, parts)
}

// symlinkReason walks the existing components below the tenant directory through an os.Root and
// refuses any symlink; components that do not exist yet (a file about to be created) are fine.
func symlinkReason(tenantAbs string, parts []string) string {
	root, err := os.OpenRoot(tenantAbs)
	if err != nil {
		return ReasonPathOutside
	}
	defer root.Close()
	for i := range parts {
		sub := filepath.Join(parts[:i+1]...)
		info, err := root.Lstat(sub)
		if errors.Is(err, os.ErrNotExist) {
			return ""
		}
		if err != nil {
			return ReasonPathOutside
		}
		if info.Mode()&os.ModeSymlink != 0 {
			return ReasonPathSymlink
		}
	}
	// Defence in depth: the fully resolved path must still be below the real tenant directory.
	realTenant, err1 := filepath.EvalSymlinks(tenantAbs)
	realCand, err2 := filepath.EvalSymlinks(filepath.Join(tenantAbs, filepath.Join(parts...)))
	if err1 != nil || err2 != nil {
		return ReasonPathOutside
	}
	if !strings.HasPrefix(realCand, realTenant+string(filepath.Separator)) {
		return ReasonPathOutside
	}
	return ""
}
