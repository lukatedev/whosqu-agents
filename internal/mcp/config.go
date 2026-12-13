package mcp

import (
	"encoding/hex"
	"fmt"
	"maps"
	"net/url"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/tools/safehttp"
)

// Server is one operator-approved server, as written under mcp.<name> in
// agent.yaml. Exactly one of Command (stdio) and URL (Streamable HTTP) is set.
type Server struct {
	// Command is the absolute path of the server binary. SHA256 pins it.
	Command string   `yaml:"command"`
	Args    []string `yaml:"args"`
	SHA256  string   `yaml:"sha256"`
	// Files pins further files the command loads (a script, a jar): path to
	// sha256.
	Files map[string]string `yaml:"files"`
	// Env is the whole environment of the process besides SecretEnv; nothing
	// is inherited.
	Env       map[string]string `yaml:"env"`
	SecretEnv map[string]string `yaml:"secret_env"` // variable to secret reference

	// URL is a public HTTP(S) endpoint.
	URL    string `yaml:"url"`
	Bearer string `yaml:"bearer"` // secret reference

	// Network lets a stdio helper reach the network (bwrap --share-net plus
	// read-only DNS/TLS files). Operator-level only: it lives in runtime.yaml,
	// which only an unscoped studio token can write. The engine does not filter
	// helper egress; enable it only for helpers that enforce their own host
	// allowlist. Default false: no network.
	Network bool `yaml:"network"`

	// Version, when set, must equal the version the server reports.
	Version string `yaml:"version"`
	// Manifest is the approved hash of the tool list (see Inspect). Without it
	// the server is blocked.
	Manifest string `yaml:"manifest"`
	// ReadTools are the tools the operator declares free of side effects. All
	// others are external effects.
	ReadTools []string `yaml:"read_tools"`
	// WriteTools declares write-sensitive tools. Other non-read tools are external.
	WriteTools []string `yaml:"write_tools"`
	// ExecutionTools declares host-execution tools (core.ToolDef.Execution):
	// their approvals are decided only by a live owner in a direct chat.
	ExecutionTools []string `yaml:"execution_tools"`
	// Caller adds the trusted _meta entry "whosqu/caller" (agent, profile,
	// principal, trust) to each call. NeedsCallerPhone permits phone and dir.
	NeedsCallerPhone []string      `yaml:"needs_caller_phone"`
	Caller           bool          `yaml:"caller"`
	Timeout          time.Duration `yaml:"timeout"` // per call; 30 s
	// MaxResultBytes caps the text of one result; 64 KiB.
	MaxResultBytes int `yaml:"max_result_bytes"`
}

const (
	defaultTimeout     = 30 * time.Second
	defaultResultBytes = 64 << 10
)

var validServer = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,31}$`)

// Validate checks the definition of the server called name. Manifest may be
// empty: the server is then only good for Inspect.
func (s Server) Validate(name string) error {
	fail := func(msg string) error { return fmt.Errorf("mcp: server %q: %s", name, msg) }
	if !validServer.MatchString(name) {
		return fail("name must use lowercase letters, digits and hyphens")
	}
	if (s.Command == "") == (s.URL == "") {
		return fail("set exactly one of command or url")
	}
	if s.Manifest != "" && !isSHA256(s.Manifest) {
		return fail("manifest must be a sha256 in hex")
	}
	for _, w := range s.WriteTools {
		if slices.Contains(s.ReadTools, w) {
			return fail(fmt.Sprintf("tool %q is in both read_tools and write_tools", w))
		}
	}
	if s.Timeout < 0 || s.MaxResultBytes < 0 {
		return fail("timeout and max_result_bytes cannot be negative")
	}
	if s.Command != "" {
		if s.Bearer != "" {
			return fail("bearer applies to url servers")
		}
		if !filepath.IsAbs(s.Command) {
			return fail("command must be an absolute path")
		}
		if s.SHA256 != "" && !isSHA256(s.SHA256) {
			return fail("sha256 must be in hex")
		}
		for path, sum := range s.Files {
			if path == s.Command || !filepath.IsAbs(path) || !isSHA256(sum) {
				return fail("files need absolute paths and a sha256")
			}
		}
		for k := range s.Env {
			if _, dup := s.SecretEnv[k]; dup || k == "" || strings.ContainsAny(k, "=\x00") {
				return fail("invalid or repeated environment variable")
			}
		}
		for k := range s.SecretEnv {
			if k == "" || strings.ContainsAny(k, "=\x00") {
				return fail("invalid environment variable")
			}
		}
		return nil
	}
	if s.Network {
		return fail("network applies to command servers")
	}
	if len(s.Args)+len(s.Env)+len(s.SecretEnv)+len(s.Files) > 0 || s.SHA256 != "" {
		return fail("args, env, files and sha256 apply to command servers")
	}
	if _, err := safehttp.ValidateURL(s.URL); err != nil {
		return fail(err.Error())
	}
	// A bearer token must never travel in clear text.
	if u, err := url.Parse(s.URL); s.Bearer != "" && (err != nil || u.Scheme != "https") {
		return fail("bearer requires an https url")
	}
	return nil
}

func isSHA256(s string) bool {
	b, err := hex.DecodeString(s)
	return err == nil && len(b) == 32
}

func (s Server) clone() Server {
	s.Args = slices.Clone(s.Args)
	s.Files = maps.Clone(s.Files)
	s.Env = maps.Clone(s.Env)
	s.SecretEnv = maps.Clone(s.SecretEnv)
	s.ReadTools = slices.Clone(s.ReadTools)
	s.WriteTools = slices.Clone(s.WriteTools)
	s.NeedsCallerPhone = slices.Clone(s.NeedsCallerPhone)
	s.ExecutionTools = slices.Clone(s.ExecutionTools)
	return s
}
