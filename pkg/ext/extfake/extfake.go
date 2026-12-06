// Package extfake provides concurrency-safe, fail-closed in-memory fakes for pkg/ext interfaces.
// Wave 1-2 packages use these fakes in unit tests so they depend only on R0 contracts.
package extfake

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Compile-time interface assertions.
var (
	_ ext.OutboxProgress       = (*OutboxProgress)(nil)
	_ ext.ApprovalGate         = (*ApprovalGate)(nil)
	_ ext.ToolCatalog          = (*ToolCatalog)(nil)
	_ ext.TenantSecretResolver = (*TenantSecretResolver)(nil)
	_ ext.Gateway              = (*Gateway)(nil)
	_ ext.SubjectHandler       = (*SubjectHandler)(nil)
	_ ext.Channel              = (*Channel)(nil)
	_ ext.Hook                 = (*Hook)(nil)
	_ ext.PlanCatalog          = (*PlanCatalog)(nil)
	_ ext.BrandingProvider     = (*BrandingProvider)(nil)
)

type outboxKey struct {
	tenant   core.TenantID
	outboxID int64
	piece    int
}

// OutboxProgress is an in-memory implementation of ext.OutboxProgress.
type OutboxProgress struct {
	mu      sync.Mutex
	entries map[outboxKey]string
	DoneErr error
	MarkErr error
}

// NewOutboxProgress creates an empty in-memory OutboxProgress fake.
func NewOutboxProgress() *OutboxProgress {
	return &OutboxProgress{entries: make(map[outboxKey]string)}
}

// Done reports whether piece of outboxID for tenant was already sent.
func (o *OutboxProgress) Done(_ context.Context, tenant core.TenantID, outboxID int64, piece int) (string, bool, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.DoneErr != nil {
		return "", false, o.DoneErr
	}
	id, ok := o.entries[outboxKey{tenant: tenant, outboxID: outboxID, piece: piece}]
	return id, ok, nil
}

// Mark records piece of outboxID for tenant as sent with platformID.
func (o *OutboxProgress) Mark(_ context.Context, tenant core.TenantID, outboxID int64, piece int, platformID string) error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.MarkErr != nil {
		return o.MarkErr
	}
	o.entries[outboxKey{tenant: tenant, outboxID: outboxID, piece: piece}] = platformID
	return nil
}

// ApprovalCall captures one invocation of ApprovalGate.Require.
type ApprovalCall struct {
	Invocation      core.Invocation
	SummaryRedacted string
}

// ApprovalGate is an in-memory ext.ApprovalGate that fails closed (denies) by default.
type ApprovalGate struct {
	mu        sync.Mutex
	allowAll  bool
	approver  core.PrincipalID
	approveFn func(ctx context.Context, inv core.Invocation, summaryRedacted string) (bool, error)
	nextID    int
	calls     []ApprovalCall
}

// NewApprovalGate returns a fail-closed ApprovalGate (denies unless AllowAll or SetApproveFn is called).
func NewApprovalGate() *ApprovalGate {
	return &ApprovalGate{approver: "fake-owner"}
}

// SetAllowAll toggles automatic approval with a valid sealed ApprovalReceipt.
func (g *ApprovalGate) SetAllowAll(allow bool, approver core.PrincipalID) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.allowAll = allow
	if approver != "" {
		g.approver = approver
	}
}

// SetApproveFn sets a custom decision callback.
func (g *ApprovalGate) SetApproveFn(fn func(ctx context.Context, inv core.Invocation, summaryRedacted string) (bool, error)) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.approveFn = fn
}

// Calls returns a snapshot of all Require calls made so far.
func (g *ApprovalGate) Calls() []ApprovalCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.calls)
}

// Require checks approval policy and returns a sealed ApprovalReceipt when approved.
func (g *ApprovalGate) Require(ctx context.Context, inv core.Invocation, summaryRedacted string) (core.ApprovalReceipt, error) {
	g.mu.Lock()
	g.calls = append(g.calls, ApprovalCall{Invocation: inv, SummaryRedacted: summaryRedacted})
	fn := g.approveFn
	allowAll := g.allowAll
	approver := g.approver
	g.nextID++
	seq := g.nextID
	g.mu.Unlock()

	allowed := allowAll
	if fn != nil {
		var err error
		allowed, err = fn(ctx, inv, summaryRedacted)
		if err != nil {
			return core.ApprovalReceipt{}, err
		}
	}
	if !allowed {
		return core.ApprovalReceipt{}, core.ErrPermissionDenied
	}
	argsSum := sha256.Sum256(inv.Args)
	return core.NewApprovalReceipt(
		fmt.Sprintf("fake-approval-%d", seq),
		inv.Identity,
		inv.CallID,
		hex.EncodeToString(argsSum[:]),
		approver,
		time.Now().UTC(),
	)
}

// ToolCatalog is an in-memory ext.ToolCatalog.
type ToolCatalog struct {
	mu    sync.RWMutex
	names []string
}

// NewToolCatalog creates a ToolCatalog populated with names.
func NewToolCatalog(names ...string) *ToolCatalog {
	tc := &ToolCatalog{}
	tc.Set(names...)
	return tc
}

// Set replaces the catalog's tool names with a sorted deduplicated list.
func (c *ToolCatalog) Set(names ...string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := slices.Clone(names)
	sort.Strings(cp)
	c.names = slices.Compact(cp)
}

// Names returns a fresh sorted slice of registered tool names.
func (c *ToolCatalog) Names() []string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.names)
}

type tenantSecretKey struct {
	tenant core.TenantID
	ref    string
}

// TenantSecretResolver is an in-memory ext.TenantSecretResolver enforcing tenant isolation
// and restricting operator secrets strictly to ext.PurposeProviderBuiltin.
type TenantSecretResolver struct {
	mu       sync.RWMutex
	tenant   map[tenantSecretKey]string
	operator map[string]string
}

// NewTenantSecretResolver creates an empty in-memory TenantSecretResolver.
func NewTenantSecretResolver() *TenantSecretResolver {
	return &TenantSecretResolver{
		tenant:   make(map[tenantSecretKey]string),
		operator: make(map[string]string),
	}
}

// SetTenantSecret stores a secret belonging exclusively to tenant.
func (r *TenantSecretResolver) SetTenantSecret(tenant core.TenantID, ref, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tenant[tenantSecretKey{tenant: tenant, ref: ref}] = value
}

// SetOperatorSecret stores an operator-level secret usable ONLY for ext.PurposeProviderBuiltin.
func (r *TenantSecretResolver) SetOperatorSecret(ref, value string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.operator[ref] = value
}

// SecretFor resolves ref for tenant and purpose, enforcing fail-closed isolation rules.
func (r *TenantSecretResolver) SecretFor(_ context.Context, tenant core.TenantID, purpose ext.SecretPurpose, ref string) (string, error) {
	if !core.ValidTenantID(tenant) || !purpose.Valid() || ref == "" {
		return "", core.ErrPermissionDenied
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	if v, ok := r.tenant[tenantSecretKey{tenant: tenant, ref: ref}]; ok {
		return v, nil
	}
	if purpose == ext.PurposeProviderBuiltin {
		if v, ok := r.operator[ref]; ok {
			return v, nil
		}
	}
	return "", core.ErrNotFound
}

// Gateway is a programmable in-memory ext.Gateway that fails closed when unconfigured.
type Gateway struct {
	mu            sync.Mutex
	GenerateFn    func(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error)
	EmbedFn       func(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error)
	generateCalls []ext.ModelRequest
	embedCalls    []ext.EmbedRequest
}

// NewGateway creates an unconfigured Gateway fake.
func NewGateway() *Gateway {
	return &Gateway{}
}

// Generate records req and delegates to GenerateFn (failing closed if nil).
func (g *Gateway) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	g.mu.Lock()
	g.generateCalls = append(g.generateCalls, req)
	fn := g.GenerateFn
	g.mu.Unlock()
	if fn == nil {
		return ext.ModelResponse{}, errors.New("extfake: gateway Generate not configured")
	}
	return fn(ctx, req)
}

// Embed records req and delegates to EmbedFn (failing closed if nil).
func (g *Gateway) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	g.mu.Lock()
	g.embedCalls = append(g.embedCalls, req)
	fn := g.EmbedFn
	g.mu.Unlock()
	if fn == nil {
		return ext.EmbedResponse{}, errors.New("extfake: gateway Embed not configured")
	}
	return fn(ctx, req)
}

// GenerateCalls returns a snapshot of recorded Generate requests.
func (g *Gateway) GenerateCalls() []ext.ModelRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.generateCalls)
}

// EmbedCalls returns a snapshot of recorded Embed requests.
func (g *Gateway) EmbedCalls() []ext.EmbedRequest {
	g.mu.Lock()
	defer g.mu.Unlock()
	return slices.Clone(g.embedCalls)
}

// SubjectOp records a single SubjectHandler call for test inspection.
type SubjectOp struct {
	Tenant core.TenantID
	From   core.PrincipalID
	To     core.PrincipalID
}

// SubjectHandler is an in-memory ext.SubjectHandler for testing DSR export/erase/merge flows.
type SubjectHandler struct {
	mu        sync.Mutex
	name      string
	ExportFn  func(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error)
	EraseFn   func(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error
	MergeFn   func(ctx context.Context, tenant core.TenantID, db *sql.DB, from, to core.PrincipalID) error
	ExportOps []SubjectOp
	EraseOps  []SubjectOp
	MergeOps  []SubjectOp
}

// NewSubjectHandler creates a named SubjectHandler fake.
func NewSubjectHandler(name string) *SubjectHandler {
	return &SubjectHandler{name: name}
}

// ExportOpsSnapshot returns a copy of the recorded Export calls.
func (h *SubjectHandler) ExportOpsSnapshot() []SubjectOp {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ExportOps)
}

// EraseOpsSnapshot returns a copy of the recorded Erase calls.
func (h *SubjectHandler) EraseOpsSnapshot() []SubjectOp {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.EraseOps)
}

// MergeOpsSnapshot returns a copy of the recorded Merge calls.
func (h *SubjectHandler) MergeOpsSnapshot() []SubjectOp {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.MergeOps)
}

// Name returns the handler name.
func (h *SubjectHandler) Name() string { return h.name }

// Export records the export request and invokes ExportFn if set.
func (h *SubjectHandler) Export(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) (any, error) {
	h.mu.Lock()
	h.ExportOps = append(h.ExportOps, SubjectOp{Tenant: tenant, From: p})
	fn := h.ExportFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, tenant, db, p)
	}
	return map[string]any{}, nil
}

// Erase records the erase request and invokes EraseFn if set.
func (h *SubjectHandler) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	h.mu.Lock()
	h.EraseOps = append(h.EraseOps, SubjectOp{Tenant: tenant, From: p})
	fn := h.EraseFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, tenant, db, p)
	}
	return nil
}

// Merge records the merge request and invokes MergeFn if set.
func (h *SubjectHandler) Merge(ctx context.Context, tenant core.TenantID, db *sql.DB, from, to core.PrincipalID) error {
	h.mu.Lock()
	h.MergeOps = append(h.MergeOps, SubjectOp{Tenant: tenant, From: from, To: to})
	fn := h.MergeFn
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, tenant, db, from, to)
	}
	return nil
}

// Channel is an in-memory ext.Channel fake.
type Channel struct {
	mu              sync.Mutex
	name            string
	account         string
	RequireApproved bool
	SendErr         error
	sent            []core.OutboundMessage
	blobs           map[string][]byte
	nextID          int
	inbound         chan core.InboundMessage
}

// NewChannel creates a named Channel fake.
func NewChannel(name, account string) *Channel {
	return &Channel{
		name:    name,
		account: account,
		blobs:   make(map[string][]byte),
		inbound: make(chan core.InboundMessage, 32),
	}
}

// Name returns the channel name.
func (c *Channel) Name() string { return c.name }

// Account returns the channel account identifier.
func (c *Channel) Account() string { return c.account }

// Inject queues an inbound message to be delivered by Run, or returns ctx.Err() if ctx ends first.
func (c *Channel) Inject(ctx context.Context, msg core.InboundMessage) error {
	select {
	case c.inbound <- msg:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// PutBlob registers attachment bytes returned by Fetch for ref.
func (c *Channel) PutBlob(ref string, data []byte) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.blobs[ref] = bytes.Clone(data)
}

// Run delivers injected inbound messages to handle until ctx is canceled.
func (c *Channel) Run(ctx context.Context, handle ext.Handler) error {
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg := <-c.inbound:
			if err := handle(ctx, msg); err != nil {
				return err
			}
		}
	}
}

// Send records msg and returns a synthetic platform message ID.
func (c *Channel) Send(_ context.Context, msg core.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.SendErr != nil {
		return "", c.SendErr
	}
	if c.RequireApproved && !msg.IsApproved() {
		return "", core.ErrApprovalRequired
	}
	c.nextID++
	c.sent = append(c.sent, msg)
	return fmt.Sprintf("fake-msg-%d", c.nextID), nil
}

// Fetch returns an io.ReadCloser for a registered attachment ref.
func (c *Channel) Fetch(_ context.Context, att core.Attachment) (io.ReadCloser, error) {
	c.mu.Lock()
	data, ok := c.blobs[att.Ref]
	c.mu.Unlock()
	if !ok {
		return nil, core.ErrNotFound
	}
	return io.NopCloser(bytes.NewReader(bytes.Clone(data))), nil
}

// Sent returns a snapshot of all sent OutboundMessages.
func (c *Channel) Sent() []core.OutboundMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sent)
}

// Hook is an in-memory ext.Hook fake that fails closed (core.Deny) by default.
type Hook struct {
	mu             sync.Mutex
	name           string
	stages         []ext.HookStage
	DefaultVerdict ext.Verdict
	CheckFn        func(ctx context.Context, ev ext.Event) (ext.Verdict, error)
	events         []ext.Event
}

// NewHook creates a fail-closed Hook fake listening on stages.
func NewHook(name string, stages ...ext.HookStage) *Hook {
	return &Hook{
		name:   name,
		stages: slices.Clone(stages),
	}
}

// Name returns the hook name.
func (h *Hook) Name() string { return h.name }

// Stages returns a cloned slice of stages.
func (h *Hook) Stages() []ext.HookStage { return slices.Clone(h.stages) }

// Check records ev and returns CheckFn's result or DefaultVerdict (zero = Deny).
func (h *Hook) Check(ctx context.Context, ev ext.Event) (ext.Verdict, error) {
	h.mu.Lock()
	h.events = append(h.events, ev.Clone())
	fn := h.CheckFn
	verdict := h.DefaultVerdict
	h.mu.Unlock()
	if fn != nil {
		return fn(ctx, ev)
	}
	return verdict, nil
}

// Events returns a snapshot of recorded events.
func (h *Hook) Events() []ext.Event {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.events)
}

// PlanCatalog is an in-memory ext.PlanCatalog fake.
type PlanCatalog struct {
	mu    sync.RWMutex
	specs map[string]ext.PlanSpec
}

// NewPlanCatalog constructs a PlanCatalog from specs.
func NewPlanCatalog(specs ...ext.PlanSpec) *PlanCatalog {
	m := make(map[string]ext.PlanSpec, len(specs))
	for _, s := range specs {
		m[s.Name] = s
	}
	return &PlanCatalog{specs: m}
}

// Get returns the PlanSpec for name.
func (p *PlanCatalog) Get(name string) (ext.PlanSpec, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	s, ok := p.specs[name]
	return s, ok
}

// All returns all plans sorted by name.
func (p *PlanCatalog) All() []ext.PlanSpec {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]ext.PlanSpec, 0, len(p.specs))
	for _, s := range p.specs {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// BrandingProvider is an in-memory ext.BrandingProvider fake.
type BrandingProvider struct {
	Name    string
	Notices map[string]string
	Theme   ext.Theme
}

// NewBrandingProvider returns a neutral BrandingProvider fake.
func NewBrandingProvider(name string) *BrandingProvider {
	return &BrandingProvider{
		Name:    name,
		Notices: make(map[string]string),
	}
}

// BrandName returns the configured brand name.
func (b *BrandingProvider) BrandName() string { return b.Name }

// DefaultNotice returns the notice for lang (or empty string if absent).
func (b *BrandingProvider) DefaultNotice(lang string) string { return b.Notices[lang] }

// PanelTheme returns the configured Theme.
func (b *BrandingProvider) PanelTheme() ext.Theme { return b.Theme }
