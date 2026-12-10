// Package tools stores immutable tool definitions and scopes them to each turn.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Registry is safe to register and query concurrently. The zero value is ready to use.
type Registry struct {
	mu     sync.RWMutex
	byName map[string]entry
}

type entry struct {
	def  core.ToolDef
	tool core.Tool
}

var _ core.Registry = (*Registry)(nil)
var _ ext.ToolCatalog = (*Registry)(nil)

func New() *Registry { return &Registry{} }

func (r *Registry) Register(t core.Tool) error {
	if t == nil {
		return fmt.Errorf("tools: nil tool")
	}
	d := t.Def().Clone()
	if d.Name == "" || !d.MinTrust.Valid() || !d.Effect.Valid() ||
		(len(d.Schema) != 0 && !json.Valid(d.Schema)) {
		return fmt.Errorf("tools: invalid definition for %q", d.Name)
	}
	if strings.HasPrefix(d.Name, "mcp:") {
		server, name, ok := strings.Cut(strings.TrimPrefix(d.Name, "mcp:"), ":")
		if !ok || server == "" || name == "" || strings.ContainsAny(name, ":*") ||
			strings.Contains(server, "*") || d.Permission != d.Name {
			return fmt.Errorf("tools: invalid MCP permission for %q", d.Name)
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.byName[d.Name]; exists {
		return fmt.Errorf("tools: duplicate tool %q: %w", d.Name, core.ErrConflict)
	}
	if r.byName == nil {
		r.byName = make(map[string]entry)
	}
	r.byName[d.Name] = entry{def: d, tool: t}
	return nil
}

func (r *Registry) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.byName))
	for name := range r.byName {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

// Allows applies the identity, allowlist, trust and origin constraints to one tool.
func Allows(id core.Identity, p core.Profile, d core.ToolDef) bool {
	if !id.Valid() || id.Tenant != p.TenantID || id.Profile != p.ID || id.ProfileKind != p.Kind ||
		d.Name == "" || !d.MinTrust.Valid() || !d.Effect.Valid() || id.EffectiveTrust() < d.MinTrust {
		return false
	}
	permission := d.Permission
	if permission == "" {
		permission = d.Name
	}
	if !slices.Contains(p.Tools, permission) {
		return false
	}
	switch id.Origin {
	case core.OriginSubagent:
		switch d.Name {
		case "chat_import_read", "ask_user", "memory_pending":
			return false
		}
		return d.AllowInSubagent && !d.AlwaysApprove && d.Effect == core.EffectRead
	case core.OriginJob:
		return d.AllowInJob && !d.AlwaysApprove
	default:
		return true
	}
}

// Def returns the registered definition of name without any identity scoping. It exists for
// read-only inspection (policy simulation), never for authorising a call.
func (r *Registry) Def(name string) (core.ToolDef, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.byName[name]
	if !ok {
		return core.ToolDef{}, false
	}
	return e.def.Clone(), true
}

func (r *Registry) Get(id core.Identity, p core.Profile, name string) (core.Tool, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	e, ok := r.byName[name]
	if !ok || !Allows(id, p, e.def) {
		return nil, false
	}
	if validator, ok := e.tool.(argumentValidator); ok {
		return validatedEntry{entry: e, argumentValidator: validator}, true
	}
	return e, true
}

type argumentValidator interface {
	Validate(json.RawMessage) error
}

type validatedEntry struct {
	entry
	argumentValidator
}

func (e entry) Def() core.ToolDef { return e.def.Clone() }

func (e entry) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	return e.tool.Call(ctx, inv)
}

func (r *Registry) DefsFor(id core.Identity, p core.Profile, tainted bool) []core.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	defs := make([]core.ToolDef, 0, len(r.byName))
	for _, e := range r.byName {
		d := e.def
		if Allows(id, p, d) && !((tainted || id.EffectiveTrust() == core.TrustUntrusted) &&
			id.Origin == core.OriginJob && d.Effect.RequiresApprovalWhenTainted()) {
			defs = append(defs, d.Clone())
		}
	}
	slices.SortFunc(defs, func(a, b core.ToolDef) int { return strings.Compare(a.Name, b.Name) })
	return defs
}
