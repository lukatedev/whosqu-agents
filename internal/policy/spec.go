package policy

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"

	"go.yaml.in/yaml/v3"
)

// SpecVersion is the only supported policy.yaml schema version.
const SpecVersion = 2

// MaxSpecBytes bounds a policy.yaml file.
const MaxSpecBytes = 256 << 10

// Decision is the outcome of a PolicySpec evaluation. Its zero value is DecisionDeny (fail closed).
type Decision uint8

const (
	DecisionDeny Decision = iota
	DecisionAskHuman
	DecisionAllow
)

// String returns the YAML name of d; out-of-range values read as "deny".
func (d Decision) String() string {
	switch d {
	case DecisionAllow:
		return "allow"
	case DecisionAskHuman:
		return "ask_human"
	default:
		return "deny"
	}
}

// ParseDecision parses "allow", "ask_human" or "deny".
func ParseDecision(s string) (Decision, error) {
	switch s {
	case "allow":
		return DecisionAllow, nil
	case "ask_human":
		return DecisionAskHuman, nil
	case "deny":
		return DecisionDeny, nil
	}
	return DecisionDeny, fmt.Errorf("decision must be allow, ask_human or deny, got %q", s)
}

// Reason codes written to the audit log.
const (
	ReasonDefault        = "policy.default"
	ReasonToolRule       = "policy.tool_rule"
	ReasonNotAllowlisted = "policy.not_allowlisted"
	ReasonInvalidSpec    = "policy.invalid_spec"
	ReasonBadArgs        = "policy.bad_args"
	ReasonPathOutside    = "path.outside_root"
	ReasonPathForbidden  = "path.forbidden"
	ReasonPathSymlink    = "path.symlink"
	ReasonEgressHost     = "egress.host"
	ReasonEgressPort     = "egress.port"
	ReasonEgressPrivate  = "egress.private"
	ReasonEgressScheme   = "egress.scheme"
	ReasonQuotaTurn      = "quota.turn"
	ReasonQuotaHour      = "quota.hour"
	ReasonQuotaCost      = "quota.cost"
	ReasonTaint          = "taint.requires_hitl"
	// ReasonExecPrefix prefixes the exec.* codes of internal/policy/shellguard.
	ReasonExecPrefix = "exec."
	// ReasonExecNoRule asks a human for a host-execution tool whose rule has no exec section.
	ReasonExecNoRule = "exec.no_rule"
	// ReasonQuotaUnavailable fails closed when quota state or turn cost cannot be read.
	ReasonQuotaUnavailable = "quota.unavailable"
)

// Spec is agents/<tenant>/profiles/<profile>/policy.yaml. It can only restrict: it is applied to
// tools already in the profile allowlist and never widens the allowlist or the trust ceiling.
type Spec struct {
	Version         int                 `yaml:"version"`
	DefaultDecision string              `yaml:"default_decision"`
	Tools           map[string]ToolRule `yaml:"tools"`
}

// ToolRule is the per-tool section. Tools is keyed by exact tool name or "mcp:<server>:*".
type ToolRule struct {
	Decision string      `yaml:"decision"`
	Reason   string      `yaml:"reason"`
	Paths    *PathRule   `yaml:"paths"`
	Egress   *EgressRule `yaml:"egress"`
	Exec     *ExecRule   `yaml:"exec"`
	Quotas   *QuotaRule  `yaml:"quotas"`
}

// PathRule jails the named string arguments to Roots (relative to the tenant directory, below files/).
type PathRule struct {
	Args  []string `yaml:"args"`
	Roots []string `yaml:"roots"`
}

// EgressRule restricts the named URL arguments.
type EgressRule struct {
	Args       []string `yaml:"args"`
	AllowHosts []string `yaml:"allow_hosts"`
	AllowPorts []int    `yaml:"allow_ports"`
}

// ExecRule describes the argv allowlist of a command argument (enforced by shellguard.Check).
type ExecRule struct {
	Arg   string              `yaml:"arg"`
	Allow map[string]ExecFlag `yaml:"allow"`
}

// ExecFlag holds the per-binary flag denylist.
type ExecFlag struct {
	DenyFlags []string `yaml:"deny_flags"`
}

// QuotaRule caps tool usage. Zero means unlimited. Evaluate is pure
// and ignores quotas; assemble.PolicySpecHook enforces them.
type QuotaRule struct {
	MaxCallsPerTurn        int   `yaml:"max_calls_per_turn"`
	MaxCallsPerHour        int   `yaml:"max_calls_per_hour"`
	MaxCostMicroUSDPerTurn int64 `yaml:"max_cost_micro_usd_per_turn"`
}

var (
	reasonCode  = regexp.MustCompile(`^[a-z0-9_.]+$`)
	argName     = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]{0,63}$`)
	exactTool   = regexp.MustCompile(`^([a-z][a-z0-9_]{0,63}|mcp:[a-z0-9][a-z0-9_-]{0,63}:[A-Za-z0-9][A-Za-z0-9_.-]{0,127})$`)
	mcpPattern  = regexp.MustCompile(`^mcp:[a-z0-9][a-z0-9_-]{0,63}:\*$`)
	hostPattern = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
)

// ParseSpec strictly decodes and validates a policy.yaml payload. Unknown fields, a missing or
// unsupported version and every invalid value are errors.
func ParseSpec(data []byte) (*Spec, error) {
	if len(data) > MaxSpecBytes {
		return nil, fmt.Errorf("policy.yaml: larger than %d bytes", MaxSpecBytes)
	}
	var s Spec
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&s); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("policy.yaml: empty file (version: 2 is required)")
		}
		return nil, fmt.Errorf("policy.yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return nil, errors.New("policy.yaml: must contain exactly one document")
	}
	if s.Version != SpecVersion {
		return nil, fmt.Errorf("policy.yaml: version must be %d", SpecVersion)
	}
	if s.DefaultDecision == "" {
		s.DefaultDecision = "allow"
	}
	if _, err := ParseDecision(s.DefaultDecision); err != nil {
		return nil, fmt.Errorf("policy.yaml: default_decision: %w", err)
	}
	if len(s.Tools) > 256 {
		return nil, errors.New("policy.yaml: more than 256 tool rules")
	}
	for name, r := range s.Tools {
		if err := validateRule(name, &r); err != nil {
			return nil, fmt.Errorf("policy.yaml: tools[%q]: %w", name, err)
		}
		s.Tools[name] = r
	}
	return &s, nil
}

func validateRule(name string, r *ToolRule) error {
	if !exactTool.MatchString(name) && !mcpPattern.MatchString(name) {
		return errors.New("key must be an exact tool name or mcp:<server>:*")
	}
	if r.Decision != "" {
		if _, err := ParseDecision(r.Decision); err != nil {
			return err
		}
	}
	if r.Reason != "" && (len(r.Reason) > 64 || !reasonCode.MatchString(r.Reason)) {
		return errors.New("reason must match [a-z0-9_.]+ (at most 64)")
	}
	if p := r.Paths; p != nil {
		if err := validateArgs(p.Args); err != nil {
			return fmt.Errorf("paths.args: %w", err)
		}
		if len(p.Roots) == 0 {
			p.Roots = []string{"files"}
		}
		for i, root := range p.Roots {
			clean, ok := cleanRoot(root)
			if !ok {
				return fmt.Errorf("paths.roots: %q must be a relative directory at or below files", root)
			}
			p.Roots[i] = clean
		}
	}
	if e := r.Egress; e != nil {
		if err := validateArgs(e.Args); err != nil {
			return fmt.Errorf("egress.args: %w", err)
		}
		for i, h := range e.AllowHosts {
			h = strings.ToLower(h)
			if len(h) > 253 || !hostPattern.MatchString(h) || h == "*." {
				return fmt.Errorf("egress.allow_hosts: invalid host %q", h)
			}
			e.AllowHosts[i] = h
		}
		if len(e.AllowPorts) == 0 {
			e.AllowPorts = []int{443}
		}
		for _, p := range e.AllowPorts {
			if p < 1 || p > 65535 {
				return fmt.Errorf("egress.allow_ports: invalid port %d", p)
			}
		}
	}
	if x := r.Exec; x != nil {
		if !argName.MatchString(x.Arg) {
			return errors.New("exec.arg: invalid argument name")
		}
		if len(x.Allow) == 0 {
			return errors.New("exec.allow: at least one binary is required")
		}
		for bin := range x.Allow {
			if bin == "" || strings.ContainsAny(bin, "/\x00 ") {
				return fmt.Errorf("exec.allow: invalid argv0 %q (bare command names only)", bin)
			}
		}
	}
	if q := r.Quotas; q != nil && (q.MaxCallsPerTurn < 0 || q.MaxCallsPerHour < 0 || q.MaxCostMicroUSDPerTurn < 0) {
		return errors.New("quotas: values must not be negative")
	}
	return nil
}

func validateArgs(args []string) error {
	if len(args) == 0 || len(args) > 16 {
		return errors.New("between 1 and 16 argument names required")
	}
	for _, a := range args {
		if !argName.MatchString(a) {
			return fmt.Errorf("invalid argument name %q", a)
		}
	}
	return nil
}

// cleanRoot accepts "files" or a clean relative path below it.
func cleanRoot(root string) (string, bool) {
	if root == "" || strings.ContainsRune(root, 0) || strings.HasPrefix(root, "/") {
		return "", false
	}
	parts := strings.Split(root, "/")
	for _, p := range parts {
		if p == "" || p == "." || p == ".." {
			return "", false
		}
	}
	if parts[0] != "files" {
		return "", false
	}
	return strings.Join(parts, "/"), true
}

// DefaultSpec is the spec of a profile without policy.yaml: allow for allowlisted tools,
// plus the built-in floors of Evaluate (taint HITL, execution tools need a human).
func DefaultSpec() *Spec { return &Spec{Version: SpecVersion, DefaultDecision: "allow"} }

// DefaultDecisionValue returns the parsed default decision (allow when unset).
func (s *Spec) DefaultDecisionValue() Decision {
	d, err := ParseDecision(s.DefaultDecision)
	if err != nil {
		return DecisionDeny
	}
	return d
}

// RuleFor returns the rule for tool name: exact match first, then "mcp:<server>:*".
func (s *Spec) RuleFor(name string) (ToolRule, bool) {
	if r, ok := s.Tools[name]; ok {
		return r, true
	}
	if rest, ok := strings.CutPrefix(name, MCPPrefix); ok {
		if srv, _, ok := strings.Cut(rest, ":"); ok {
			if r, ok := s.Tools[MCPPrefix+srv+":*"]; ok {
				return r, true
			}
		}
	}
	return ToolRule{}, false
}
