// Package gateway is the model and embedding entry point for engine callers.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/limits"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type TenantConfig struct {
	Budget    *budget.Ledger
	Plan      *plan.Enforcer
	Profiles  []core.Profile
	Providers map[string]ProviderSpec
	// Embedding is the agent's configured embedding model. Every profile may use
	// it for Embed, and only for Embed, without listing it as a chat model.
	Embedding EmbeddingModel
}

// EmbeddingModel names an embedding model (provider/model) and the vector size
// to ask the provider for.
type EmbeddingModel struct {
	Model string
	Dim   int
}

type Config struct {
	Tenants           map[core.TenantID]TenantConfig
	Secrets           ext.TenantSecretResolver
	Factories         []ext.ProviderFactory
	Hooks             []ext.Hook
	Prices            map[string]Price // Nil uses the baseline catalog.
	LocalEmbedders    map[string]ext.Embedder
	Fair              *limits.Fair
	GroundingCooldown time.Duration
	Logger            *slog.Logger // Nil uses slog.Default. Never receives secrets or message content.
	// AllowLoopbackEndpoints lets built-in providers dial loopback addresses
	// (for example a local Ollama). By default every dial is SSRF-guarded.
	AllowLoopbackEndpoints bool
	// TurnSpend, when set, receives the settled cost of every model call that carries a turn,
	// so policy quotas can read per-turn spend.
	TurnSpend *budget.TurnSpend

	// Attachments loads stored attachment bytes for providers that accept
	// media. Nil sends attachments as text notes only.
	Attachments httpx.AttachmentReader
}

type profileKey struct {
	tenant  core.TenantID
	profile core.ProfileID
}

type Service struct {
	tenants        map[core.TenantID]TenantConfig
	profiles       map[profileKey]core.Profile
	providers      map[core.TenantID]map[string]ProviderSpec
	secrets        ext.TenantSecretResolver
	factories      map[string]ext.ProviderFactory
	prices         map[string]Price
	local          map[string]ext.Embedder
	hooks          map[ext.HookStage][]ext.Hook
	fair           *limits.Fair
	cooldown       time.Duration
	log            *slog.Logger
	client         *http.Client
	mu             sync.Mutex
	groundingUntil map[profileKey]time.Time
	turnSpend      *budget.TurnSpend
	attachments    httpx.AttachmentReader
}

func New(cfg Config) (*Service, error) {
	s := &Service{tenants: make(map[core.TenantID]TenantConfig), profiles: make(map[profileKey]core.Profile),
		providers: make(map[core.TenantID]map[string]ProviderSpec), prices: maps.Clone(cfg.Prices), local: maps.Clone(cfg.LocalEmbedders),
		secrets: cfg.Secrets, factories: make(map[string]ext.ProviderFactory), hooks: make(map[ext.HookStage][]ext.Hook),
		turnSpend: cfg.TurnSpend, attachments: cfg.Attachments, fair: cfg.Fair, cooldown: cfg.GroundingCooldown, groundingUntil: make(map[profileKey]time.Time),
		log: cfg.Logger, client: &http.Client{Transport: httpx.Transport(cfg.AllowLoopbackEndpoints)}}
	if s.log == nil {
		s.log = slog.Default()
	}
	if s.prices == nil {
		s.prices = DefaultPrices()
	}
	if s.fair == nil {
		s.fair = limits.NewFair(8, 128, 32)
	}
	if s.cooldown <= 0 {
		s.cooldown = 15 * time.Minute
	}
	for _, f := range append(BuiltinFactories(), cfg.Factories...) {
		if f == nil || f.Kind() == "" || s.factories[f.Kind()] != nil {
			return nil, errors.New("invalid or duplicate provider factory")
		}
		s.factories[f.Kind()] = f
	}
	for _, h := range cfg.Hooks {
		if h == nil {
			return nil, errors.New("invalid gateway hook")
		}
		for _, stage := range h.Stages() {
			s.hooks[stage] = append(s.hooks[stage], h)
		}
	}
	for ref, p := range s.prices {
		if !p.valid() {
			return nil, fmt.Errorf("%w: %s", ErrPrice, ref)
		}
	}
	for id, t := range cfg.Tenants {
		if !core.ValidTenantID(id) || t.Budget == nil || t.Plan == nil {
			return nil, errors.New("gateway tenant requires plan and budget")
		}
		s.tenants[id] = TenantConfig{Budget: t.Budget, Plan: t.Plan, Embedding: t.Embedding}
		s.providers[id] = maps.Clone(t.Providers)
		for name, spec := range t.Providers {
			if !validProviderSpec(spec) || s.factories[spec.Kind] == nil {
				return nil, fmt.Errorf("invalid provider configuration %q", name)
			}
		}
		for _, p := range t.Profiles {
			key := profileKey{id, p.ID}
			if p.ID == "" || p.TenantID != id || core.ProfileMaxTrust(p.Kind) == core.TrustUntrusted ||
				p.OwnerReservePercent < 0 || p.OwnerReservePercent > 100 || s.profiles[key].ID != "" {
				return nil, errors.New("invalid gateway profile")
			}
			p.Models = slices.Clone(p.Models)
			p.Tools = slices.Clone(p.Tools)
			p.Channels = slices.Clone(p.Channels)
			p.Collections = slices.Clone(p.Collections)
			p.Approvers = slices.Clone(p.Approvers)
			s.profiles[key] = p
		}
	}
	return s, nil
}

func (s *Service) profile(id core.Identity) (core.Profile, error) {
	p := s.profiles[profileKey{id.Tenant, id.Profile}]
	if !id.Valid() || p.ID == "" || p.Kind != id.ProfileKind {
		return core.Profile{}, core.ErrInvalidIdentity
	}
	return p, nil
}

func (s *Service) checkHooks(ctx context.Context, e ext.Event) (bool, error) {
	for _, hook := range s.hooks[e.Stage] {
		v, err := hook.Check(ctx, e.Clone())
		if err != nil {
			return e.Tainted, err
		}
		if v.Decision != core.Allow {
			return e.Tainted, core.ErrPermissionDenied
		}
		e.Tainted = e.Tainted || v.Taint
	}
	return e.Tainted, nil
}

func (s *Service) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	profile, err := s.profile(req.Identity)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	chain := req.Models
	if len(chain) == 0 {
		chain = profile.Models
	}
	if req.MaxOutputTokens <= 0 {
		req.MaxOutputTokens = 4096
	}
	if req.Thinking == "" {
		req.Thinking = profile.Thinking
	}
	var failures []error
	seen := make(map[string]bool)
	var release func()
	defer func() {
		if release != nil {
			release()
		}
	}()
	consumed := false
	for _, ref := range chain {
		if err := ctx.Err(); err != nil {
			return ext.ModelResponse{}, errors.Join(append([]error{err}, failures...)...)
		}
		if seen[ref] {
			continue
		}
		seen[ref] = true
		name, model, ok := splitModel(ref)
		if !ok || !slices.Contains(profile.Models, ref) {
			failures = append(failures, core.ErrPermissionDenied)
			continue
		}
		price, ok := s.prices[ref]
		if !ok || price.Input <= 0 || price.Output <= 0 {
			failures = append(failures, fmt.Errorf("%w: %s", ErrPrice, ref))
			continue
		}
		call := req
		call.Models = []string{ref}
		call.Grounding = req.Grounding && profile.Grounding && s.groundingReady(req.Identity)
		if call.Grounding && price.Search <= 0 {
			failures = append(failures, fmt.Errorf("%w: grounding for %s", ErrPrice, ref))
			continue
		}
		key := profileKey{req.Identity.Tenant, req.Identity.Profile}
		if release == nil {
			release, err = s.acquire(ctx, req.Identity, req.Timeout)
			if err != nil {
				return ext.ModelResponse{}, err
			}
		}
		var response ext.ModelResponse
		for try := 0; ; try++ {
			attempt, cancel := httpx.Timeout(ctx, req.Timeout)
			response, err = s.generate(attempt, profile, call, name, model, price, &consumed)
			cancel()
			wait, again := rateLimitWait(err, call.Grounding, try)
			if err == nil || !again || rateLimitSleep(ctx, wait) != nil {
				break
			}
		}
		if err == nil {
			return response, nil
		}
		var ae *accountingError
		var pe *ext.ProviderError
		if errors.As(err, &ae) || !errors.As(err, &pe) || !continuesChain(pe) {
			return ext.ModelResponse{}, err
		}
		s.logAttempt(req.Identity, ref, pe)
		if call.Grounding && pe.Status == 429 {
			s.mu.Lock()
			s.groundingUntil[key] = time.Now().Add(s.cooldown)
			s.mu.Unlock()
		}
		failures = append(failures, err)
	}
	if len(failures) == 0 {
		return ext.ModelResponse{}, core.ErrPermissionDenied
	}
	return ext.ModelResponse{}, errors.Join(failures...)
}

// Rate-limit retries stay on the same model before the chain moves on.
const (
	maxRateLimitRetries = 3
	maxRateLimitWait    = 60 * time.Second
)

// rateLimitSleep waits d or until ctx ends; tests replace it.
var rateLimitSleep = func(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// rateLimitWait reports whether a failed attempt is a retryable 429 and
// how long to wait: the provider's Retry-After when given, else 1s, 2s, 4s.
// A wait beyond maxRateLimitWait is not worth blocking the customer for, so the
// chain moves on instead. Grounding 429s keep their own cooldown.
func rateLimitWait(err error, grounding bool, try int) (time.Duration, bool) {
	var pe *ext.ProviderError
	if err == nil || grounding || try >= maxRateLimitRetries || !errors.As(err, &pe) || !pe.Retryable ||
		pe.Status != 429 {
		return 0, false
	}
	wait := time.Second << try
	if d, ok := httpx.DetailOf(pe); ok && d.RetryAfter > 0 {
		wait = d.RetryAfter
	}
	return wait, wait <= maxRateLimitWait
}

// accountingError marks a failed budget operation. It stops the fallback
// chain but keeps the cause chain intact for errors.Is and errors.As.
type accountingError struct{ err error }

func (e *accountingError) Error() string { return "account model result: " + e.err.Error() }
func (e *accountingError) Unwrap() error { return e.err }

// ErrQueueTimeout reports that a call waited for a concurrency slot until its
// own timeout elapsed. It is wrapped in a retryable ProviderError.
var ErrQueueTimeout = errors.New("timed out waiting for a model concurrency slot")

// continuesChain reports whether a provider failure should fall through to the
// next model. Dead credentials, retired models, quota and unbuildable
// providers must not take the whole profile down while a fallback exists.
func continuesChain(pe *ext.ProviderError) bool {
	if pe.Retryable || pe.NeverSent {
		return true
	}
	switch pe.Status {
	case 401, 403, 404, 429:
		return true
	}
	if d, ok := httpx.DetailOf(pe); ok && httpx.ModelUnavailableCode(d.Code) {
		return true
	}
	return false
}

func (s *Service) logAttempt(id core.Identity, ref string, pe *ext.ProviderError) {
	attrs := []any{"tenant", string(id.Tenant), "profile", string(id.Profile), "model", ref,
		"status", pe.Status, "retryable", pe.Retryable, "never_sent", pe.NeverSent}
	if d, ok := httpx.DetailOf(pe); ok {
		if d.Code != "" {
			attrs = append(attrs, "code", d.Code)
		}
		if d.Label != "" {
			attrs = append(attrs, "label", d.Label)
		}
		if d.RetryAfter > 0 {
			attrs = append(attrs, "retry_after", d.RetryAfter.String())
		}
	}
	s.log.Warn("model attempt failed, trying next model", attrs...)
}

// acquire waits for a concurrency slot no longer than the call's own timeout.
func (s *Service) acquire(ctx context.Context, id core.Identity, timeout time.Duration) (func(), error) {
	wait, cancel := httpx.Timeout(ctx, timeout)
	defer cancel()
	release, err := s.fair.Acquire(wait, id)
	switch {
	case err == nil:
		return release, nil
	case errors.Is(err, limits.ErrBusy):
		return nil, &ext.ProviderError{Provider: "gateway", NeverSent: true, Retryable: true, Err: err}
	case ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded):
		return nil, &ext.ProviderError{Provider: "gateway", NeverSent: true, Retryable: true, Err: ErrQueueTimeout}
	}
	return nil, err
}

// refund returns the plan's AI request when the model was never called.
func (s *Service) refund(ctx context.Context, t TenantConfig, id core.Identity) bool {
	if err := t.Plan.RefundAI(ctx, id); err != nil {
		s.log.Error("plan AI request refund failed", "tenant", string(id.Tenant), "profile", string(id.Profile), "error", err.Error())
		return false
	}
	return true
}

// account settles a reservation. A paid response is never dropped because
// accounting failed: the estimate is charged instead and the failure logged.
func (s *Service) account(ctx context.Context, id core.Identity, r *budget.Reservation, usage core.Usage, price Price,
	searches int, callErr error) (released bool, err error) {
	released, err = finish(ctx, r, usage, price, searches, callErr)
	if err == nil {
		if !released && s.turnSpend != nil && id.Turn != "" && (usage != (core.Usage{}) || searches > 0) {
			if cost, cerr := price.cost(usage, searches); cerr == nil {
				s.turnSpend.Add(id.Tenant, id.Turn, cost)
			}
		}
		return released, nil
	}
	s.log.Error("budget settlement failed", "tenant", string(id.Tenant), "profile", string(id.Profile),
		"reservation", r.Key(), "error", err.Error())
	if callErr != nil {
		return false, &accountingError{err: errors.Join(err, callErr)}
	}
	fresh, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if cerr := r.ChargeEstimate(fresh); cerr != nil {
		// The reservation stays open and keeps counting until the sweeper
		// charges it, which is fail-closed.
		s.log.Error("budget estimate charge failed; reservation left open for the sweeper",
			"tenant", string(id.Tenant), "reservation", r.Key(), "error", cerr.Error())
	}
	return false, nil
}

func (s *Service) generate(ctx context.Context, profile core.Profile, req ext.ModelRequest, name, model string, price Price, consumed *bool) (ext.ModelResponse, error) {
	id := req.Identity
	event := ext.Event{Stage: ext.StagePreModel, Identity: id, Profile: profile, ModelReq: &req}
	taint, err := s.checkHooks(ctx, event)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	provider, err := s.provider(ctx, id, name)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	// Reserve using encoded bytes as a conservative input bound and the
	// requested maximum including any provider reasoning.
	payload, err := json.Marshal(req)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	inline := 0
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			if p.Attachment != nil && p.Attachment.Size > 0 {
				inline += int(min(p.Attachment.Size, httpx.MaxAudioBytes)) * 4 / 3
			}
		}
	}
	ctx = httpx.WithAttachmentReader(ctx, s.attachments)
	estimate := core.Usage{InputTokens: len(payload) + inline, OutputTokens: req.MaxOutputTokens}
	searches := 0
	if req.Grounding {
		searches = 1
	}
	t := s.tenants[id.Tenant]
	r, err := reserve(ctx, t, profile, id, req.Models[0], req.Purpose, price, estimate, searches, req.Timeout)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	consumedHere := false
	if !*consumed {
		if err := t.Plan.ConsumeAI(ctx, id); err != nil {
			_, ferr := finish(ctx, r, core.Usage{}, price, 0, &ext.ProviderError{NeverSent: true})
			return ext.ModelResponse{}, errors.Join(err, ferr)
		}
		*consumed, consumedHere = true, true
	}
	call := req
	call.Models = []string{model}
	response, callErr := provider.Generate(ctx, call)
	released, err := s.account(ctx, id, r, response.Usage, price, response.SearchQueries, callErr)
	if released && consumedHere && s.refund(ctx, t, id) {
		// The model was never really used, so the request is not spent.
		*consumed = false
	}
	if err != nil {
		// A failed accounting operation must stop fallback.
		return ext.ModelResponse{}, err
	}
	if callErr != nil {
		return ext.ModelResponse{}, callErr
	}
	response.Model = req.Models[0]
	event.Stage = ext.StagePostModel
	event.ModelRes = &response
	event.Tainted = taint || len(response.Sources) > 0
	if _, err := s.checkHooks(ctx, event); err != nil {
		return ext.ModelResponse{}, err
	}
	return response, nil
}

func (s *Service) groundingReady(id core.Identity) bool {
	key := profileKey{id.Tenant, id.Profile}
	s.mu.Lock()
	defer s.mu.Unlock()
	if time.Now().Before(s.groundingUntil[key]) {
		return false
	}
	delete(s.groundingUntil, key)
	return true
}

// GroundingCooldownUntil returns the latest outstanding provider backoff.
func (s *Service) GroundingCooldownUntil() time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	var until time.Time
	for _, deadline := range s.groundingUntil {
		if deadline.After(until) {
			until = deadline
		}
	}
	return until
}

type remoteEmbedder interface {
	Embed(context.Context, ext.EmbedRequest) (ext.EmbedResponse, error)
}

func (s *Service) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	p, err := s.profile(req.Identity)
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	name, model, ok := splitModel(req.Model)
	configured := s.tenants[req.Identity.Tenant].Embedding
	if !ok || (req.Model != configured.Model && !slices.Contains(p.Models, req.Model)) {
		return ext.EmbedResponse{}, core.ErrPermissionDenied
	}
	if req.Model == configured.Model {
		ctx = httpx.WithEmbeddingDim(ctx, configured.Dim)
	}
	if len(req.Texts) == 0 {
		return ext.EmbedResponse{}, errors.New("embedding input is empty")
	}

	local := s.local[req.Model]
	price, priced := s.prices[req.Model]
	if local != nil {
		price = Price{Date: "2026-11-27"}
	} else if !priced || price.Input <= 0 {
		return ext.EmbedResponse{}, fmt.Errorf("%w: %s", ErrPrice, req.Model)
	}
	if req.Timeout <= 0 {
		// Embedding calls are short; do not let a hung provider hold a slot for the generation default.
		req.Timeout = time.Minute
	}
	release, err := s.acquire(ctx, req.Identity, req.Timeout)
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	defer release()
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	var embed func(context.Context) (ext.EmbedResponse, error)
	if local != nil {
		embed = func(ctx context.Context) (ext.EmbedResponse, error) {
			vectors, err := local.Embed(ctx, req.Identity, req.Query, req.Texts)
			return ext.EmbedResponse{Dim: local.Dim(), Vectors: vectors}, err
		}
	} else {
		provider, err := s.provider(ctx, req.Identity, name)
		if err != nil {
			return ext.EmbedResponse{}, err
		}
		backend, ok := provider.(remoteEmbedder)
		if !ok {
			return ext.EmbedResponse{}, errors.New("provider does not support embedding")
		}
		embed = func(ctx context.Context) (ext.EmbedResponse, error) {
			wire := req
			wire.Model = model
			return backend.Embed(ctx, wire)
		}
	}
	var estimate core.Usage
	for _, text := range req.Texts {
		estimate.InputTokens += max(1, len(text))
	}
	t := s.tenants[req.Identity.Tenant]
	r, err := reserve(ctx, t, p, req.Identity, req.Model, "embedding", price, estimate, 0, req.Timeout)
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	if err := t.Plan.ConsumeAI(ctx, req.Identity); err != nil {
		_, ferr := finish(ctx, r, core.Usage{}, price, 0, &ext.ProviderError{NeverSent: true})
		return ext.EmbedResponse{}, errors.Join(err, ferr)
	}
	response, callErr := embed(ctx)
	if callErr == nil && response.Usage == (core.Usage{}) {
		response.Usage = estimate
	}
	released, err := s.account(ctx, req.Identity, r, response.Usage, price, 0, callErr)
	if released {
		s.refund(ctx, t, req.Identity)
	}
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	if callErr != nil {
		return ext.EmbedResponse{}, callErr
	}
	if response.Dim <= 0 || len(response.Vectors) != len(req.Texts) {
		return ext.EmbedResponse{}, errors.New("invalid embedding response dimensions")
	}
	for _, v := range response.Vectors {
		if len(v) != response.Dim {
			return ext.EmbedResponse{}, errors.New("invalid embedding vector dimension")
		}
	}
	response.Model = req.Model
	return response, nil
}

func reserve(ctx context.Context, t TenantConfig, p core.Profile, id core.Identity, model, purpose string, price Price,
	estimate core.Usage, searches int, timeout time.Duration) (*budget.Reservation, error) {
	cost, err := price.cost(estimate, searches)
	if err != nil {
		return nil, err
	}
	if estimate.InputTokens > int(^uint(0)>>1)-estimate.OutputTokens {
		return nil, errors.New("token reservation overflow")
	}
	cap, reservePercent, err := t.Plan.BudgetLimits(id)
	if err != nil {
		return nil, err
	}
	return t.Budget.Reserve(ctx, id, model, purpose, price.Date,
		budget.Amount{Tokens: int64(estimate.InputTokens + estimate.OutputTokens), MicroUSD: cost}, timeout,
		budget.Restriction{DailyMicroUSD: cap, OwnerReservePercent: max(reservePercent, p.OwnerReservePercent)})
}

// finish settles or releases the reservation. released reports that the
// reservation was released without charge, meaning the model was not used.
func finish(ctx context.Context, r *budget.Reservation, usage core.Usage, price Price, searches int, callErr error) (released bool, err error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if usage != (core.Usage{}) {
		cost, err := price.cost(usage, searches)
		if err != nil {
			return false, errors.Join(err, r.ChargeEstimate(ctx))
		}
		return false, r.Settle(ctx, usage, cost)
	}
	if callErr != nil {
		var pe *ext.ProviderError
		if errors.As(callErr, &pe) {
			switch pe.Status {
			case 400, 401, 403, 404, 405, 413, 415, 422, 429:
				return true, r.Release(ctx)
			}
			if pe.NeverSent {
				return true, r.Release(ctx)
			}
		}
	}
	if searches > 0 {
		cost, err := price.cost(usage, searches)
		if err != nil {
			return false, errors.Join(err, r.ChargeEstimate(ctx))
		}
		if err := r.Settle(ctx, usage, cost); err != nil {
			return false, err
		}
		return false, errors.New("provider reported search without token usage")
	}
	return false, r.ChargeEstimate(ctx)
}

var _ ext.Gateway = (*Service)(nil)
