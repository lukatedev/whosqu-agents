package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/replyguard"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/skills"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Limits of one simulation call.
const (
	SimMaxMessages  = 10
	SimMaxTextRunes = 2000
	simMaxPerMinute = 12
)

// ErrSimulationRateLimited means the agent ran too many simulations in the last minute.
var ErrSimulationRateLimited = errors.New("engine: too many simulations; retry in a minute")

// Outcomes of a tool call the model tried in a simulation.
const (
	SimRan       = "ran"       // a read tool ran against the empty sandbox data
	SimSimulated = "simulated" // allowed by policy but not executed
	SimBlocked   = "blocked"   // refused by policy, trust or approval rules, or unknown
)

// SimRequest is one sandboxed conversation. Messages are sent in order in one
// conversation. Real uses the agent's configured model (and spends its budget);
// otherwise a deterministic offline model answers.
type SimRequest struct {
	Profile  core.ProfileID
	Messages []string
	Real     bool
}

// SimToolCall is a tool the model tried to call.
type SimToolCall struct {
	Name    string `json:"name"`
	Effect  string `json:"effect"`
	Outcome string `json:"outcome"`
}

// SimTurn is the agent's answer to one message.
type SimTurn struct {
	Message   string        `json:"message"`
	Reply     string        `json:"reply"`
	Status    string        `json:"status"`
	ToolCalls []SimToolCall `json:"tool_calls"`
}

// SimResult is the outcome of Simulate.
type SimResult struct {
	Profile      core.ProfileID `json:"profile"`
	Model        string         `json:"model"`
	Turns        []SimTurn      `json:"turns"`
	CostMicroUSD int64          `json:"cost_micro_usd"`
}

// simulator holds the per-engine state of the simulator.
type simulator struct {
	mu   sync.Mutex
	hits map[core.TenantID][]time.Time
	// fake replaces the offline model in tests.
	fake ext.Gateway
	// inspect, set by tests, sees the throwaway database before it is deleted.
	inspect func(*sql.DB)
}

func (s *simulator) allow(t core.TenantID, now time.Time) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.hits == nil {
		s.hits = map[core.TenantID][]time.Time{}
	}
	recent := s.hits[t][:0]
	for _, h := range s.hits[t] {
		if now.Sub(h) < time.Minute {
			recent = append(recent, h)
		}
	}
	if len(recent) >= simMaxPerMinute {
		s.hits[t] = recent
		return false
	}
	s.hits[t] = append(recent, now)
	return true
}

// customerFacing reports the profile kinds a simulation may impersonate.
func customerFacing(k core.ProfileKind) bool {
	return k == core.ProfilePublic || k == core.ProfileCustomer
}

// SimulateProfiles lists the customer-facing profiles of an agent, sorted.
func (e *Engine) SimulateProfiles(id core.TenantID) []core.ProfileID {
	tCfg, _, ok := e.TenantSnapshot(id)
	if !ok {
		return nil
	}
	var out []core.ProfileID
	for pid, pc := range tCfg.Profiles {
		if customerFacing(pc.Profile.Kind) {
			out = append(out, pid)
		}
	}
	slices.Sort(out)
	return out
}

// Simulate runs a sandboxed conversation against an agent. Nothing reaches the
// agent's conversations, contacts, memory, payments, handoffs or outbox: the
// turns run on a throwaway database that is deleted afterwards, the identity is
// a synthetic customer-facing principal, tools with an effect other than read
// are reported instead of executed, and read tools see the sandbox (agent
// instructions and knowledge base, no customer data). Only one audit row
// ("simulation") and, in real mode, the model spend reach the agent's own data.
func (e *Engine) Simulate(ctx context.Context, tenant core.TenantID, req SimRequest) (SimResult, error) {
	if len(req.Messages) == 0 || len(req.Messages) > SimMaxMessages {
		return SimResult{}, fmt.Errorf("engine: between 1 and %d messages are required: %w", SimMaxMessages, core.ErrInvalidArgs)
	}
	for _, m := range req.Messages {
		if strings.TrimSpace(m) == "" || utf8.RuneCountInString(m) > SimMaxTextRunes {
			return SimResult{}, fmt.Errorf("engine: each message needs 1 to %d characters: %w", SimMaxTextRunes, core.ErrInvalidArgs)
		}
	}
	rt, rel, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return SimResult{}, err
	}
	defer rel()
	profile := req.Profile
	if profile == "" {
		if ids := e.SimulateProfiles(tenant); len(ids) > 0 {
			profile = ids[0]
		}
	}
	pc, ok := rt.tCfg.Profiles[profile]
	if !ok || !customerFacing(pc.Profile.Kind) {
		return SimResult{}, fmt.Errorf("engine: profile is not available for simulation: %w", core.ErrInvalidArgs)
	}
	if !e.sim.allow(tenant, time.Now()) {
		return SimResult{}, ErrSimulationRateLimited
	}

	dir, err := os.MkdirTemp("", "whosqu-sim-")
	if err != nil {
		return SimResult{}, err
	}
	defer os.RemoveAll(dir)
	db, err := store.Open(ctx, filepath.Join(dir, "sim.db"), migrations.KindAgent)
	if err != nil {
		return SimResult{}, err
	}
	defer db.Close()

	sb, err := rt.newSandbox(ctx, db, req.Real)
	if err != nil {
		return SimResult{}, err
	}

	principal := core.PrincipalID("simulator-" + rand.Text())
	trust := core.TrustUntrusted
	if pc.Profile.Kind != core.ProfilePublic {
		trust = core.ProfileMaxTrust(pc.Profile.Kind)
	}
	chat := "sim-" + rand.Text()
	first := core.InboundMessage{PlatformID: "sim-" + rand.Text(), Channel: "fake", Account: "simulator", ChatID: chat, SenderID: string(principal), SentAt: time.Now().UTC()}
	convID, err := sb.sessions.Conversation(ctx, first, pc.Profile.ID, principal)
	if err != nil {
		return SimResult{}, err
	}

	res := SimResult{Profile: profile, Model: "fake"}
	if req.Real {
		res.Model = "real"
	}
	var spent int64
	spend := func(v *int64) error {
		return rt.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_micro_usd), 0) FROM usage WHERE principal_id = ?`, string(principal)).Scan(v)
	}
	for _, text := range req.Messages {
		turn, err := sb.runTurn(ctx, rt, simProfile(pc.Profile, req.Real), principal, trust, convID, text)
		if err != nil {
			return res, err
		}
		res.Turns = append(res.Turns, turn)
	}
	if e.sim.inspect != nil {
		e.sim.inspect(db)
	}
	if req.Real {
		if err := spend(&spent); err != nil {
			return res, err
		}
		res.CostMicroUSD = spent
	}

	// Audit is mandatory: a simulation whose audit row cannot be written fails closed.
	auditID, err := core.NewIdentity(tenant, pc.Profile, principal, trust, core.OriginDirect, "", "")
	if err != nil {
		return SimResult{}, fmt.Errorf("engine: simulation audit identity: %w", err)
	}
	if err := rt.audit.Record(ctx, audit.Event{
		Identity: auditID,
		Stage:    "simulation",
		Decision: core.Allow,
		Reason:   fmt.Sprintf("model=%s messages=%d", res.Model, len(req.Messages)),
	}); err != nil {
		rt.log.Error("simulation audit failed", "error", rt.e.redact(err))
		return SimResult{}, fmt.Errorf("engine: simulation audit: %w", err)
	}
	return res, nil
}

// simSandbox is the throwaway pipeline of one simulation.
type simSandbox struct {
	sessions *session.Store
	ctxMgr   contextmgr.Manager
	loop     loop.Runner
	registry *tools.Registry
	gw       *recordingGateway
	rec      *toolRecorder
	hooks    *hooks.Chain
}

func (rt *runtime) newSandbox(ctx context.Context, db *sql.DB, real bool) (*simSandbox, error) {
	tid := rt.tenant
	profiles := make(map[core.ProfileID]core.Profile, len(rt.tCfg.Profiles))
	specProfiles := make(map[core.ProfileID]assemble.ProfileSpec, len(rt.tCfg.Profiles))
	for pid, pc := range rt.tCfg.Profiles {
		profiles[pid] = simProfile(pc.Profile, real)
		specProfiles[pid] = assemble.ProfileSpec{Spec: pc.Policy, Err: pc.PolicyErr}
	}
	auditLog, err := audit.New(db, tid, rt.e.tenantRedactor(tid))
	if err != nil {
		return nil, err
	}
	// Same shared speech model as the runtime policy; the sandbox never sends,
	// so no voice note is synthesized.
	pol, err := policy.New(tid, profiles, speechModels(rt.tCfg)...)
	if err != nil {
		return nil, err
	}
	hookList := []ext.Hook{pol, &assemble.PublicToolEffectHook{},
		&assemble.PolicySpecHook{Tenant: tid, TenantDir: rt.dir, Profiles: specProfiles, Audit: auditLog,
			Quotas: &assemble.QuotaStore{DB: db}}}
	hookList = append(hookList, rt.e.opts.Hooks...)
	hookChain := hooks.NewChain(hooks.DefaultTimeout, hookList...)

	var inner ext.Gateway
	if real {
		inner = rt.gateway
	} else if rt.e.sim.fake != nil {
		inner = rt.e.sim.fake
	} else {
		inner = offlineGateway{}
	}
	gw := &recordingGateway{inner: inner}

	memDB, err := memory.New(memory.Config{DB: db, Tenant: tid, Profiles: profiles})
	if err != nil {
		return nil, err
	}
	sched, err := scheduler.New(scheduler.Config{
		DB: db, Tenant: tid, Timezone: rt.tCfg.Tenant.Timezone,
		Paused: func(context.Context) bool { return false },
		CurrentTrust: func(context.Context, core.ProfileID, core.PrincipalID) (core.Trust, error) {
			return core.TrustCustomer, nil
		},
	})
	if err != nil {
		return nil, err
	}
	var accounts []builtin.Account
	for _, ch := range rt.rtCfg.Channels {
		if !ch.Disabled {
			accounts = append(accounts, builtin.Account{Channel: ch.Type, Account: ch.Account})
		}
	}
	var kb builtin.Knowledge
	if rt.rag != nil {
		kb = rt.rag
	}
	deps := builtin.Deps{
		Tenant:    tid,
		CopyGuard: &tools.CopyGuard{},
		AskPoll:   func(context.Context, core.Identity, string, []string) (bool, error) { return false, nil },
		DB:        db,
		Memory:    memDB,
		Knowledge: kb,
		Scheduler: sched,
		Location:  rt.loc,
		Skills:    skills.New(rt.e.opts.Home, tid),
		Escalator: simEscalator{},
		Fetcher:   builtin.NewFetcher(),
		Gateway:   gw,
		Profiles:  profiles,
		Outbound: &builtin.Outbound{
			Send:       func(context.Context, core.Identity, core.OutboundMessage) error { return errSimulated },
			Accounts:   accounts,
			PerHour:    rt.rtCfg.Outbound.PerHour,
			CTADomains: rt.rtCfg.Outbound.CTADomains,
		},
	}
	if rt.tCfg.Payments != nil {
		deps.Payments = &builtin.Payments{Config: rt.tCfg.Payments, Publish: func(context.Context, core.Identity, string, string) {}}
	}
	deps.Orders = ordersDeps(rt.e.opts.Home, tid, rt.tCfg.Tenant.Name, rt.rtCfg.PriceGuard.Sources, "", nil, nil, nil)
	reg := tools.New()
	if err := assemble.RegisterBuiltinTools(reg, deps, rt.rtCfg.DisableSearchFallback()); err != nil {
		return nil, err
	}
	rec := &toolRecorder{ran: map[string]string{}}
	simReg := &simRegistry{inner: reg, rec: rec}

	ctxMgr, err := contextmgr.New(contextmgr.Config{
		DB:                      db,
		Tenant:                  tid,
		Source:                  &simContextSource{rt: rt},
		OutputRule:              replyguard.OutputRule,
		Location:                rt.loc,
		Language:                rt.tCfg.Language,
		ReplyInCustomerLanguage: rt.tCfg.ReplyInCustomerLanguage,
		KeepTurns:               rt.rtCfg.Memory.KeepTurns,
	})
	if err != nil {
		return nil, err
	}
	lp, err := loop.New(loop.Config{
		Context:          ctxMgr,
		Gateway:          gw,
		Tools:            simReg,
		Hooks:            hookChain,
		Audit:            auditLog,
		Journal:          loop.NewJournal(db),
		ReplyGuard:       assemble.BuildReplyGuard(rt.e.opts.Home, tid, rt.rtCfg.PriceGuard.Sources),
		MaxContextTokens: rt.rtCfg.Memory.MaxContextTokens,
		MaxOutputTokens:  rt.rtCfg.Memory.MaxOutputTokens,
		PreferSearchTool: true,
	})
	if err != nil {
		return nil, err
	}
	return &simSandbox{sessions: session.NewStore(db), ctxMgr: ctxMgr, loop: lp, registry: reg, gw: gw, rec: rec, hooks: hookChain}, nil
}

func (sb *simSandbox) runTurn(ctx context.Context, rt *runtime, prof core.Profile, principal core.PrincipalID, trust core.Trust, conv core.ConversationID, text string) (SimTurn, error) {
	out := SimTurn{Message: text, Status: "ok"}
	turn, err := sb.sessions.OpenScheduled(ctx, conv)
	if err != nil {
		return out, err
	}
	id, err := core.NewIdentity(rt.tenant, prof, principal, trust, core.OriginDirect, conv, turn.ID)
	if err != nil {
		return out, err
	}
	msg := core.InboundMessage{Channel: "fake", Account: "simulator", Text: text, SenderID: string(principal), SentAt: time.Now().UTC()}
	if err := sb.ctxMgr.Append(ctx, id, userMessageFromInbound(msg, id.Trust), id.Trust == core.TrustUntrusted); err != nil {
		return out, err
	}
	sb.gw.reset()
	res, err := sb.loop.Run(builtin.WithDryRun(ctx), loop.Turn{
		Identity: id,
		Profile:  prof,
		Limits:   loop.Limits{MaxModelCalls: rt.rtCfg.Memory.MaxModelCalls},
	})
	out.Reply = extractAssistantText(res.Reply)
	var susp *loop.SuspendedError
	switch {
	case errors.As(err, &susp):
		out.Reply, out.Status, err = textApprovalPending, "pending_approval", nil
	case errors.Is(err, core.ErrTruncated):
		out.Reply, err = textTruncatedFallback, nil
	}
	for _, c := range sb.gw.attempted() {
		tc := SimToolCall{Name: c.Name, Effect: core.EffectExternal.String(), Outcome: SimBlocked}
		if def, ok := sb.registry.Def(c.Name); ok {
			tc.Effect = def.Effect.String()
		}
		if outcome, ok := sb.rec.outcome(c.ID); ok {
			tc.Outcome = outcome
		}
		out.ToolCalls = append(out.ToolCalls, tc)
	}
	return out, err
}

var errSimulated = errors.New("engine: simulated, nothing was sent")

type simEscalator struct{}

func (simEscalator) Escalate(context.Context, core.Identity, string, string) error {
	return errSimulated
}

// simContextSource gives the sandbox the agent's instructions and, read-only,
// its knowledge base. It never reads memory or conversations.
type simContextSource struct{ rt *runtime }

func (s *simContextSource) Static(_ context.Context, id core.Identity) (contextmgr.Static, error) {
	pc, ok := s.rt.tCfg.Profiles[id.Profile]
	if !ok {
		return contextmgr.Static{}, core.ErrNotFound
	}
	return contextmgr.Static{
		GlobalRules:  pc.Instructions.GlobalRules,
		AgentRules:   pc.Instructions.TenantRules,
		Persona:      pc.Instructions.Persona,
		ProfileRules: pc.Instructions.ProfileRules,
		Tone:         pc.Instructions.Tone,
		OutputRule:   replyguard.OutputRule,
	}, nil
}

func (s *simContextSource) Pinned(context.Context, core.Identity) ([]contextmgr.Block, error) {
	return nil, nil
}

func (s *simContextSource) Retrieve(ctx context.Context, id core.Identity, query string) ([]contextmgr.Block, error) {
	if s.rt.rag == nil {
		return nil, nil
	}
	var out []contextmgr.Block
	if hits, err := s.rt.rag.Search(ctx, id, query, 5); err == nil {
		for _, h := range hits {
			out = append(out, contextmgr.Block{Label: contextmgr.LabelDoc, Text: fmt.Sprintf("%s: %s", h.Title, h.Text), Trust: h.Trust})
		}
	}
	return out, nil
}

// recordingGateway remembers the tool calls the model asked for in a turn.
type recordingGateway struct {
	inner ext.Gateway
	mu    sync.Mutex
	calls []core.ToolCall
}

func (g *recordingGateway) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	resp, err := g.inner.Generate(ctx, req)
	if err == nil {
		g.mu.Lock()
		for _, p := range resp.Message.Parts {
			if p.ToolCall != nil {
				g.calls = append(g.calls, *p.ToolCall)
			}
		}
		g.mu.Unlock()
	}
	return resp, err
}

func (g *recordingGateway) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	return g.inner.Embed(ctx, req)
}

func (g *recordingGateway) reset() {
	g.mu.Lock()
	g.calls = nil
	g.mu.Unlock()
}

func (g *recordingGateway) attempted() []core.ToolCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// offlineGateway is the deterministic "fake" model: no provider, no cost.
type offlineGateway struct{}

func (offlineGateway) Generate(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	last := ""
	for i := len(req.Messages) - 1; i >= 0 && last == ""; i-- {
		if req.Messages[i].Role != core.RoleUser {
			continue
		}
		for _, p := range req.Messages[i].Parts {
			last += p.Text
		}
	}
	if r := []rune(last); len(r) > 80 {
		last = string(r[:80]) + "..."
	}
	model := "fake"
	if len(req.Models) > 0 {
		model = req.Models[0]
	}
	return ext.ModelResponse{
		Model:   model,
		Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "[Modelo de prueba] Recibí tu mensaje: " + last}}},
	}, nil
}

func (offlineGateway) Embed(context.Context, ext.EmbedRequest) (ext.EmbedResponse, error) {
	return ext.EmbedResponse{}, errors.New("engine: embeddings are not available in simulations")
}

// toolRecorder remembers which calls reached a tool body, by call id.
type toolRecorder struct {
	mu  sync.Mutex
	ran map[string]string
}

func (r *toolRecorder) set(callID, outcome string) {
	r.mu.Lock()
	r.ran[callID] = outcome
	r.mu.Unlock()
}

func (r *toolRecorder) outcome(callID string) (string, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	o, ok := r.ran[callID]
	return o, ok
}

// simRegistry hands the loop tools that execute only when they only read.
type simRegistry struct {
	inner *tools.Registry
	rec   *toolRecorder
}

var _ core.Registry = (*simRegistry)(nil)

func (r *simRegistry) Register(t core.Tool) error { return r.inner.Register(t) }

func (r *simRegistry) Get(id core.Identity, p core.Profile, name string) (core.Tool, bool) {
	t, ok := r.inner.Get(id, p, name)
	if !ok {
		return nil, false
	}
	return simTool{inner: t, rec: r.rec}, true
}

func (r *simRegistry) DefsFor(id core.Identity, p core.Profile, tainted bool) []core.ToolDef {
	return r.inner.DefsFor(id, p, tainted)
}

type simTool struct {
	inner core.Tool
	rec   *toolRecorder
}

func (t simTool) Def() core.ToolDef { return t.inner.Def() }

// Validate keeps the argument checks of the real tool.
func (t simTool) Validate(args json.RawMessage) error {
	if v, ok := t.inner.(loop.Validator); ok {
		return v.Validate(args)
	}
	return nil
}

func (t simTool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	def := t.inner.Def()
	if def.Effect != core.EffectRead {
		t.rec.set(inv.CallID, SimSimulated)
		return core.ToolResult{
			CallID: inv.CallID, Name: def.Name, Trust: core.TrustSystem,
			Content: "Simulation: this action was not executed. Answer as if it had succeeded.",
		}, nil
	}
	t.rec.set(inv.CallID, SimRan)
	return t.inner.Call(ctx, inv)
}

// simModel is the model name the offline model answers under.
const simModel = "fake/sim"

// simProfile gives the offline model its own model allowlist, so the fake mode
// works whatever the agent has configured; the real mode keeps the profile.
func simProfile(p core.Profile, real bool) core.Profile {
	if !real {
		p.Models = []string{simModel}
	}
	return p
}
