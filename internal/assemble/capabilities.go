package assemble

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/channels/webrelay"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/priceguard"
	"github.com/lukatedev/whosqu-agents/internal/replyguard"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// CompiledToolNames lists all generic built-in tools compiled into the open-core engine.
var CompiledToolNames = []string{
	"appointment_cancel",
	"appointment_confirm",
	"appointment_request",
	"ask_user",
	"cancel_task",
	"chat_import_mark",
	"chat_import_read",
	"delegate",
	"escalate_human",
	"find_media",
	"history_recent",
	"kb_read",
	"kb_search",
	"list_tasks",
	"load_skill",
	"memory_decide",
	"memory_delete",
	"memory_pending",
	"memory_propose",
	"memory_save",
	"memory_search",
	"memory_undo",
	"order_confirm",
	"order_draft_create",
	"order_draft_update",
	"order_status",
	"owner_business_summary",
	"owner_pending_items",
	"owner_sales_report",
	"payment_proof_submit",
	"schedule_task",
	"send_file",
	"send_media",
	"send_message",
	"send_options",
	"send_order_pdf",
	"suggest_related",
	"web_fetch",
	"web_search",
}

// CompiledToolCatalog returns an ext.ToolCatalog containing all compiled core
// tool names plus any extra extension tool names.
type CompiledToolCatalog struct {
	Extra []string
}

var _ ext.ToolCatalog = CompiledToolCatalog{}

func (c CompiledToolCatalog) Names() []string {
	out := make([]string, 0, len(CompiledToolNames)+len(c.Extra))
	out = append(out, CompiledToolNames...)
	for _, n := range c.Extra {
		if n != "" && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	slices.Sort(out)
	return out
}

// PublicProfileSafeSensitiveTools are the only EffectWriteSensitive tools
// permitted on ProfilePublic by default (escalate_human hands the chat to a
// human operator). All EffectExternal tools and other sensitive writes are
// denied by default on public profiles.
var PublicProfileSafeSensitiveTools = []string{
	"escalate_human",
}

// PublicToolEffectHook enforces deny-by-default tool effects on ProfilePublic:
// even if a template or profile config names an EffectExternal or unsafe
// EffectWriteSensitive tool, it is blocked at StagePreTool unless explicitly
// allowlisted as safe for public use.
type PublicToolEffectHook struct {
	AllowSensitive []string
}

var _ ext.Hook = (*PublicToolEffectHook)(nil)

func (h *PublicToolEffectHook) Name() string { return "public_tool_effect" }

func (h *PublicToolEffectHook) Stages() []ext.HookStage {
	return []ext.HookStage{ext.StagePreTool}
}

func (h *PublicToolEffectHook) Check(_ context.Context, ev ext.Event) (ext.Verdict, error) {
	if ev.Stage != ext.StagePreTool || ev.ToolDef == nil {
		return ext.Verdict{Decision: core.Allow}, nil
	}
	if ev.Profile.Kind != core.ProfilePublic && ev.Identity.ProfileKind != core.ProfilePublic {
		return ext.Verdict{Decision: core.Allow}, nil
	}
	switch ev.ToolDef.Effect {
	case core.EffectRead, core.EffectWriteInternal:
		return ext.Verdict{Decision: core.Allow}, nil
	case core.EffectWriteSensitive:
		allowed := h.AllowSensitive
		if len(allowed) == 0 {
			allowed = PublicProfileSafeSensitiveTools
		}
		if slices.Contains(allowed, ev.ToolDef.Name) {
			return ext.Verdict{Decision: core.Allow}, nil
		}
		return ext.Verdict{
			Decision: core.Deny,
			Reason:   fmt.Sprintf("public profile denies sensitive write tool %q by default", ev.ToolDef.Name),
		}, nil
	default: // EffectExternal or unknown
		return ext.Verdict{
			Decision: core.Deny,
			Reason:   fmt.Sprintf("public profile denies external tool %q by default", ev.ToolDef.Name),
		}, nil
	}
}

// strictSendMediaTool wraps send_media to reject calls with an empty
// IdempotencyKey so duplicate media sends cannot occur on retries.
type strictSendMediaTool struct {
	inner core.Tool
}

func (s strictSendMediaTool) Def() core.ToolDef { return s.inner.Def() }

func (s strictSendMediaTool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	if strings.TrimSpace(inv.IdempotencyKey) == "" {
		return core.ToolResult{
			CallID:  inv.CallID,
			Name:    s.inner.Def().Name,
			Content: "send_media requires a non-empty idempotency key",
			IsError: true,
			Trust:   core.TrustSystem,
		}, core.ErrInvalidArgs
	}
	return s.inner.Call(ctx, inv)
}

// RegisterBuiltinTools registers all enabled built-in tools into r, defaulting
// SearchFallback=true (unless disableSearchFallback is true) for Gemini
// grounding fallback parity, and wrapping send_media to reject empty
// IdempotencyKey.
func RegisterBuiltinTools(r *tools.Registry, d builtin.Deps, disableSearchFallback bool) error {
	if !disableSearchFallback {
		d.SearchFallback = true
	}
	list, err := builtin.Tools(d)
	if err != nil {
		return err
	}
	for _, t := range list {
		if t.Def().Name == "send_media" {
			t = strictSendMediaTool{inner: t}
		}
		if err := r.Register(t); err != nil {
			return err
		}
	}
	return nil
}

// ConsentOptIn implements cloudapi.OptIn against router.DB.Consent (fail-closed:
// templates are allowed only when the recipient has recorded consent for the
// configured version and has not opted out).
type ConsentOptIn struct {
	Tenant  core.TenantID
	Version string
}

var _ cloudapi.OptIn = ConsentOptIn{}

func (o ConsentOptIn) TemplateOptIn(ctx context.Context, db *sql.DB, q cloudapi.OptInQuery) (bool, error) {
	if db == nil || o.Version == "" || q.Tenant != o.Tenant || q.ChatID == "" {
		return false, nil
	}
	rt, err := router.New(db, &router.Config{Tenant: o.Tenant})
	if err != nil {
		return false, err
	}
	principal, err := rt.Find(ctx, "cloudapi", q.ChatID)
	if errors.Is(err, router.ErrUnknownContact) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	c, err := rt.Consent(ctx, principal)
	if err != nil {
		return false, err
	}
	return c.MayContact(o.Version), nil
}

// ChannelDeps builds channels.Deps wired with tenant secrets, durable
// OutboxProgress, OutboundGuard, OpenAgentDB, and the tenant's hash-chained
// audit.Log.
func ChannelDeps(
	tenant core.TenantID,
	dir string,
	secrets ext.TenantSecretResolver,
	progress ext.OutboxProgress,
	guard channels.OutboundGuard,
	openDB func(context.Context) (*sql.DB, func(), error),
	auditLog audit.Logger,
	allow []string,
	log *slog.Logger,
) channels.Deps {
	var auditFn func(ctx context.Context, stage, decision, reason string)
	if auditLog != nil {
		auditFn = func(ctx context.Context, stage, decision, reason string) {
			dec, err := core.ParseDecision(decision)
			if err != nil {
				dec = core.Deny
			}
			_ = auditLog.Record(ctx, audit.Event{
				Identity: core.Identity{Tenant: tenant},
				Stage:    stage,
				Decision: dec,
				Reason:   reason,
			})
		}
	}
	return channels.Deps{
		Secrets:     secrets,
		Progress:    progress,
		Outbound:    guard,
		Dir:         dir,
		OpenAgentDB: openDB,
		Audit:       auditFn,
		Allow:       slices.Clone(allow),
		Log:         log,
	}
}

// BuiltinChannelFactories returns the default core channel factories wired with deps.
func BuiltinChannelFactories(deps channels.Deps, optIn cloudapi.OptIn) []ext.ChannelFactory {
	return []ext.ChannelFactory{
		wabridge.Factory(deps),
		cloudapi.Factory(deps, optIn),
		webrelay.Factory(deps),
		fake.Factory{},
	}
}

// BuildReplyGuard creates a loop.ReplyGuard combining replyguard.Guard and
// optional priceguard catalog checking (loaded via Home.ReadTenantFile).
func BuildReplyGuard(home config.Home, tenant core.TenantID, priceSources []string) loop.ReplyGuard {
	var catalog priceguard.Catalog
	if home != "" && len(priceSources) > 0 {
		var combined strings.Builder
		for _, src := range priceSources {
			if b, err := home.ReadTenantFile(tenant, src); err == nil {
				combined.Write(b)
				combined.WriteByte('\n')
			}
		}
		if combined.Len() > 0 {
			catalog = priceguard.Parse(combined.String())
		}
	}
	return func(text, systemStatic string) loop.GuardOutcome {
		rg := replyguard.Guard(text, systemStatic)
		switch rg.Verdict {
		case replyguard.Leaked:
			return loop.GuardOutcome{
				Action:     "regenerate",
				Detail:     rg.Detail,
				Regenerate: true,
				Fallback:   replyguard.Fallback,
				PromptRule: replyguard.RegenerateRule,
			}
		case replyguard.Stripped, replyguard.Extracted:
			text = rg.Text
		}
		if len(catalog) > 0 {
			if bad := catalog.Unknown(text); len(bad) > 0 {
				return loop.GuardOutcome{
					Text:   priceguard.TextPriceUnknown,
					Action: "price_guard",
					Detail: fmt.Sprintf("unlisted amount %d", bad[0]),
				}
			}
		}
		return loop.GuardOutcome{Text: text, Action: rg.Verdict.String()}
	}
}
