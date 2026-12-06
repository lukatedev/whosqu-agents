// Package gateway is the model and embedding entry point for engine callers.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
	mu             sync.Mutex
	groundingUntil map[profileKey]time.Time
}

func New(cfg Config) (*Service, error) {
	s := &Service{tenants: make(map[core.TenantID]TenantConfig), profiles: make(map[profileKey]core.Profile),
		providers: make(map[core.TenantID]map[string]ProviderSpec), prices: maps.Clone(cfg.Prices), local: maps.Clone(cfg.LocalEmbedders),
		secrets: cfg.Secrets, factories: make(map[string]ext.ProviderFactory), hooks: make(map[ext.HookStage][]ext.Hook),
		fair: cfg.Fair, cooldown: cfg.GroundingCooldown, groundingUntil: make(map[profileKey]time.Time)}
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
		s.tenants[id] = TenantConfig{Budget: t.Budget, Plan: t.Plan}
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
			return ext.ModelResponse{}, err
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
			release, err = s.fair.Acquire(ctx, req.Identity)
			if err != nil {
				return ext.ModelResponse{}, err
			}
		}
		attempt, cancel := httpx.Timeout(ctx, req.Timeout)
		response, sent, err := s.generate(attempt, profile, call, name, model, price, !consumed)
		cancel()
		consumed = consumed || sent
		if err == nil {
			return response, nil
		}
		var pe *ext.ProviderError
		if !errors.As(err, &pe) || !pe.Retryable {
			return ext.ModelResponse{}, err
		}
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

func (s *Service) generate(ctx context.Context, profile core.Profile, req ext.ModelRequest, name, model string, price Price, consume bool) (ext.ModelResponse, bool, error) {
	id := req.Identity
	event := ext.Event{Stage: ext.StagePreModel, Identity: id, Profile: profile, ModelReq: &req}
	taint, err := s.checkHooks(ctx, event)
	if err != nil {
		return ext.ModelResponse{}, false, err
	}
	provider, err := s.provider(ctx, id, name)
	if err != nil {
		return ext.ModelResponse{}, false, err
	}
	// Reserve using encoded bytes as a conservative input bound and the
	// requested maximum including any provider reasoning.
	payload, err := json.Marshal(req)
	if err != nil {
		return ext.ModelResponse{}, false, err
	}
	estimate := core.Usage{InputTokens: len(payload), OutputTokens: req.MaxOutputTokens}
	searches := 0
	if req.Grounding {
		searches = 1
	}
	t := s.tenants[id.Tenant]
	r, err := reserve(ctx, t, profile, id, req.Models[0], req.Purpose, price, estimate, searches, req.Timeout)
	if err != nil {
		return ext.ModelResponse{}, false, err
	}
	if consume {
		if err := t.Plan.ConsumeAI(ctx, id); err != nil {
			return ext.ModelResponse{}, false, errors.Join(err, finish(ctx, r, core.Usage{}, price, 0,
				&ext.ProviderError{NeverSent: true}))
		}
	}
	call := req
	call.Models = []string{model}
	response, callErr := provider.Generate(ctx, call)
	if err := finish(ctx, r, response.Usage, price, response.SearchQueries, callErr); err != nil {
		// A failed accounting operation must stop fallback.
		return ext.ModelResponse{}, true, fmt.Errorf("account model result: %v", errors.Join(callErr, err))
	}
	if callErr != nil {
		return ext.ModelResponse{}, true, callErr
	}
	response.Model = req.Models[0]
	event.Stage = ext.StagePostModel
	event.ModelRes = &response
	event.Tainted = taint || len(response.Sources) > 0
	if _, err := s.checkHooks(ctx, event); err != nil {
		return ext.ModelResponse{}, true, err
	}
	return response, true, nil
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

type remoteEmbedder interface {
	Embed(context.Context, ext.EmbedRequest) (ext.EmbedResponse, error)
}

func (s *Service) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	p, err := s.profile(req.Identity)
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	name, model, ok := splitModel(req.Model)
	if !ok || !slices.Contains(p.Models, req.Model) {
		return ext.EmbedResponse{}, core.ErrPermissionDenied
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
	release, err := s.fair.Acquire(ctx, req.Identity)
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
		return ext.EmbedResponse{}, errors.Join(err, finish(ctx, r, core.Usage{}, price, 0, &ext.ProviderError{NeverSent: true}))
	}
	response, callErr := embed(ctx)
	if callErr == nil && response.Usage == (core.Usage{}) {
		response.Usage = estimate
	}
	if err := finish(ctx, r, response.Usage, price, 0, callErr); err != nil {
		return ext.EmbedResponse{}, errors.Join(err, callErr)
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

func finish(ctx context.Context, r *budget.Reservation, usage core.Usage, price Price, searches int, callErr error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if usage != (core.Usage{}) {
		cost, err := price.cost(usage, searches)
		if err != nil {
			return errors.Join(err, r.ChargeEstimate(ctx))
		}
		return r.Settle(ctx, usage, cost)
	}
	if callErr != nil {
		var pe *ext.ProviderError
		if errors.As(callErr, &pe) {
			switch pe.Status {
			case 400, 401, 403, 404, 405, 413, 415, 422, 429:
				return r.Release(ctx)
			}
			if pe.NeverSent {
				return r.Release(ctx)
			}
		}
	}
	if searches > 0 {
		cost, err := price.cost(usage, searches)
		if err != nil {
			return errors.Join(err, r.ChargeEstimate(ctx))
		}
		if err := r.Settle(ctx, usage, cost); err != nil {
			return err
		}
		return errors.New("provider reported search without token usage")
	}
	return r.ChargeEstimate(ctx)
}

var _ ext.Gateway = (*Service)(nil)
