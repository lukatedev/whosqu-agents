// Package builtin holds the tools compiled into the engine. Each tool permission
// is its name, so a profile lists the tools it may use. Identity always comes
// from the invocation.
package builtin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/skills"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Knowledge is what the knowledge base tools need.
type Knowledge interface {
	Search(ctx context.Context, id core.Identity, query string, limit int) ([]rag.Hit, error)
	Read(ctx context.Context, id core.Identity, chunkID string) (rag.Hit, error)
}

// Chats is what the chat import tools need.
type Chats interface {
	ReadChat(ctx context.Context, id core.Identity, name string, lines int) (rag.ChatPage, error)
	MarkChat(ctx context.Context, id core.Identity, name, sha string, line int) error
}

// Skills is what load_skill needs.
type Skills interface {
	Load(profile core.ProfileID, name string) (skills.Skill, error)
}

// Escalator hands a conversation to a person chosen by the operator.
type Escalator interface {
	Escalate(ctx context.Context, id core.Identity, reason, summary string) error
}

// Deps are the pieces of one agent. A tool is registered only when what it needs
// is present.
type Deps struct {
	Tenant    core.TenantID
	CopyGuard *tools.CopyGuard
	AskPoll   func(context.Context, core.Identity, string, []string) (bool, error)
	// DB is agent.db, read to know whether untrusted content is in context. It is
	// required with Memory.
	DB        *sql.DB
	Memory    memory.Store
	Knowledge Knowledge
	Chats     Chats
	Scheduler scheduler.Scheduler
	Location  *time.Location // agent time zone; nil means UTC
	Skills    Skills
	Escalator Escalator
	Fetcher   *Fetcher
	// Gateway and Profiles enable web_search. SearXNG takes precedence over grounding.
	Gateway  ext.Gateway
	Profiles map[core.ProfileID]core.Profile
	SearXNG  *SearXNG
	// SearchFallback lets web_search send the query to Gemini grounding when the
	// configured SearXNG fails or finds nothing. Off by default: the query would
	// leave the private search service and cost money.
	SearchFallback bool
	// Outbound enables send_message and send_file; nil leaves them out.
	Outbound *Outbound
	// Media enables find_media and send_media; nil leaves them out.
	Media *Media
	// Payments enables payment_proof_submit; nil leaves it out. It needs DB.
	Payments *Payments
	// Orders enables the order, appointment and suggest_related tools; nil leaves them out. It needs DB.
	Orders *Orders
}

// Register adds the built-in tools to the registry of an agent.
func Register(r core.Registry, d Deps) error {
	all, err := Tools(d)
	if err != nil {
		return err
	}
	for _, t := range all {
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// Tools returns the tools the dependencies allow.
func Tools(d Deps) ([]core.Tool, error) {
	if !core.ValidTenantID(d.Tenant) {
		return nil, core.ErrInvalidTenantID
	}
	if d.Location == nil {
		d.Location = time.UTC
	}
	out := []core.Tool{askUser(d)}
	if d.DB != nil {
		out = append(out, historyTool(d))
	}
	if d.Memory != nil {
		if d.DB == nil {
			return nil, errors.New("builtin: memory tools need the database")
		}
		out = append(out, memoryTools(d)...)
	}
	if d.Knowledge != nil {
		out = append(out, knowledgeTools(d)...)
	}
	if d.Chats != nil {
		out = append(out, chatTools(d)...)
	}
	if d.Scheduler != nil {
		out = append(out, taskTools(d)...)
	}
	if d.Skills != nil {
		out = append(out, skillTool(d))
	}
	if d.Escalator != nil {
		out = append(out, escalateTool(d))
	}
	if d.Fetcher != nil {
		out = append(out, fetchTool(d))
	}
	if (d.Gateway != nil || d.SearXNG != nil) && d.Profiles != nil {
		out = append(out, searchTool(d))
	}
	if d.Outbound != nil {
		out = append(out, outboundTools(d)...)
	}
	out = append(out, mediaTools(d)...)
	if d.Payments != nil && d.Payments.Config != nil && d.DB != nil {
		out = append(out, paymentTools(d)...)
	}
	if d.Orders != nil && d.DB != nil {
		out = append(out, orderTools(d)...)
	}
	if d.DB != nil {
		out = append(out, ownerExecTools(d)...)
	}
	for i, tl := range out {
		builtin := tl.(tool)
		builtin.tenant = d.Tenant
		builtin.db = d.DB
		out[i] = builtin
	}
	return out, nil
}

// answer is what a tool body returns.
type answer struct {
	value any // marshalled to JSON unless it is a string
	trust core.Trust
}

// ok is a statement made by the engine itself.
func ok(v any) (answer, error) { return answer{v, core.TrustSystem}, nil }

type tool struct {
	tenant core.TenantID
	db     *sql.DB
	def    core.ToolDef
	run    func(ctx context.Context, inv core.Invocation) (answer, error)
}

func (t tool) Def() core.ToolDef { return t.def.Clone() }

// expected are the failures the model is told about. Anything else is an engine
// failure.
var expected = []error{
	memory.ErrNotFound, memory.ErrNeedsApproval, memory.ErrForbidden, memory.ErrConflict, memory.ErrInvalid,
	rag.ErrNotFound, rag.ErrForbidden, rag.ErrInvalid,
	scheduler.ErrInvalid, scheduler.ErrNotFound, scheduler.ErrRecursive, skills.ErrNotFound, errWeb, errInput,
	core.ErrQuotaExceeded, core.ErrBudgetExceeded, core.ErrRateLimited, errOutbound, outbound.ErrDenied, outbound.ErrNotFound, outbound.ErrTooLarge, outbound.ErrType, outbound.ErrSender,
	payments.ErrInvalid, orders.ErrInvalid, orders.ErrNotFound,
}

var errInput = errors.New("invalid input")

func (t tool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	res := core.ToolResult{CallID: inv.CallID, Name: t.def.Name, Trust: core.TrustSystem}
	id := inv.Identity
	if !id.Valid() || id.Tenant != t.tenant || id.EffectiveTrust() < t.def.MinTrust ||
		(id.Origin == core.OriginJob && !t.def.AllowInJob) ||
		(id.Origin == core.OriginSubagent && (!t.def.AllowInSubagent || t.def.Effect != core.EffectRead)) {
		return res, core.ErrPermissionDenied
	}
	if t.def.AlwaysApprove && !inv.Approved {
		return res, core.ErrApprovalRequired
	}
	if t.def.Effect.RequiresApprovalWhenTainted() && !inv.Approved {
		dirty, err := tainted(ctx, Deps{DB: t.db}, id)
		if err != nil {
			return res, err
		}
		if dirty {
			return res, core.ErrApprovalRequired
		}
	}
	ctx = context.WithValue(ctx, approvedKey{}, inv.Approved)
	a, err := t.run(ctx, inv)
	if err != nil {
		for _, e := range expected {
			if errors.Is(err, e) {
				res.IsError, res.Content = true, err.Error()
				return res, nil
			}
		}
		return res, err
	}
	res.Trust = a.trust
	if s, isText := a.value.(string); isText {
		res.Content = s
		return res, nil
	}
	b, err := json.Marshal(a.value)
	if err != nil {
		return res, fmt.Errorf("builtin: %s: %w", t.def.Name, err)
	}
	res.Content = string(b)
	return res, nil
}

// object builds the schema of the arguments: name, schema pairs.
func object(required []string, props map[string]any) json.RawMessage {
	s := map[string]any{"type": "object", "additionalProperties": false, "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	b, _ := json.Marshal(s) // maps and strings
	return b
}

func str(desc string, enum ...string) map[string]any {
	m := map[string]any{"type": "string", "description": desc}
	if len(enum) > 0 {
		m["enum"] = enum
	}
	return m
}

func integer(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func list(desc string) map[string]any {
	return map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": desc}
}

type approvedKey struct{}

func define[A any](name, desc string, effect core.Effect, minTrust core.Trust, inSubagent, inJob bool, schema json.RawMessage, run func(context.Context, core.Identity, A) (answer, error)) tool {
	return tool{
		def: core.ToolDef{Name: name, Description: desc, Permission: name, Effect: effect, MinTrust: minTrust, AllowInSubagent: inSubagent, AllowInJob: inJob, Schema: schema},
		run: func(ctx context.Context, inv core.Invocation) (answer, error) {
			var a A
			if err := decode(inv.Args, &a); err != nil {
				return answer{}, err
			}
			return run(ctx, inv.Identity, a)
		},
	}
}
