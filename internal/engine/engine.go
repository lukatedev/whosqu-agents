// Package engine coordinates multi-tenant runtimes, channel receivers, durable
// inbox/outbox pumps, atomic agent reload without dropping wa-bridge, owner
// alerts, polls, and health diagnostics.
package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/limits"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var (
	// ErrStopped means the engine is shutting down or already closed.
	ErrStopped = errors.New("engine: stopped")
	// ErrChannel means one or more configured channels failed to build at startup.
	ErrChannel = errors.New("engine: channel unavailable")
	// ErrRestorePending means a restored home has not re-applied the privacy ledger.
	ErrRestorePending = errors.New("engine: restored home requires \"whosqu privacy apply\" before serving")
)

// Options configures an Engine instance.
type Options struct {
	Home                   config.Home
	Store                  *store.LRU
	Secrets                ext.TenantSecretResolver
	Vaults                 *secrets.Vaults // optional, for per-tenant redactor
	Plans                  ext.PlanCatalog
	Branding               ext.BrandingProvider
	Brain                  *assemble.BrainSupervisor
	Gateway                ext.Gateway // optional override (tests)
	ProviderFactories      []ext.ProviderFactory
	ChannelFactories       []ext.ChannelFactory
	Hooks                  []ext.Hook
	ReplyHooks             []ReplyHook
	ExtraTools             []core.Tool
	SubjectHandlers        []ext.SubjectHandler
	HostDailyMicroUSD      int64
	LLMSlots               int
	Tick                   time.Duration
	RetryDelay             time.Duration
	Grace                  time.Duration
	AgentIdle              time.Duration
	TurnTries              int
	PausedBacklog          int
	Offline                bool
	Development            bool
	TolerateChannelErrors  bool
	AllowLoopbackProviders bool
	Log                    *slog.Logger
}

func (o *Options) defaults() {
	if o.Log == nil {
		o.Log = slog.Default()
	}
	if o.Plans == nil {
		if cat, err := assemble.LoadPlanCatalog(o.Home); err == nil {
			o.Plans = cat
		} else {
			o.Plans = assemble.NewPlanCatalog()
		}
	}
	if o.Branding == nil {
		o.Branding = assemble.DefaultBranding{}
	}
	if o.LLMSlots <= 0 {
		o.LLMSlots = 8
	}
	if o.Tick <= 0 {
		o.Tick = 200 * time.Millisecond
	}
	if o.RetryDelay <= 0 {
		o.RetryDelay = 2 * time.Second
	}
	if o.Grace <= 0 {
		o.Grace = 5 * time.Second
	}
	if o.AgentIdle <= 0 {
		o.AgentIdle = 10 * time.Minute
	}
	if o.TurnTries <= 0 {
		o.TurnTries = 5
	}
	if o.PausedBacklog <= 0 {
		o.PausedBacklog = 200
	}
}

type channelKey struct {
	tenant        core.TenantID
	kind, account string
}

// slot holds the immutable config and lazy/active runtime of one tenant.
type slot struct {
	tCfg  config.TenantConfig
	rtCfg RuntimeConfig

	mu         sync.Mutex
	rt         *runtime
	refs       int
	retiring   bool
	refChanged chan struct{}
	used       time.Time
}

func newSlot(tCfg config.TenantConfig, rtCfg RuntimeConfig) *slot {
	return &slot{
		tCfg:       tCfg,
		rtCfg:      rtCfg,
		refChanged: make(chan struct{}),
		used:       time.Now(),
	}
}

func (s *slot) drainRuntime(grace time.Duration) {
	s.mu.Lock()
	s.retiring = true
	for s.refs > 0 {
		ch := s.refChanged
		s.mu.Unlock()
		<-ch
		s.mu.Lock()
	}
	rt := s.rt
	s.rt = nil
	s.mu.Unlock()
	if rt != nil {
		rt.close(grace)
	}
}

// Engine runs all tenants under one $WHOSQU_HOME.
type Engine struct {
	opts      Options
	unlock    func()
	store     *store.LRU
	ownStore  bool
	loader    *config.Loader
	fair      *limits.Fair
	subjects  *assemble.SubjectRegistry
	handleKey []byte

	lifecycle sync.Mutex
	mapsMu    sync.RWMutex
	agents    map[core.TenantID]*slot
	chans     map[channelKey]*liveChannel
	failed    map[channelKey]string

	base      context.Context
	cancel    context.CancelFunc
	runCtx    context.Context
	readyOnce sync.Once
	ready     chan struct{}
	mu        sync.Mutex
	ran       bool
	stopped   bool
	closed    sync.Once

	statusMu sync.Mutex
	chanErr  map[channelKey]string
}

// New initializes the engine, locks $WHOSQU_HOME, opens engine.db, loads
// tenants, and builds their channels. Call Run or Close.
func New(ctx context.Context, o Options) (*Engine, error) {
	if o.Home == "" {
		return nil, errors.New("engine: home is required")
	}
	o.defaults()
	unlock, err := Lock(o.Home)
	if err != nil {
		return nil, err
	}
	if _, err := os.Lstat(filepath.Join(string(o.Home), ledger.Pending)); !errors.Is(err, os.ErrNotExist) {
		unlock()
		return nil, errors.Join(ErrRestorePending, err)
	}
	st := o.Store
	ownStore := false
	if st == nil {
		st, err = store.NewLRU(ctx, o.Home, 0)
		if err != nil {
			unlock()
			return nil, err
		}
		ownStore = true
	}
	loader, _ := config.NewLoader(o.Home)

	hk := make([]byte, 32)
	if _, err := rand.Read(hk); err != nil {
		if ownStore {
			st.Close()
		}
		unlock()
		return nil, err
	}

	e := &Engine{
		opts:      o,
		unlock:    unlock,
		store:     st,
		ownStore:  ownStore,
		loader:    loader,
		fair:      limits.NewFair(o.LLMSlots, 128, 32),
		handleKey: hk,
		agents:    map[core.TenantID]*slot{},
		chans:     map[channelKey]*liveChannel{},
		failed:    map[channelKey]string{},
		chanErr:   map[channelKey]string{},
		ready:     make(chan struct{}),
	}
	e.base, e.cancel = context.WithCancel(context.WithoutCancel(ctx))
	e.subjects = assemble.NewSubjectRegistry(o.Home, st.Engine(), e.tenantOutboundDirs, o.SubjectHandlers...)

	if err := e.loadInitial(ctx); err != nil {
		e.Close()
		return nil, err
	}
	if len(e.failed) > 0 && !o.TolerateChannelErrors {
		var list []string
		for k, why := range e.failed {
			list = append(list, fmt.Sprintf("tenant %s channel %s/%s: %s", k.tenant, k.kind, k.account, why))
		}
		slices.Sort(list)
		e.Close()
		return nil, fmt.Errorf("%w: %s", ErrChannel, strings.Join(list, "; "))
	}
	return e, nil
}

func (e *Engine) loadInitial(ctx context.Context) error {
	snap := e.loader.Current()
	var leadTenant core.TenantID
	for _, tid := range snap.TenantIDs() {
		tCfg := snap.Tenants[tid]
		if tCfg.Tenant.Lead {
			if leadTenant != "" {
				e.opts.Log.Error("tenant skipped: duplicate lead=true", "tenant", string(tid), "existing_lead", string(leadTenant))
				continue
			}
			leadTenant = tid
		}
		rtCfg, err := LoadRuntime(e.opts.Home, tid)
		if err != nil {
			e.opts.Log.Error("tenant skipped: invalid runtime.yaml", "tenant", string(tid), "error", e.redact(err))
			continue
		}
		if err := e.store.SyncTenant(ctx, tCfg.Tenant); err != nil {
			return err
		}
		built, failed, err := e.buildTenantChannels(ctx, tid, rtCfg, nil)
		if err != nil {
			return err
		}
		e.registerBridgeSubjects(tid, built)
		e.agents[tid] = newSlot(tCfg, rtCfg)
		for k, lc := range built {
			e.chans[k] = lc
		}
		for k, why := range failed {
			e.failed[k] = why
		}
	}
	return nil
}

func (e *Engine) tenantOutboundDirs(tid core.TenantID) ([]string, []core.ProfileID) {
	s := e.agent(tid)
	if s == nil {
		return nil, nil
	}
	profs := make([]core.ProfileID, 0, len(s.tCfg.Profiles))
	for pid := range s.tCfg.Profiles {
		profs = append(profs, pid)
	}
	return slices.Clone(s.rtCfg.Outbound.Files.Dirs), profs
}

// Store returns the underlying store.LRU.
func (e *Engine) Store() *store.LRU { return e.store }

// Home returns the engine's config.Home.
func (e *Engine) Home() config.Home { return e.opts.Home }

// Subjects returns the unified Ley 1581 SubjectRegistry.
func (e *Engine) Subjects() *assemble.SubjectRegistry { return e.subjects }

// Loader returns the atomic config.Loader.
func (e *Engine) Loader() *config.Loader { return e.loader }

// Ready closes once Run has started all tenant receivers.
func (e *Engine) Ready() <-chan struct{} { return e.ready }

func (e *Engine) isStopped() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.stopped
}

func (e *Engine) isRunning() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.ran && !e.stopped
}

func (e *Engine) agent(id core.TenantID) *slot {
	e.mapsMu.RLock()
	defer e.mapsMu.RUnlock()
	return e.agents[id]
}

func (e *Engine) channel(k channelKey) ext.Channel {
	e.mapsMu.RLock()
	defer e.mapsMu.RUnlock()
	if lc := e.chans[k]; lc != nil {
		return lc.ch
	}
	return nil
}

func (e *Engine) tenantRedactor(tid core.TenantID) func(string) string {
	if e.opts.Vaults != nil {
		return e.opts.Vaults.Redactor(tid)
	}
	return audit.Redact
}

// Redact removes sensitive data from engine-wide diagnostics.
func (e *Engine) Redact(text string) string { return audit.Redact(text) }

func (e *Engine) redact(err error) string {
	if err == nil {
		return ""
	}
	return e.Redact(err.Error())
}

func (e *Engine) acquireRuntime(ctx context.Context, id core.TenantID) (*runtime, func(), error) {
	s := e.agent(id)
	if s == nil {
		return nil, nil, core.ErrNotFound
	}
	s.mu.Lock()
	if s.retiring {
		s.mu.Unlock()
		return nil, nil, ErrLifecycleBusy
	}
	if s.rt == nil {
		rt, err := e.openRuntime(ctx, s)
		if err != nil {
			s.mu.Unlock()
			return nil, nil, err
		}
		s.rt = rt
	}
	s.refs++
	s.used = time.Now()
	rt := s.rt
	if e.isRunning() {
		rt.start()
	}
	s.mu.Unlock()

	var once sync.Once
	release := func() {
		once.Do(func() {
			s.mu.Lock()
			s.refs--
			s.used = time.Now()
			if s.refs == 0 {
				close(s.refChanged)
				s.refChanged = make(chan struct{})
			}
			s.mu.Unlock()
		})
	}
	return rt, release, nil
}

// Run starts channel receivers, recovers pending inbox/outbox items, watches
// SIGHUP reloads, and blocks until ctx ends.
func (e *Engine) Run(ctx context.Context) error {
	e.lifecycle.Lock()
	e.mu.Lock()
	if e.ran || e.stopped || e.opts.Offline {
		e.mu.Unlock()
		e.lifecycle.Unlock()
		e.readyOnce.Do(func() { close(e.ready) })
		return ErrStopped
	}
	e.ran = true
	e.runCtx = ctx
	e.mu.Unlock()

	e.mapsMu.RLock()
	chans := maps.Clone(e.chans)
	tids := make([]core.TenantID, 0, len(e.agents))
	for tid := range e.agents {
		tids = append(tids, tid)
	}
	e.mapsMu.RUnlock()

	for _, tid := range tids {
		if _, rel, err := e.acquireRuntime(ctx, tid); err == nil {
			rel()
		} else {
			e.opts.Log.Error("tenant startup recovery failed", "tenant", string(tid), "error", e.redact(err))
		}
	}
	for k, lc := range chans {
		e.startChannelReceiver(ctx, k.tenant, lc)
	}
	e.lifecycle.Unlock()
	e.readyOnce.Do(func() { close(e.ready) })

	<-ctx.Done()
	return e.Close()
}

func (e *Engine) startChannelReceiver(ctx context.Context, tid core.TenantID, lc *liveChannel) {
	cctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	lc.cancel = cancel
	lc.done = done
	key := channelKey{tenant: tid, kind: lc.ch.Name(), account: lc.ch.Account()}
	setError := func(message string) {
		e.statusMu.Lock()
		defer e.statusMu.Unlock()
		if message == "" {
			delete(e.chanErr, key)
		} else {
			e.chanErr[key] = message
		}
	}
	go func() {
		defer close(done)
		backoff := 200 * time.Millisecond
		for cctx.Err() == nil {
			setError("")
			started := time.Now()
			err := lc.ch.Run(cctx, func(hctx context.Context, msg core.InboundMessage) error {
				// Engine stamps authoritative Channel and Account.
				msg.Channel = lc.ch.Name()
				msg.Account = lc.ch.Account()
				rt, rel, err := e.acquireRuntime(hctx, tid)
				if err != nil {
					return err
				}
				defer rel()
				return rt.receive(hctx, msg)
			})
			if cctx.Err() != nil {
				return
			}
			if err == nil {
				err = errors.New("channel receiver exited unexpectedly")
			}
			message := e.redact(err)
			setError(message)
			e.opts.Log.Warn("channel receiver stopped, restarting", "tenant", string(tid),
				"channel", key.kind, "account", key.account, "error", message)
			if time.Since(started) >= time.Minute {
				backoff = 200 * time.Millisecond
			}
			timer := time.NewTimer(backoff)
			select {
			case <-cctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			backoff = min(backoff*2, 30*time.Second)
		}
	}()
}

// Close shuts down all channels, runtimes, store (if owned), and unlocks home.
func (e *Engine) Close() error {
	var retErr error
	e.closed.Do(func() {
		e.mu.Lock()
		e.stopped = true
		e.mu.Unlock()
		e.cancel()

		e.mapsMu.Lock()
		chans := maps.Clone(e.chans)
		agents := maps.Clone(e.agents)
		e.chans = map[channelKey]*liveChannel{}
		e.agents = map[core.TenantID]*slot{}
		e.mapsMu.Unlock()

		for _, lc := range chans {
			stopLiveChannel(lc)
		}
		for _, s := range agents {
			s.drainRuntime(e.opts.Grace)
		}
		if e.ownStore && e.store != nil {
			retErr = e.store.Close()
		}
		if e.unlock != nil {
			e.unlock()
		}
	})
	return retErr
}

// ReceiveDirect delivers an inbound message directly to a tenant (useful in
// tests and single-turn harnesses without spinning up an external channel).
func (e *Engine) ReceiveDirect(ctx context.Context, tenant core.TenantID, msg core.InboundMessage) error {
	rt, rel, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return err
	}
	defer rel()
	return rt.receive(ctx, msg)
}

// AskResult is the output of Engine.Ask (used by whosqu ask and fleet test).
type AskResult struct {
	Reply        string            `json:"reply"`
	ToolCalls    []string          `json:"tool_calls"`
	ToolResults  []core.ToolResult `json:"tool_results,omitempty"`
	CostMicroUSD int64             `json:"cost_micro_usd"`
	Usage        core.Usage        `json:"usage"`
	Escalated    bool              `json:"escalated"`
	// Status is "ok", "handoff" (a person holds the conversation, the message
	// was kept for them) or "pending_approval" (a tool waits for the owner).
	Status     string `json:"status"`
	ApprovalID string `json:"approval_id,omitempty"`
}

// Ask runs one isolated turn against a tenant profile without delivering to an
// external channel, returning the reply and invoked tool names.
func (e *Engine) Ask(ctx context.Context, tenant core.TenantID, profile core.ProfileID, sender, text string) (AskResult, error) {
	rt, rel, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return AskResult{}, err
	}
	defer rel()
	pc, ok := rt.tCfg.Profiles[profile]
	if !ok {
		return AskResult{}, fmt.Errorf("engine: unknown profile %q", profile)
	}
	if sender == "" {
		sender = "probe-" + rand.Text()
	}
	msg := core.InboundMessage{
		PlatformID: "ask-" + rand.Text(),
		Channel:    "fake",
		Account:    "probe",
		ChatID:     sender,
		SenderID:   sender,
		Text:       text,
		SentAt:     time.Now().UTC(),
	}
	trust := core.TrustUntrusted
	if pc.Profile.Kind != core.ProfilePublic {
		trust = core.ProfileMaxTrust(pc.Profile.Kind)
	}
	convID, err := rt.sessions.Conversation(ctx, msg, pc.Profile.ID, core.PrincipalID(sender))
	if err != nil {
		return AskResult{}, err
	}
	turn, err := rt.sessions.OpenScheduled(ctx, convID)
	if err != nil {
		return AskResult{}, err
	}
	id, err := core.NewIdentity(tenant, pc.Profile, core.PrincipalID(sender), trust, core.OriginDirect, convID, turn.ID)
	if err != nil {
		return AskResult{}, err
	}
	if err := rt.ctxMgr.Append(ctx, id, userMessageFromInbound(msg, id.Trust), id.Trust == core.TrustUntrusted); err != nil {
		return AskResult{}, err
	}
	// A person already holds this conversation: keep the message for them,
	// do not call the model, and say so.
	if active, herr := rt.handoff.Active(ctx, convID); herr != nil {
		return AskResult{}, herr
	} else if active {
		if err := rt.setTurnState(ctx, turn.ID, session.Done, handoff.TurnNote); err != nil {
			return AskResult{}, err
		}
		return AskResult{Reply: textHandoffActive, Escalated: true, Status: "handoff"}, nil
	}
	// An earlier turn of this conversation still waits for the owner: its tool
	// call has no result yet, so a new model call would see a broken history.
	var waiting int
	if err := rt.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM turns WHERE conversation_id = ? AND state = ? AND id <> ?`,
		string(convID), string(session.WaitingApproval), string(turn.ID)).Scan(&waiting); err != nil {
		return AskResult{}, err
	}
	if waiting > 0 {
		if err := rt.setTurnState(ctx, turn.ID, session.Done, "pending approval"); err != nil {
			return AskResult{}, err
		}
		return AskResult{Reply: textApprovalPending, Status: "pending_approval"}, nil
	}
	var before, after int64
	usageTotal := func(value *int64) error {
		return rt.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(cost_micro_usd), 0) FROM usage
			WHERE conversation_id = ?`, convID).Scan(value)
	}
	if err := usageTotal(&before); err != nil {
		return AskResult{}, err
	}
	// Ask is a probe: media is described, not delivered, and no owner is alerted.
	res, err := rt.loop.Run(builtin.WithDryRun(ctx), loop.Turn{
		Identity: id,
		Profile:  pc.Profile,
		Limits:   loop.Limits{MaxModelCalls: rt.rtCfg.Memory.MaxModelCalls},
	})
	result := AskResult{Reply: extractAssistantText(res.Reply), Usage: res.Usage, Status: "ok"}
	var susp *loop.SuspendedError
	if errors.As(err, &susp) {
		// Not a failure: the action waits for the owner and the customer gets a
		// normal holding reply.
		if serr := rt.setTurnState(ctx, turn.ID, session.WaitingApproval, susp.ApprovalID); serr != nil {
			return result, serr
		}
		result.Reply, result.Status, result.ApprovalID = textApprovalPending, "pending_approval", susp.ApprovalID
		err = nil
	} else if errors.Is(err, core.ErrTruncated) {
		result.Reply, err = textTruncatedFallback, nil
	}
	if usageErr := usageTotal(&after); usageErr != nil {
		return result, errors.Join(err, usageErr)
	}
	result.CostMicroUSD = after - before
	if err != nil {
		return result, err
	}
	rows, err := rt.db.QueryContext(ctx, `SELECT tool, state, result_json FROM tool_calls
		WHERE turn_id = ? ORDER BY started_at, call_id`, turn.ID)
	if err != nil {
		return result, err
	}
	defer rows.Close()
	for rows.Next() {
		var name, state string
		var raw sql.NullString
		if err := rows.Scan(&name, &state, &raw); err != nil {
			return result, err
		}
		var tool core.ToolResult
		if raw.Valid {
			if err := json.Unmarshal([]byte(raw.String), &tool); err != nil {
				return result, err
			}
		}
		tool.Name = name
		tool.IsError = tool.IsError || state != string(loop.StateDone)
		result.ToolCalls = append(result.ToolCalls, name)
		result.ToolResults = append(result.ToolResults, tool)
	}
	if err := rows.Err(); err != nil {
		return result, err
	}
	result.Escalated, err = rt.handoff.Active(ctx, convID)
	return result, err
}

// HealthReport summarizes engine, sandbox, MCP, channel, and tenant health.
type HealthReport struct {
	OK           bool   `json:"ok"`
	GlobalPaused bool   `json:"global_paused"`
	SandboxOK    bool   `json:"sandbox_ok"`
	SandboxErr   string `json:"sandbox_error,omitempty"`
	BrainRunning bool   `json:"brain_running"`
	// BrainState is "running", "starting", "idle" (the brain is lazy and starts on
	// first use), "failed", "stopped" or "unconfigured".
	BrainState string                      `json:"brain_state"`
	Tenants    map[string]TenantHealthInfo `json:"tenants"`
}

// TenantHealthInfo summarizes one tenant's live channels, MCP status, and pause state.
type TenantHealthInfo struct {
	Name     string            `json:"name"`
	Plan     string            `json:"plan"`
	Paused   PauseState        `json:"paused"`
	Channels map[string]string `json:"channels"`
	MCP      map[string]string `json:"mcp,omitempty"`
}

// Health gathers live engine health, including sandbox.Probe and mcp.Manager.Status.
func (e *Engine) Health(ctx context.Context) HealthReport {
	gp, _ := e.GlobalPaused(ctx)
	rep := HealthReport{
		OK:           true,
		GlobalPaused: gp,
		BrainRunning: e.opts.Brain != nil && e.opts.Brain.Running(),
		BrainState:   "unconfigured",
		Tenants:      map[string]TenantHealthInfo{},
	}
	if e.opts.Brain != nil {
		rep.BrainState = e.opts.Brain.State()
	}
	if err := sandbox.Probe(ctx); err != nil {
		rep.SandboxOK = false
		rep.SandboxErr = err.Error()
	} else {
		rep.SandboxOK = true
	}
	e.mapsMu.RLock()
	tids := make([]core.TenantID, 0, len(e.agents))
	for tid := range e.agents {
		tids = append(tids, tid)
	}
	chans := maps.Clone(e.chans)
	failed := maps.Clone(e.failed)
	e.mapsMu.RUnlock()
	e.statusMu.Lock()
	receiverErrors := maps.Clone(e.chanErr)
	e.statusMu.Unlock()
	slices.Sort(tids)

	for _, tid := range tids {
		s := e.agent(tid)
		if s == nil {
			continue
		}
		ps, _ := e.TenantPauseState(ctx, tid)
		info := TenantHealthInfo{
			Name:     s.tCfg.Tenant.Name,
			Plan:     s.tCfg.Tenant.Plan,
			Paused:   ps,
			Channels: map[string]string{},
		}
		for k, lc := range chans {
			if k.tenant != tid {
				continue
			}
			label := k.kind + "/" + k.account
			if reason := receiverErrors[k]; reason != "" {
				info.Channels[label] = "restarting: " + reason
				rep.OK = false
				continue
			}
			if r, ok := lc.ch.(ext.Reporter); ok {
				st := r.Status(ctx)
				if st.Connected {
					info.Channels[label] = "connected"
				} else {
					info.Channels[label] = "disconnected: " + st.Detail
				}
			} else {
				info.Channels[label] = "active"
			}
		}
		for k, why := range failed {
			if k.tenant == tid {
				info.Channels[k.kind+"/"+k.account] = "failed: " + why
				rep.OK = false
			}
		}
		s.mu.Lock()
		rt := s.rt
		s.mu.Unlock()
		if rt != nil {
			if mst := rt.mcpStatus(); len(mst) > 0 {
				info.MCP = map[string]string{}
				for name, merr := range mst {
					if merr == nil {
						info.MCP[name] = "ok"
					} else {
						info.MCP[name] = "error: " + e.redact(merr)
						rep.OK = false
					}
				}
			}
		}
		rep.Tenants[string(tid)] = info
	}
	return rep
}

// ListTenants returns sorted loaded tenant IDs.
func (e *Engine) ListTenants() []core.TenantID {
	e.mapsMu.RLock()
	defer e.mapsMu.RUnlock()
	ids := make([]core.TenantID, 0, len(e.agents))
	for id := range e.agents {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	return ids
}

// TenantSnapshot returns a copy of a tenant's config & runtime config.
func (e *Engine) TenantSnapshot(id core.TenantID) (config.TenantConfig, RuntimeConfig, bool) {
	s := e.agent(id)
	if s == nil {
		return config.TenantConfig{}, RuntimeConfig{}, false
	}
	return s.tCfg, s.rtCfg, true
}

// ChannelStatus returns the current status of a tenant's channels.
func (e *Engine) ChannelStatuses(ctx context.Context, id core.TenantID) map[string]string {
	out := map[string]string{}
	e.mapsMu.RLock()
	for k, lc := range e.chans {
		if k.tenant != id {
			continue
		}
		label := k.kind + "/" + k.account
		if r, ok := lc.ch.(ext.Reporter); ok {
			st := r.Status(ctx)
			if st.Connected {
				out[label] = "connected"
			} else {
				out[label] = "disconnected: " + st.Detail
			}
		} else {
			out[label] = "active"
		}
	}
	for k, why := range e.failed {
		if k.tenant == id {
			out[k.kind+"/"+k.account] = "failed: " + why
		}
	}
	e.mapsMu.RUnlock()
	return out
}

// Ensure lazyAuditLogger in reload.go compiles cleanly (unused helper cleanup happens if needed).
var _ = (*sql.DB)(nil)
