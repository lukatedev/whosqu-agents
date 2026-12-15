package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/agentjob"
	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/limits"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/mcp"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/memory/hybrid"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/internal/replyguard"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/skills"
	"github.com/lukatedev/whosqu-agents/internal/subagent"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ReplyHook inspects or transforms a final assistant reply before it is queued.
// Returning a non-nil error fails closed: the reply is NOT sent and the turn
// fails cleanly.
type ReplyHook func(ctx context.Context, id core.Identity, reply string) (string, error)

// runtime holds all live components of one active tenant.
type runtime struct {
	e           *Engine
	tenant      core.TenantID
	tCfg        config.TenantConfig
	rtCfg       RuntimeConfig
	loc         *time.Location
	dir         string
	log         *slog.Logger
	db          *sql.DB
	release     func()
	tenantPause *sql.Stmt
	hoursWarned atomic.Bool

	audit     *audit.Log
	router    *router.DB
	sessions  *session.Store
	actors    *session.Actors
	inbox     *bus.DB
	outbox    *outbox.DB
	outGuard  channels.OutboundGuard
	policy    *policy.Policy
	hooks     hooks.Runner
	approvals *hitl.DB
	handoff   *handoff.DB
	budget    *budget.Ledger
	plan      *plan.Enforcer
	limiter   *limits.TenantLimiter
	gateway   ext.Gateway
	memory    *memory.DB
	rag       *rag.DB
	embedder  ext.Embedder
	ctxMgr    contextmgr.Manager
	registry  *tools.Registry
	mcpMgr    *mcp.Manager
	loop      loop.Runner
	scheduler *scheduler.DB
	mediaProc *media.Processor
	skillsLib *skills.Library

	pumpCtx                 context.Context
	pumpCancel              context.CancelFunc
	workCtx                 context.Context
	workCancel              context.CancelFunc
	wg                      sync.WaitGroup
	pumpOnce                sync.Once
	workGate                sync.RWMutex // idle eviction requires exclusive ownership
	nextAudit, nextBackfill time.Time

	wakeIn  chan struct{}
	wakeOut chan struct{}

	mu        sync.Mutex
	inflight  map[string]bool
	holdUntil time.Time
	pollMu    sync.Mutex
	now       func() time.Time
}

func (e *Engine) openRuntime(ctx context.Context, s *slot) (*runtime, error) {
	tCfg := s.tCfg
	rtCfg := s.rtCfg
	tid := tCfg.Tenant.ID

	dir, err := e.opts.Home.TenantDir(tid)
	if err != nil {
		return nil, err
	}
	loc, err := time.LoadLocation(tCfg.Tenant.Timezone)
	if err != nil {
		return nil, err
	}
	db, release, err := e.store.Tenant(ctx, tid)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			release()
		}
	}()
	tenantPause, err := db.PrepareContext(ctx, tenantPauseSQL)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !ok {
			tenantPause.Close()
		}
	}()

	redactFn := e.tenantRedactor(tid)
	auditLog, err := audit.New(db, tid, redactFn)
	if err != nil {
		return nil, fmt.Errorf("engine: audit %s: %w", tid, err)
	}
	profiles := make(map[core.ProfileID]core.Profile, len(tCfg.Profiles))
	profileIDs := make([]core.ProfileID, 0, len(tCfg.Profiles))
	for pid, pc := range tCfg.Profiles {
		profiles[pid] = pc.Profile
		profileIDs = append(profileIDs, pid)
	}
	slices.Sort(profileIDs)

	rtDB, err := router.New(db, rtCfg.RouterConfig(tid, profiles))
	if err != nil {
		return nil, fmt.Errorf("engine: router %s: %w", tid, err)
	}
	sessStore := session.NewStore(db)
	actors := session.NewActorsWithCap(session.DefaultMailbox, 256, 5*time.Minute)
	inboxDB := bus.New(db)
	outboxDB, err := outbox.New(db, tid)
	if err != nil {
		return nil, fmt.Errorf("engine: outbox %s: %w", tid, err)
	}

	outGuard := channels.OutboundGuard{
		Root:   dir,
		Key:    e.handleKey,
		Tenant: tid,
	}

	pol, err := policy.New(tid, profiles, speechModels(tCfg)...)
	if err != nil {
		return nil, fmt.Errorf("engine: policy %s: %w", tid, err)
	}
	turnSpend := budget.NewTurnSpend()
	hookList := make([]ext.Hook, 0, 2+len(e.opts.Hooks))
	specProfiles := make(map[core.ProfileID]assemble.ProfileSpec, len(tCfg.Profiles))
	for pid, pc := range tCfg.Profiles {
		specProfiles[pid] = assemble.ProfileSpec{Spec: pc.Policy, Err: pc.PolicyErr}
	}
	hookList = append(hookList, pol, &assemble.PublicToolEffectHook{},
		&assemble.PolicySpecHook{Tenant: tid, TenantDir: dir, Profiles: specProfiles, Audit: auditLog,
			Quotas: &assemble.QuotaStore{DB: db},
			TurnCost: func(_ context.Context, turn core.TurnID) (int64, bool) {
				return turnSpend.Get(tid, turn)
			}})
	hookList = append(hookList, e.opts.Hooks...)
	hookChain := hooks.NewChain(hooks.DefaultTimeout, hookList...)

	hitlDB, err := hitl.New(hitl.Config{
		DB:         db,
		Tenant:     tid,
		IsApprover: rtDB.IsApprover,
		IsOwner:    rtDB.IsOwner,
		Redact:     redactFn,
	})
	if err != nil {
		return nil, fmt.Errorf("engine: hitl %s: %w", tid, err)
	}
	handoffDB, err := handoff.New(db, tid, auditLog)
	if err != nil {
		return nil, fmt.Errorf("engine: handoff %s: %w", tid, err)
	}
	budgetLedger, err := budget.New(e.store, tCfg.Tenant, rtCfg.BudgetConfig(e.opts.HostDailyMicroUSD))
	if err != nil {
		return nil, fmt.Errorf("engine: budget %s: %w", tid, err)
	}
	budgetLedger.SetWarnPercent(rtCfg.Budget.WarnPercent)

	planEnf, err := plan.New(e.store, e.opts.Plans, tCfg.Tenant, plan.Config{
		Development: rtCfg.Development || e.opts.Development,
	})
	if err != nil {
		return nil, fmt.Errorf("engine: plan %s: %w", tid, err)
	}

	if s.limiter == nil {
		s.limiter = limits.NewTenantLimiter(tid, profileIDs, rtCfg.RateConfig())
	}

	var gw ext.Gateway
	if e.opts.Gateway != nil {
		gw = e.opts.Gateway
	} else {
		profSlice := make([]core.Profile, 0, len(profiles))
		for _, pid := range profileIDs {
			profSlice = append(profSlice, profiles[pid])
		}
		gwSvc, err := gateway.New(gateway.Config{
			Tenants: map[core.TenantID]gateway.TenantConfig{
				tid: {
					Budget:    budgetLedger,
					Plan:      planEnf,
					Profiles:  profSlice,
					Providers: rtCfg.Providers,
					Embedding: gateway.EmbeddingModel{Model: rtCfg.Embeddings.Model, Dim: rtCfg.Embeddings.Dim},
				},
			},
			Secrets:                e.opts.Secrets,
			Factories:              e.opts.ProviderFactories,
			Hooks:                  hookList,
			Prices:                 rtCfg.MergedPrices(),
			Fair:                   e.fair,
			Logger:                 e.opts.Log.With("tenant", string(tid)),
			AllowLoopbackEndpoints: e.opts.AllowLoopbackProviders,
			TurnSpend:              turnSpend,
			Attachments:            media.Reader(e.opts.Home),
		})
		if err != nil {
			return nil, fmt.Errorf("engine: gateway %s: %w", tid, err)
		}
		gw = gwSvc
	}

	tenantLog := e.opts.Log.With("tenant", string(tid))
	var brain *brainclient.UnixClient
	if e.opts.Brain != nil {
		brain, err = e.opts.Brain.Client(ctx, gw, nil)
		if err != nil {
			tenantLog.Warn("brain client unavailable", "error", e.redact(err))
		}
	}

	// Optional pluggable embedder (local brain Unix socket or hosted Gateway).
	var embedder ext.Embedder
	if rtCfg.Embeddings.Model != "" && rtCfg.Embeddings.Dim > 0 {
		kind := rtCfg.Embeddings.Kind
		if kind == "" {
			kind = "hosted"
		}
		embedder, err = brainclient.NewEmbedder(brainclient.EmbeddingConfig{
			Kind: kind, Model: rtCfg.Embeddings.Model, Dim: rtCfg.Embeddings.Dim,
		}, brain, gw)
		if err != nil {
			tenantLog.Warn("embedder unavailable", "error", e.redact(err))
		}
	} else if rtCfg.Embeddings.Model != "" {
		tenantLog.Warn("embeddings are off: embeddings.dim is missing in runtime.yaml", "model", rtCfg.Embeddings.Model)
	}

	memDB, err := memory.New(memory.Config{
		DB: db, Tenant: tid, Profiles: profiles, Embedder: embedder,
		Quota: memoryQuotaAdapter{enf: planEnf},
	})
	if err != nil {
		return nil, fmt.Errorf("engine: memory %s: %w", tid, err)
	}

	var ragDB *rag.DB
	if brain != nil {
		rdb, err := rag.New(rag.Config{
			DB: db, Tenant: tid, Dir: dir, Profiles: profiles, Brain: brain, Embedder: embedder,
		})
		if err == nil {
			err = rdb.SyncACL(ctx)
		}
		if err != nil {
			tenantLog.Warn("knowledge base unavailable", "error", e.redact(err))
		} else {
			ragDB = rdb
		}
	}

	skillsLib := skills.New(e.opts.Home, tid)

	rt := &runtime{
		e:            e,
		tenant:       tid,
		tCfg:         tCfg,
		rtCfg:        rtCfg,
		loc:          loc,
		dir:          dir,
		log:          e.opts.Log.With("tenant", string(tid)),
		db:           db,
		release:      release,
		tenantPause:  tenantPause,
		audit:        auditLog,
		router:       rtDB,
		sessions:     sessStore,
		actors:       actors,
		inbox:        inboxDB,
		outbox:       outboxDB,
		outGuard:     outGuard,
		policy:       pol,
		hooks:        hookChain,
		approvals:    hitlDB,
		handoff:      handoffDB,
		budget:       budgetLedger,
		plan:         planEnf,
		limiter:      s.limiter,
		gateway:      gw,
		memory:       memDB,
		rag:          ragDB,
		embedder:     embedder,
		skillsLib:    skillsLib,
		wakeIn:       make(chan struct{}, 1),
		wakeOut:      make(chan struct{}, 1),
		inflight:     map[string]bool{},
		now:          time.Now,
		nextAudit:    s.nextAudit,
		nextBackfill: s.nextBackfill,
	}
	if embedder == nil {
		rt.nextBackfill = time.Time{}
	} else if rt.nextBackfill.IsZero() {
		rt.nextBackfill = rt.now().Add(backfillInterval(rtCfg))
	}

	// Context manager wired with memory, RAG, skills, and tenant instructions.
	var summ contextmgr.Summarizer
	if len(profileIDs) > 0 && len(profiles[profileIDs[0]].Models) > 0 {
		summ = contextmgr.GatewaySummarizer(gw, profiles[profileIDs[0]].Models)
	}
	ctxMgr, err := contextmgr.New(contextmgr.Config{
		DB:                      db,
		Tenant:                  tid,
		Source:                  &runtimeContextSource{rt: rt},
		Summarize:               summ,
		OutputRule:              replyguard.OutputRule,
		Location:                loc,
		Language:                tCfg.Language,
		ReplyInCustomerLanguage: tCfg.ReplyInCustomerLanguage,
		Closed:                  rt.closedNotice,
		Hint:                    orderHint(db),
		IdleReset:               rtCfg.Memory.IdleReset,
		DailyReset:              rtCfg.Memory.DailyReset,
		ResetHour:               rtCfg.Memory.ResetHour,
		KeepTurns:               rtCfg.Memory.KeepTurns,
	})
	if err != nil {
		return nil, fmt.Errorf("engine: contextmgr %s: %w", tid, err)
	}
	rt.ctxMgr = ctxMgr

	// Scheduler with mandatory CurrentTrust and OnExhausted -> outbox owner alert.
	sched, err := scheduler.New(scheduler.Config{
		DB:           db,
		Tenant:       tid,
		Timezone:     tCfg.Tenant.Timezone,
		Paused:       rt.isPaused,
		CurrentTrust: rt.resolveCurrentTrust,
		OnExhausted: func(ctx context.Context, job scheduler.Job, attempts int) {
			rt.recordAudit(ctx, rt.systemIdentity(), "job_exhausted", core.Deny,
				fmt.Sprintf("job %s (%s) exhausted after %d attempts", job.ID, job.Kind, attempts))
			if err := rt.SendAlert(ctx, fmt.Sprintf("job-exhausted:%s:%d", job.ID, attempts),
				fmt.Sprintf("Scheduled job %s (%s) failed %d consecutive times for tenant %s", job.ID, job.Kind, attempts, tid)); err != nil {
				rt.log.Warn("job exhaustion alert incomplete", "job", job.ID)
			}
		},
	})
	if err != nil {
		return nil, fmt.Errorf("engine: scheduler %s: %w", tid, err)
	}
	rt.scheduler = sched

	// Build tool registry.
	reg := tools.New()
	copyGuard := &tools.CopyGuard{}
	var outFiles *outbound.Files
	if len(rtCfg.Outbound.Files.Dirs) > 0 {
		maxBytes := int64(rtCfg.Outbound.Files.MaxMB) * plan.MiB
		if maxBytes <= 0 {
			maxBytes = 15 * plan.MiB
		}
		if of, err := outbound.NewFiles(e.opts.Home, tid, rtCfg.Outbound.Files.Dirs, maxBytes, outGuard); err == nil {
			outFiles = of
		} else {
			rt.log.Warn("outbound files unavailable", "error", e.redact(err))
		}
	}
	var accounts []builtin.Account
	for _, ch := range rtCfg.Channels {
		if !ch.Disabled {
			accounts = append(accounts, builtin.Account{Channel: ch.Type, Account: ch.Account})
		}
	}
	var searx *builtin.SearXNG
	if rtCfg.SearXNGURL != "" {
		if sx, err := builtin.NewSearXNG(rtCfg.SearXNGURL); err == nil {
			searx = sx
		}
	}
	var kbTool builtin.Knowledge
	var chatTool builtin.Chats
	if ragDB != nil {
		kbTool = ragDB
		chatTool = ragDB
	}
	deps := builtin.Deps{
		Tenant:    tid,
		CopyGuard: copyGuard,
		AskPoll:   rt.askClarificationPoll,
		DB:        db,
		Memory:    memDB,
		Knowledge: kbTool,
		Chats:     chatTool,
		Scheduler: sched,
		Location:  loc,
		Skills:    skillsLib,
		Escalator: &runtimeEscalator{rt: rt},
		Fetcher:   builtin.NewFetcher(),
		Gateway:   gw,
		Profiles:  profiles,
		SearXNG:   searx,
		Outbound: &builtin.Outbound{
			Send:       rt.send,
			Accounts:   accounts,
			Files:      outFiles,
			PerHour:    rtCfg.Outbound.PerHour,
			Approval:   hitlDB,
			CTADomains: rtCfg.Outbound.CTADomains,
			Audit: func(ctx context.Context, id core.Identity, d core.Decision, reason string) error {
				return auditLog.Record(ctx, audit.Event{Identity: id, Stage: "outbound_tool", Decision: d, Reason: reason})
			},
		},
		Media: &builtin.Media{
			Guard: outGuard,
			Library: func() (*catmedia.Library, error) {
				return catmedia.Open(e.opts.Home, tid)
			},
			Send: rt.send,
		},
	}
	if tCfg.Payments != nil {
		deps.Payments = &builtin.Payments{
			Config: tCfg.Payments,
			Publish: func(_ context.Context, id core.Identity, kind, ref string) {
				id.Tenant = tid
				e.events.Publish(bus.Event{Kind: kind, Identity: id, Conversation: string(id.Conversation), Reason: "submitted", Ref: ref})
			},
		}
	}
	orderCurrency := ""
	if tCfg.Payments != nil {
		orderCurrency = tCfg.Payments.Currency
	}
	deps.Orders = ordersDeps(e.opts.Home, tid, tCfg.Tenant.Name, rtCfg.PriceGuard.Sources, orderCurrency, e.publishOrderEvent(tid), outGuard, rt.send)
	if err := assemble.RegisterBuiltinTools(reg, deps, rtCfg.DisableSearchFallback()); err != nil {
		return nil, fmt.Errorf("engine: tools %s: %w", tid, err)
	}

	// Register read-only subagent delegator.
	if del, err := subagent.New(subagent.Config{
		Profiles:  profiles,
		Gateway:   gw,
		Tools:     reg,
		Hooks:     hookChain,
		Audit:     auditLog,
		CopyGuard: copyGuard,
		Rules: func(ctx context.Context, id core.Identity) (string, error) {
			pc, ok := tCfg.Profiles[id.Profile]
			if !ok {
				return "", core.ErrNotFound
			}
			return joinInstructions(pc.Instructions), nil
		},
		Limits: rtCfg.Subagent,
	}); err == nil {
		if err := reg.Register(del.Tool()); err != nil {
			rt.log.Warn("delegate tool unavailable", "error", e.redact(err))
		}
	} else {
		rt.log.Warn("subagent unavailable", "error", e.redact(err))
	}

	// Open operator-pinned MCP servers (under bubblewrap for stdio).
	if len(rtCfg.MCP) > 0 {
		mgr, err := mcp.Open(ctx, mcp.Options{
			Tenant:   tid,
			Servers:  rtCfg.MCP,
			Profiles: profiles,
			Secrets:  e.opts.Secrets,
			Log:      rt.log,
			NetworkAudit: func(ctx context.Context, server string) error {
				return auditLog.Record(ctx, audit.Event{Identity: core.Identity{Tenant: tid}, Stage: "mcp_server_start",
					Tool: "mcp:" + server, Decision: core.Allow, Reason: "network=true"})
			},
			CallerPhone: func(ctx context.Context, id core.Identity) string {
				return rt.lookupVerifiedPhone(ctx, id.Principal)
			},
		})
		if err != nil {
			rt.log.Warn("mcp open failed", "error", e.redact(err))
		} else {
			rt.mcpMgr = mgr
			defer func() {
				if !ok {
					mgr.Close()
				}
			}()
			for _, tl := range mgr.Tools() {
				if err := reg.Register(tl); err != nil {
					rt.log.Warn("MCP tool registration failed", "error", e.redact(err))
				}
			}
		}
	}
	// Register extra tools from extensions.
	for _, tl := range e.opts.ExtraTools {
		if err := reg.Register(tl); err != nil {
			rt.log.Warn("extension tool registration failed", "error", e.redact(err))
		}
	}
	rt.registry = reg
	budgetLedger.SetNotifier(rt.budgetNotifier)

	// Loop runner with replyguard + priceguard.
	loopRunner, err := loop.New(loop.Config{
		Context:          ctxMgr,
		Gateway:          gw,
		Tools:            reg,
		Hooks:            hookChain,
		Audit:            policyAudit{Logger: auditLog, rt: rt},
		Journal:          loop.NewJournal(db),
		Approvals:        hitlDB,
		ReplyGuard:       assemble.BuildReplyGuard(e.opts.Home, tid, rtCfg.PriceGuard.Sources),
		MaxContextTokens: rtCfg.Memory.MaxContextTokens,
		MaxOutputTokens:  rtCfg.Memory.MaxOutputTokens,
		PreferSearchTool: true,
	})
	if err != nil {
		return nil, fmt.Errorf("engine: loop %s: %w", tid, err)
	}
	rt.loop = loopRunner

	// Register scheduler handlers: reminder, retention, takeover_learning, follow_up, agent_prompt.
	sched.Register(scheduler.KindReminder, rt.runReminderJob)
	if tlHandler, err := scheduler.TakeoverLearningHandler(scheduler.TakeoverLearningConfig{
		DB:     db,
		Tenant: tid,
		Audit:  auditLog,
		Events: &e.events,
		Now:    rt.now,
	}); err != nil {
		rt.log.Error("takeover learning handler unavailable; takeover jobs will be parked as dead", "error", e.redact(err))
		sched.Register(scheduler.KindTakeoverLearning, scheduler.PermanentFailureHandler(err))
	} else {
		sched.Register(scheduler.KindTakeoverLearning, tlHandler)
		handoffDB.SetOnRelease(sched.Wake)
	}
	sched.Register(scheduler.KindRetention, func(ctx context.Context, _ core.Identity, _ scheduler.Job) error {
		if _, err := memDB.PurgeTrash(ctx); err != nil {
			return err
		}
		if rtCfg.RetentionDays > 0 {
			return Retain(ctx, db, dir, rt.now().AddDate(0, 0, -rtCfg.RetentionDays))
		}
		return nil
	})
	// Keep KindRetention scheduled regardless of RetentionDays so memory trash is
	// still purged daily; Retain itself runs only when RetentionDays > 0.
	if err := sched.Ensure(ctx, rt.systemIdentity(), scheduler.KindRetention, "30 3 * * *"); err != nil {
		rt.log.Warn("retention job schedule failed", "error", e.redact(err))
	}
	if tCfg.FollowUp.Enabled {
		trustedChannels := map[string]bool{}
		for _, ch := range rtCfg.Channels {
			if !ch.Disabled && scheduler.DefaultTrustedFollowUpChannels[ch.Type] {
				trustedChannels[ch.Type] = true
			}
		}
		optInVersion := ""
		if rtCfg.Consent.Enabled {
			optInVersion = rtCfg.Consent.Version
		}
		optIn := assemble.ConsentOptIn{Tenant: tid, Version: optInVersion}
		fuHandler, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
			DB:              db,
			Tenant:          tid,
			Policy:          tCfg.FollowUp,
			Router:          rtDB,
			Send:            rt.send,
			Audit:           auditLog,
			Plan:            planEnf,
			TrustedChannels: trustedChannels,
			CanSendTemplate: func(ctx context.Context, account, chatID string) (bool, error) {
				return optIn.TemplateOptIn(ctx, db, cloudapi.OptInQuery{Tenant: tid, Account: account, ChatID: chatID})
			},
			Log: rt.log,
			Now: rt.now,
		})
		if err != nil {
			rt.log.Warn("follow-up handler unavailable", "error", e.redact(err))
			sched.Register(scheduler.KindFollowUp, scheduler.PermanentFailureHandler(err))
		} else {
			sched.Register(scheduler.KindFollowUp, fuHandler)
			if err := sched.Ensure(ctx, rt.systemIdentity(), scheduler.KindFollowUp, "*/15 * * * *"); err != nil {
				rt.log.Warn("follow-up job schedule failed", "error", e.redact(err))
			}
		}
	} else {
		sched.Register(scheduler.KindFollowUp, func(context.Context, core.Identity, scheduler.Job) error { return nil })
	}
	rt.registerBusinessJobs(ctx, sched, tCfg, rtCfg, rtDB, planEnf, auditLog)
	if len(rtCfg.Jobs) > 0 {
		ajCfg := agentjob.Config{
			Tenant:           tid,
			Jobs:             rtCfg.Jobs,
			Profiles:         profiles,
			Gateway:          gw,
			Tools:            reg,
			Hooks:            hookChain,
			Audit:            auditLog,
			Send:             rt.send,
			PriceHome:        e.opts.Home,
			PriceSources:     rtCfg.PriceGuard.Sources,
			MaxContextTokens: rtCfg.Memory.MaxContextTokens,
			MaxOutputTokens:  rtCfg.Memory.MaxOutputTokens,
			Rules: func(ctx context.Context, id core.Identity) (string, error) {
				pc, ok := tCfg.Profiles[id.Profile]
				if !ok {
					return "", core.ErrNotFound
				}
				return joinInstructions(pc.Instructions), nil
			},
			Notify: func(ctx context.Context, key, text string) error {
				return rt.SendAlert(ctx, "job:"+key, text)
			},
		}
		if h, err := agentjob.Handler(ajCfg); err != nil {
			rt.log.Warn("agent job handler unavailable", "error", e.redact(err))
		} else {
			sched.Register(scheduler.KindAgentPrompt, h)
			if err := agentjob.Sync(ctx, sched, ajCfg); err != nil {
				rt.log.Warn("agent job sync failed", "error", e.redact(err))
			}
		}
	}

	// Media processor for inbound attachments.
	if mp, err := media.New(media.Config{
		Home:    e.opts.Home,
		Tenant:  tid,
		Gateway: gw,
		Fetch: func(ctx context.Context, msg core.InboundMessage, att core.Attachment) (io.ReadCloser, error) {
			ch := e.channel(channelKey{tenant: tid, kind: msg.Channel, account: msg.Account})
			if ch == nil {
				return nil, media.ErrUnavailable
			}
			return ch.Fetch(ctx, att)
		},
		Models: func(pid core.ProfileID) []string {
			if p, ok := profiles[pid]; ok {
				return p.Models
			}
			return nil
		},
		Log: rt.log,
	}); err == nil {
		rt.mediaProc = mp
	} else {
		rt.log.Warn("inbound media processor unavailable", "error", e.redact(err))
	}

	// Budget Sweep at startup (charged expired open reservations).
	if _, err := budgetLedger.Sweep(ctx); err != nil {
		rt.log.Warn("startup budget sweep had errors", "error", e.redact(err))
	}

	// This slot owns the tenant queues. Recover abandoned claims before
	// starting any pumps, including when a new runtime replaces one on reload.
	if err := errors.Join(rt.inbox.Recover(ctx), rt.outbox.Recover(ctx), rt.outbox.RecoverAlerts(ctx)); err != nil {
		rt.log.Error("tenant queue recovery failed", "error", e.redact(err))
		return nil, fmt.Errorf("engine: recover queues for %s: %w", tid, err)
	}

	rt.workCtx, rt.workCancel = context.WithCancel(e.base)
	rt.pumpCtx, rt.pumpCancel = context.WithCancel(e.base)

	ok = true
	return rt, nil
}

func (rt *runtime) start() {
	rt.pumpOnce.Do(func() {
		rt.wg.Go(rt.dispatchLoop)
		rt.wg.Go(rt.outboxLoop)
		rt.wg.Go(rt.scheduleLoop)
		rt.wg.Go(rt.maintenanceLoop)
	})
}

func (rt *runtime) close(grace time.Duration) {
	rt.pumpCancel()
	if grace <= 0 {
		grace = 5 * time.Second
	}
	done := make(chan struct{})
	go func() {
		<-rt.actors.Close()
		rt.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(grace):
		rt.workCancel()
		<-done
	}
	rt.workCancel()
	if rt.mcpMgr != nil {
		rt.mcpMgr.Close()
	}
	rt.tenantPause.Close()
	rt.release()
}

// maintenanceLoop periodically sweeps expired budget reservations, purges
// retention-aged audit logs, and runs memory Backfill (never Reindex!).
func (rt *runtime) maintenanceLoop() {
	nextSweep := rt.now().Add(time.Minute) // activation already swept expired reservations
	rt.pump(nil, func(ctx context.Context) (time.Time, error) {
		now := rt.now()
		if !nextSweep.After(now) {
			if _, err := rt.budget.Sweep(ctx); err != nil && ctx.Err() == nil {
				rt.log.Warn("periodic budget sweep failed", "error", rt.e.redact(err))
			}
			nextSweep = now.Add(time.Minute)
		}
		if !rt.nextAudit.After(now) {
			rt.nextAudit = now.Add(time.Minute)
			if rt.purgeAudit(ctx) {
				rt.nextAudit = now.Add(24 * time.Hour)
			}
		}
		if !rt.nextBackfill.IsZero() && !rt.nextBackfill.After(now) {
			rt.nextBackfill = now.Add(backfillInterval(rt.rtCfg))
			if !rt.isPaused(ctx) {
				if _, err := rt.backfillEmbeddings(ctx, backfillChunks); err != nil && ctx.Err() == nil {
					rt.log.Warn("embedding backfill failed", "error", rt.e.redact(err))
				}
			}
		}
		return firstDeadline(nextSweep, firstDeadline(rt.nextAudit, rt.nextBackfill)), nil
	})
}

// backfillChunks is one model request per scheduled run, so a large knowledge
// base does not use up the daily allowance of the agent.
const backfillChunks = 32

// backfillEmbeddings embeds the memories and knowledge chunks that have no
// vector of the configured model, at most maxChunks chunks (negative: all), and
// returns how many texts it embedded.
func (rt *runtime) backfillEmbeddings(ctx context.Context, maxChunks int) (int, error) {
	for _, pc := range rt.tCfg.Profiles {
		if pc.Profile.Kind != core.ProfileOwner && len(rt.tCfg.Profiles) != 1 {
			continue
		}
		id, err := core.NewIdentity(rt.tenant, pc.Profile, "job:backfill", core.TrustOwner, core.OriginJob, "", "")
		if err != nil {
			return 0, err
		}
		n, err := rt.memory.Backfill(ctx, id)
		if rt.rag == nil || pc.Profile.Kind != core.ProfileOwner {
			return n, err
		}
		chunks, rerr := rt.rag.Backfill(ctx, id, maxChunks)
		return n + chunks, errors.Join(err, rerr)
	}
	return 0, nil
}

// ErrBackfillIncomplete means the embedding model answered but stopped before
// every text had a vector. The scheduled backfill goes on with the rest.
var ErrBackfillIncomplete = errors.New("engine: embedding backfill incomplete")

// BackfillEmbeddings checks that the configured embedding model answers with
// vectors of the configured size and embeds everything still missing one.
func (e *Engine) BackfillEmbeddings(ctx context.Context, tenant core.TenantID) (int, error) {
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return 0, err
	}
	defer release()
	if rt.embedder == nil {
		return 0, errors.New("engine: no embedding model is configured or available")
	}
	for _, pc := range rt.tCfg.Profiles {
		id, err := core.NewIdentity(tenant, pc.Profile, "job:backfill", core.ProfileMaxTrust(pc.Profile.Kind), core.OriginJob, "", "")
		if err != nil {
			return 0, err
		}
		if _, err := rt.embedder.Embed(ctx, id, true, []string{"ping"}); err != nil {
			return 0, err
		}
		break
	}
	n, err := rt.backfillEmbeddings(ctx, -1)
	if err != nil {
		err = fmt.Errorf("%w: %w", ErrBackfillIncomplete, err)
	}
	return n, err
}

func backfillInterval(cfg RuntimeConfig) time.Duration {
	if cfg.Memory.BackfillInterval > 0 {
		return cfg.Memory.BackfillInterval
	}
	return 15 * time.Minute
}

func (rt *runtime) purgeAudit(ctx context.Context) bool {
	deleted, err := rt.audit.Purge(ctx, rt.now().AddDate(0, 0, -rt.rtCfg.Memory.AuditDays))
	if err != nil {
		rt.log.Warn("audit retention purge failed", "error", rt.e.redact(err))
		return false
	}
	rt.log.Debug("audit retention purge complete", "deleted", deleted)
	return true
}

func (rt *runtime) resolveCurrentTrust(ctx context.Context, profile core.ProfileID, principal core.PrincipalID) (core.Trust, error) {
	pc, ok := rt.tCfg.Profiles[profile]
	if !ok {
		return core.TrustUntrusted, core.ErrNotFound
	}
	isOwner, err := rt.router.IsOwner(ctx, principal)
	if err != nil {
		return core.TrustUntrusted, err
	}
	if isOwner {
		return min(core.TrustOwner, core.ProfileMaxTrust(pc.Profile.Kind)), nil
	}
	var trustStr string
	err = rt.db.QueryRowContext(ctx, `SELECT trust FROM contacts WHERE id = ?`, string(principal)).Scan(&trustStr)
	if errors.Is(err, sql.ErrNoRows) {
		return core.TrustUntrusted, nil
	}
	if err != nil {
		return core.TrustUntrusted, err
	}
	parsed, err := core.ParseTrust(trustStr)
	if err != nil {
		return core.TrustUntrusted, nil
	}
	// Owners are ONLY ever granted from live operator config (checked above),
	// never from the database trust column.
	if parsed >= core.TrustOwner {
		parsed = core.TrustStaff
	}
	return min(parsed, core.ProfileMaxTrust(pc.Profile.Kind)), nil
}

func (rt *runtime) runReminderJob(ctx context.Context, id core.Identity, job scheduler.Job) error {
	// Ley 1581 (F-089): a contact who opted out receives no reminders.
	if id.Principal != "" {
		state, err := rt.router.Consent(ctx, id.Principal)
		if err != nil && !errors.Is(err, router.ErrUnknownContact) {
			return err
		}
		if err == nil && !state.OptOutAt.IsZero() {
			rt.recordAudit(ctx, id, "opt_out", core.Deny, "reminder not sent")
			return nil
		}
	}
	var p struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(job.Payload, &p); err != nil {
		return fmt.Errorf("%w: invalid reminder payload: %w", scheduler.ErrPermanent, err)
	}
	if strings.TrimSpace(p.Message) == "" {
		return fmt.Errorf("%w: empty reminder message", scheduler.ErrPermanent)
	}
	var ch, acct, chatID string
	err := rt.db.QueryRowContext(ctx, `SELECT channel, account, chat_id FROM conversations WHERE id = ? AND profile_id = ?`,
		string(id.Conversation), string(id.Profile)).Scan(&ch, &acct, &chatID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: reminder conversation missing", scheduler.ErrPermanent)
	}
	if err != nil {
		return err
	}
	return rt.send(ctx, id, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: fmt.Sprintf("reminder:%s:%d", job.ID, job.NextRun.UnixMilli()),
		Channel:        ch,
		Account:        acct,
		ChatID:         chatID,
		Text:           p.Message,
	})
}

func (rt *runtime) systemIdentity() core.Identity {
	// Pick an owner profile if available, else the first sorted profile.
	var picked core.Profile
	for _, pc := range rt.tCfg.Profiles {
		if picked.ID == "" || (pc.Profile.Kind == core.ProfileOwner && picked.Kind != core.ProfileOwner) ||
			(pc.Profile.Kind == picked.Kind && pc.Profile.ID < picked.ID) {
			picked = pc.Profile
		}
	}
	if picked.ID == "" {
		return core.Identity{Tenant: rt.tenant, Principal: "system", Origin: core.OriginAdmin}
	}
	id, err := core.NewIdentity(rt.tenant, picked, "system", core.ProfileMaxTrust(picked.Kind), core.OriginAdmin, "", "")
	if err != nil {
		return core.Identity{Tenant: rt.tenant, Profile: picked.ID, ProfileKind: picked.Kind, Principal: "system", Origin: core.OriginAdmin}
	}
	return id
}

func (rt *runtime) lookupVerifiedPhone(ctx context.Context, p core.PrincipalID) string {
	if p == "" {
		return ""
	}
	var val string
	err := rt.db.QueryRowContext(ctx, `SELECT value FROM contact_identities
		WHERE contact_id = ? AND kind = 'phone' LIMIT 1`, string(p)).Scan(&val)
	if err != nil {
		return ""
	}
	return val
}

func (rt *runtime) isPaused(ctx context.Context) bool {
	ps, err := rt.pauseStatus(ctx)
	if err != nil && ctx.Err() == nil {
		rt.log.Warn("tenant pause check failed", "error", rt.e.redact(err))
	}
	return err != nil || ps.Effective()
}

func (rt *runtime) recordAudit(ctx context.Context, id core.Identity, stage string, decision core.Decision, reason string) {
	if id.Tenant == "" {
		id.Tenant = rt.tenant
	}
	if err := rt.audit.Record(ctx, audit.Event{
		Identity: id,
		Stage:    stage,
		Decision: decision,
		Reason:   reason,
	}); err != nil {
		rt.log.Error("audit record failed", "stage", stage, "error", rt.e.redact(err))
	}
}

// ensureContactAuditSalt ensures every contact has a 16-byte random
// audit_hmac_salt populated on creation (Ley 1581 unlinkable audit_log).
func ensureContactAuditSalt(ctx context.Context, db *sql.DB, principal core.PrincipalID) error {
	if db == nil || principal == "" {
		return nil
	}
	var existing []byte
	err := db.QueryRowContext(ctx, `SELECT audit_hmac_salt FROM contacts WHERE id = ?`, string(principal)).Scan(&existing)
	if errors.Is(err, sql.ErrNoRows) || len(existing) > 0 {
		return nil
	}
	if err != nil {
		return err
	}
	salt := make([]byte, 16)
	if _, err := rand.Read(salt); err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE contacts SET audit_hmac_salt = ? WHERE id = ? AND (audit_hmac_salt IS NULL OR length(audit_hmac_salt) = 0)`,
		salt, string(principal))
	return err
}

// memoryQuotaAdapter adapts plan.Enforcer to memory.Quota.
type memoryQuotaAdapter struct {
	enf *plan.Enforcer
}

func (a memoryQuotaAdapter) CheckMemoryIn(ctx context.Context, _ *sql.Tx, id core.Identity) error {
	if a.enf == nil {
		return nil
	}
	// Enforce plan DB/memory ceiling via WriteMemory validation.
	return a.enf.CheckProfiles(id, 1)
}

type runtimeContextSource struct {
	rt *runtime
}

func (s *runtimeContextSource) Static(_ context.Context, id core.Identity) (contextmgr.Static, error) {
	pc, ok := s.rt.tCfg.Profiles[id.Profile]
	if !ok {
		return contextmgr.Static{}, core.ErrNotFound
	}
	var sk []contextmgr.Skill
	if s.rt.skillsLib != nil {
		if list, err := s.rt.skillsLib.Index(id.Profile); err == nil {
			for _, it := range list {
				sk = append(sk, contextmgr.Skill{Name: it.Name, Description: it.Description})
			}
		}
	}
	return contextmgr.Static{
		GlobalRules:  pc.Instructions.GlobalRules,
		AgentRules:   pc.Instructions.TenantRules,
		Persona:      pc.Instructions.Persona,
		ProfileRules: pc.Instructions.ProfileRules,
		Tone:         pc.Instructions.Tone,
		Skills:       sk,
		OutputRule:   replyguard.OutputRule,
	}, nil
}

func (s *runtimeContextSource) Pinned(ctx context.Context, id core.Identity) ([]contextmgr.Block, error) {
	items, err := s.rt.memory.Pinned(ctx, id, 1500)
	if err != nil {
		return nil, err
	}
	out := make([]contextmgr.Block, 0, len(items))
	for _, it := range items {
		out = append(out, contextmgr.Block{
			Label: contextmgr.LabelMemory,
			Text:  formatMemoryItem(it),
			Trust: it.Provenance,
		})
	}
	return out, nil
}

func (s *runtimeContextSource) Retrieve(ctx context.Context, id core.Identity, query string) ([]contextmgr.Block, error) {
	var out []contextmgr.Block
	ctx = hybrid.ShareQueryVector(ctx)
	if items, err := s.rt.memory.Search(ctx, id, memory.Query{Text: query, Limit: memory.TurnSearchLimit}); err == nil {
		for _, it := range items {
			out = append(out, contextmgr.Block{
				Label: contextmgr.LabelMemory,
				Text:  formatMemoryItem(it),
				Trust: it.Provenance,
			})
		}
	}
	if s.rt.rag != nil {
		if hits, err := s.rt.rag.Search(ctx, id, query, 5); err == nil {
			for _, h := range hits {
				out = append(out, contextmgr.Block{
					Label: contextmgr.LabelDoc,
					Text:  fmt.Sprintf("%s: %s", h.Title, h.Text),
					Trust: h.Trust,
				})
			}
		}
	}
	return out, nil
}

func formatMemoryItem(it memory.Item) string {
	if it.Title != "" {
		return it.Title + ": " + it.Content
	}
	return it.Content
}

func joinInstructions(in config.Instructions) string {
	parts := []string{}
	for _, p := range []string{in.GlobalRules, in.TenantRules, in.Persona, in.ProfileRules, in.Tone} {
		if strings.TrimSpace(p) != "" {
			parts = append(parts, strings.TrimSpace(p))
		}
	}
	return strings.Join(parts, "\n\n")
}

type runtimeEscalator struct {
	rt *runtime
}

func (e *runtimeEscalator) Escalate(ctx context.Context, id core.Identity, reason, summary string) error {
	if id.Conversation == "" {
		return core.ErrInvalidIdentity
	}
	// Verify conversation belongs to id.Profile and fetch contact context for the alert.
	var channel, chatID, principalID string
	err := e.rt.db.QueryRowContext(ctx, `SELECT channel, chat_id, COALESCE(principal_id, '') FROM conversations WHERE id = ? AND profile_id = ?`,
		string(id.Conversation), string(id.Profile)).Scan(&channel, &chatID, &principalID)
	if errors.Is(err, sql.ErrNoRows) {
		return core.ErrPermissionDenied
	}
	if err != nil {
		return err
	}
	opts, suffix := e.rt.handoffRouting(ctx, principalID)
	started, err := e.rt.handoff.StartWith(ctx, id, id.Conversation, handoff.Escalation, reason, opts)
	if err != nil {
		return err
	}
	if started {
		e.rt.publishHandoff(bus.HandoffStarted, id, channel, "", id.Conversation, string(handoff.Escalation)+suffix)
		e.rt.assignAdvisor(ctx, id, channel, "", id.Conversation)
		contactInfo := e.contactSummary(ctx, principalID, channel, chatID)
		alertText := fmt.Sprintf("Escalamiento en %s (%s): %s — %s\n%s", e.rt.tenant, id.Profile, reason, summary, contactInfo)
		if opts.Priority == handoff.PriorityHigh {
			alertText = "[PRIORIDAD ALTA] " + alertText
		}
		if opts.OutOfHours {
			alertText += "\n" + outOfHoursNote
		}
		if e.rt.rtCfg.Handoff.Enabled {
			alertText += "\n" + HandoffHelp(e.rt.tenant, id.Conversation)
		}
		if builtin.DryRun(ctx) {
			// A test run (Engine.Ask) must not page the owner.
			return nil
		}
		if err := e.rt.SendAlert(ctx, fmt.Sprintf("handoff:%s", id.Conversation), alertText); err != nil {
			e.rt.log.Warn("handoff alert incomplete", "conversation", id.Conversation)
		}
	}
	return nil
}

func (e *runtimeEscalator) contactSummary(ctx context.Context, principalID, channel, chatID string) string {
	var name string
	var ids []string
	if principalID != "" {
		_ = e.rt.db.QueryRowContext(ctx, `SELECT COALESCE(display_name, '') FROM contacts WHERE id = ?`, principalID).Scan(&name)
		if rows, err := e.rt.db.QueryContext(ctx, `SELECT external_id FROM contact_identities WHERE contact_id = ? ORDER BY external_id`, principalID); err == nil {
			defer rows.Close()
			for rows.Next() {
				var extID string
				if rows.Scan(&extID) == nil && extID != "" {
					ids = append(ids, extID)
				}
			}
		}
	}
	var parts []string
	if strings.TrimSpace(name) != "" {
		parts = append(parts, "Nombre: "+strings.TrimSpace(name))
	}
	if len(ids) > 0 {
		parts = append(parts, "Tel/ID: "+strings.Join(ids, ", "))
	} else if chatID != "" {
		parts = append(parts, "Chat: "+chatID)
	}
	if channel != "" {
		parts = append(parts, "Canal: "+channel)
	}
	if len(parts) == 0 {
		return "Contacto: sin datos adicionales"
	}
	return "Contacto — " + strings.Join(parts, " | ")
}

func wake(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (rt *runtime) mcpStatus() map[string]error {
	if rt.mcpMgr == nil {
		return nil
	}
	return maps.Clone(rt.mcpMgr.Status())
}
