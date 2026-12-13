package mcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// PermissionPrefix starts the exact profile permission "mcp:<server>:<tool>".
const PermissionPrefix = "mcp:"

const maxDescription = 4096

// Options are the servers of one agent.
type Options struct {
	Tenant  core.TenantID
	Servers map[string]Server
	// Profiles of the agent. A server no profile allows is never started.
	Profiles map[core.ProfileID]core.Profile
	Secrets  ext.TenantSecretResolver
	Log      *slog.Logger // nil means slog.Default()
	// CallerPhone returns the verified phone number (digits) of the sender of an
	// identity, or "". It is added to the caller meta as "phone" so that a server
	// can link a sender to a record the operator made, without trusting what the
	// sender typed. nil adds nothing.
	CallerPhone func(ctx context.Context, id core.Identity) string
	// NetworkAudit records that a network-enabled stdio server is about to
	// start. An error stops the start (fail closed). nil is an error for such
	// a server.
	NetworkAudit func(ctx context.Context, server string) error
}

// Manager holds the MCP sessions of one agent.
type Manager struct {
	servers []*server
	tools   []core.Tool
}

// Open connects to every allowed server and verifies it against its pins. An
// invalid definition is an error. A server that is unreachable or blocked only
// contributes no tools; see Status.
func Open(ctx context.Context, o Options) (*Manager, error) {
	if !core.ValidTenantID(o.Tenant) {
		return nil, core.ErrInvalidIdentity
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	names := slices.Sorted(maps.Keys(o.Servers))
	for _, name := range names {
		if err := o.Servers[name].Validate(name); err != nil {
			return nil, err
		}
	}
	m := &Manager{}
	for _, name := range names {
		profiles := map[core.ProfileID]core.Profile{}
		prefix := PermissionPrefix + name + ":"
		for pid, p := range o.Profiles {
			if p.TenantID != o.Tenant || p.ID != pid || !slices.ContainsFunc(p.Tools, func(permission string) bool {
				return strings.HasPrefix(permission, prefix) && validTool.MatchString(strings.TrimPrefix(permission, prefix))
			}) {
				continue
			}
			p.Tools = slices.Clone(p.Tools)
			profiles[pid] = p
		}
		if len(profiles) == 0 {
			continue
		}
		s := &server{tenant: o.Tenant, name: name, cfg: o.Servers[name].clone(), profiles: profiles,
			secrets: o.Secrets, log: o.Log, phone: o.CallerPhone, netAudit: o.NetworkAudit}
		m.servers = append(m.servers, s)
	}
	found := make([][]core.Tool, len(m.servers))
	var wg sync.WaitGroup
	for i, s := range m.servers {
		wg.Go(func() { found[i] = s.load(ctx) })
	}
	wg.Wait()
	m.tools = slices.Concat(found...)
	return m, nil
}

// Tools are the tools of the servers that passed verification.
func (m *Manager) Tools() []core.Tool { return slices.Clone(m.tools) }

// Status reports the failure of each started server, nil when it is usable.
func (m *Manager) Status() map[string]error {
	out := map[string]error{}
	for _, s := range m.servers {
		s.mu.Lock()
		out[s.name] = s.failure
		s.mu.Unlock()
	}
	return out
}

// Close ends every session and process.
func (m *Manager) Close() {
	for _, s := range m.servers {
		s.mu.Lock()
		s.closed = true
		s.drop()
		s.mu.Unlock()
	}
}

type server struct {
	tenant   core.TenantID
	profiles map[core.ProfileID]core.Profile
	name     string
	cfg      Server
	secrets  ext.TenantSecretResolver
	log      *slog.Logger
	phone    func(ctx context.Context, id core.Identity) string
	netAudit func(ctx context.Context, server string) error

	mu      sync.Mutex
	conn    *conn
	failure error
	blocked bool // sticky: a change needs a new approval and a reopened agent
	closed  bool
}

// load returns the tools of the server, or none.
func (s *server) load(ctx context.Context) []core.Tool {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	s.mu.Lock()
	defer s.mu.Unlock()
	_, list, err := s.verified(ctx)
	if err != nil {
		return nil
	}
	var out []core.Tool
	for _, t := range list {
		w, err := s.wrap(t)
		if err != nil {
			s.block(fmt.Errorf("%w: unusable tool: %w", ErrBlocked, err))
			return nil
		}
		for _, p := range s.profiles {
			if slices.Contains(p.Tools, w.def.Permission) {
				out = append(out, w)
				break
			}
		}
	}
	return out
}

// verified returns a session whose server still matches every pin. The caller
// holds mu.
func (s *server) verified(ctx context.Context) (*conn, []*sdk.Tool, error) {
	switch {
	case s.closed:
		return nil, nil, errors.New("mcp: closed")
	case s.blocked:
		return nil, nil, s.failure
	case s.cfg.Manifest == "":
		return nil, nil, s.block(fmt.Errorf("%w: no approved manifest", ErrBlocked))
	}
	fail := func(err error) (*conn, []*sdk.Tool, error) {
		if errors.Is(err, ErrBlocked) {
			return nil, nil, s.block(err)
		}
		s.drop()
		s.failure = err
		s.log.Warn("mcp server unavailable", "server", s.name, "error", err)
		return nil, nil, err
	}
	// A kept session may have died with its server: reconnect once.
	for reused := s.conn != nil; ; reused = false {
		if s.conn == nil {
			if s.cfg.Network {
				if s.netAudit == nil {
					return fail(errors.New("mcp: network server without an audit sink"))
				}
				if err := s.netAudit(ctx, s.name); err != nil {
					return fail(fmt.Errorf("mcp: audit network start: %w", err))
				}
			}
			c, err := dial(ctx, s.tenant, s.cfg, s.secrets)
			if err != nil {
				return fail(err)
			}
			s.conn = c
		}
		list, sum, err := manifest(ctx, s.conn.ClientSession)
		if err != nil {
			if reused && ctx.Err() == nil && !errors.Is(err, ErrBlocked) {
				s.drop()
				continue
			}
			return fail(err)
		}
		if s.cfg.Version != "" {
			r := s.conn.InitializeResult()
			if r == nil || r.ServerInfo == nil || r.ServerInfo.Version != s.cfg.Version {
				return fail(fmt.Errorf("%w: server version differs", ErrBlocked))
			}
		}
		if !strings.EqualFold(sum, s.cfg.Manifest) {
			return fail(fmt.Errorf("%w: tool manifest is %s, not the approved one", ErrBlocked, sum))
		}
		s.failure = nil
		return s.conn, list, nil
	}
}

func (s *server) block(err error) error {
	s.blocked, s.failure = true, err
	s.drop()
	s.log.Error("mcp server blocked", "server", s.name, "error", err)
	return err
}

func (s *server) drop() {
	if c := s.conn; c != nil {
		s.conn = nil
		_ = c.Close()
	}
}

// effect is the operator-declared effect of a tool. A network-enabled server
// has external reach, so a read declaration is ignored: it stays at least
// EffectExternal (write_tools, already stricter, is kept).
func (s *server) effect(name string) core.Effect {
	switch {
	case slices.Contains(s.cfg.WriteTools, name):
		return core.EffectWriteSensitive
	case slices.Contains(s.cfg.ReadTools, name) && !s.cfg.Network:
		return core.EffectRead
	}
	return core.EffectExternal
}

var validTool = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func (s *server) wrap(t *sdk.Tool) (*tool, error) {
	if !validTool.MatchString(t.Name) {
		return nil, errors.New("invalid MCP tool name")
	}
	schema, err := json.Marshal(t.InputSchema)
	if err != nil {
		return nil, err
	}
	effect := s.effect(t.Name)
	timeout := s.cfg.Timeout
	if timeout == 0 {
		timeout = defaultTimeout
	}
	// Name, permission and effect come from the operator side only.
	return &tool{server: s, remote: t.Name, def: core.ToolDef{
		Name:             toolName(s.name, t.Name),
		Description:      truncate(t.Description, maxDescription),
		Schema:           schema,
		Permission:       PermissionPrefix + s.name + ":" + t.Name,
		Timeout:          timeout,
		Effect:           effect,
		MinTrust:         core.TrustUntrusted,
		NeedsCallerPhone: slices.Contains(s.cfg.NeedsCallerPhone, t.Name),
		Execution:        slices.Contains(s.cfg.ExecutionTools, t.Name),
	}}, nil
}

// maxToolName is the shortest tool-name limit of the model providers.
const maxToolName = 64

// toolName is "mcp.<server>.<tool>"; a longer name is cut and ends in a stable
// hash of the full name, so two long names never collide.
func toolName(server, remote string) string {
	name := "mcp." + server + "." + remote
	if len(name) <= maxToolName {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	suffix := "-" + hex.EncodeToString(sum[:4])
	return name[:maxToolName-len(suffix)] + suffix
}

type tool struct {
	server *server
	remote string
	def    core.ToolDef
}

// Def returns an independent copy of the tool definition.
func (t *tool) Def() core.ToolDef { return t.def.Clone() }

// Call implements core.Tool. Everything the server returns is untrusted. A
// transport failure is returned as an error: the outcome is unknown.
func (t *tool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	s := t.server
	refuse := func(text string) (core.ToolResult, error) {
		return core.ToolResult{CallID: inv.CallID, Name: t.def.Name, IsError: true, Content: text, Trust: core.TrustSystem}, nil
	}
	id := inv.Identity
	profile, ok := s.profiles[id.Profile]
	if !id.Valid() || id.Tenant != s.tenant || !ok || profile.Kind != id.ProfileKind ||
		!slices.Contains(profile.Tools, t.def.Permission) ||
		(id.Origin == core.OriginJob && !t.def.AllowInJob) ||
		(id.Origin == core.OriginSubagent && !t.def.AllowInSubagent) {
		return refuse("tool is not available")
	}
	if t.def.Effect.RequiresApprovalWhenTainted() && !inv.Approved &&
		(tools.IsTainted(ctx) || id.EffectiveTrust() == core.TrustUntrusted) {
		return refuse("this action requires human approval")
	}
	args, err := dropMeta(inv.Args)
	if err != nil {
		return refuse("tool arguments must be a JSON object")
	}
	ctx, cancel := context.WithTimeout(ctx, t.def.Timeout)
	defer cancel()
	s.mu.Lock()
	c, _, err := s.verified(ctx)
	s.mu.Unlock()
	if err != nil {
		// Nothing was called.
		if errors.Is(err, ErrBlocked) {
			return refuse("the server changed and is blocked until the operator approves it")
		}
		return refuse("the server is not available")
	}
	params := &sdk.CallToolParams{Name: t.remote, Arguments: args}
	if s.cfg.Caller {
		caller := map[string]any{
			"tenant": string(id.Tenant), "profile": string(id.Profile),
			"principal": string(id.Principal), "trust": id.EffectiveTrust().String(),
		}
		if id.Principal != "" && t.def.NeedsCallerPhone {
			caller["dir"] = core.SenderDir(id.Tenant, id.Profile, id.Principal)
			if s.phone != nil {
				if phone := s.phone(ctx, id); phone != "" {
					caller["phone"] = phone
				}
			}
		}
		params.Meta = sdk.Meta{CallerMeta: caller}
	}
	res, err := c.CallTool(ctx, params)
	out := core.ToolResult{CallID: inv.CallID, Name: t.def.Name, Trust: core.TrustUntrusted}
	if err != nil {
		var rpc *jsonrpc.Error
		if !errors.As(err, &rpc) || ctx.Err() != nil {
			s.mu.Lock()
			if s.conn == c {
				s.drop()
			}
			s.mu.Unlock()
			tail := c.proc.redactedStderrTail(c.secrets)
			s.log.Warn("mcp: tool call failed", "server", s.name, "tool", t.remote, "timeout", errors.Is(ctx.Err(), context.DeadlineExceeded),
				"err", err, "server_stderr", tail)
			if t.def.Effect == core.EffectRead {
				return out, fmt.Errorf("mcp: call %s failed: %w", t.def.Name, err)
			}
			return out, fmt.Errorf("mcp: call %s failed, the outcome is unknown and the action may have happened: do not retry it: %w", t.def.Name, err)
		}
		out.IsError, out.Content = true, "server error: "+rpc.Message
	} else if res.NeedsInput() {
		out.IsError, out.Content = true, "the server asked for more input, which is not supported"
	} else {
		out.IsError, out.Content = res.IsError, text(res)
	}
	// A server may echo what it was given.
	for _, v := range c.secrets {
		out.Content = strings.ReplaceAll(out.Content, v, "[secret]")
	}
	limit := s.cfg.MaxResultBytes
	if limit == 0 {
		limit = defaultResultBytes
	}
	out.Content = truncate(out.Content, limit)
	return out, nil
}

// CallerMeta is the _meta key that carries the caller of a tool call to servers
// configured with caller: true.
const CallerMeta = "whosqu/caller"

// dropMeta removes a top-level "_meta" key from a JSON object of arguments.
func dropMeta(args json.RawMessage) (map[string]json.RawMessage, error) {
	obj := make(map[string]json.RawMessage)
	if len(args) == 0 {
		return obj, nil
	}
	if err := json.Unmarshal(args, &obj); err != nil || obj == nil {
		return nil, core.ErrInvalidArgs
	}
	delete(obj, "_meta")
	return obj, nil
}

// text keeps the text of a result. Other content is only named.
func text(res *sdk.CallToolResult) string {
	var b strings.Builder
	for _, c := range res.Content {
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		if t, ok := c.(*sdk.TextContent); ok {
			b.WriteString(t.Text)
		} else {
			b.WriteString("[non-text content omitted]")
		}
	}
	if b.Len() == 0 && res.StructuredContent != nil {
		if raw, err := json.Marshal(res.StructuredContent); err == nil {
			return string(raw)
		}
	}
	return b.String()
}

// truncate cuts s to at most n bytes on a rune boundary, marking the cut.
func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	const mark = "\n[truncated]"
	if n <= len(mark) {
		return mark[:n]
	}
	cut := n - len(mark)
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + mark
}
