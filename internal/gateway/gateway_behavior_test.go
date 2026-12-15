package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/gateway/fakellm"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// fakeFactory serves scripted providers by configured provider name.
type fakeFactory struct {
	mu        sync.Mutex
	providers map[string]*fakellm.Provider
}

func (*fakeFactory) Kind() string { return "fake" }
func (f *fakeFactory) New(_ context.Context, cfg ext.ProviderConfig) (ext.Provider, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.providers[cfg.Name], nil
}

func ok(text string) func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
	return func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: text}}},
			Usage: core.Usage{InputTokens: 5, OutputTokens: 3}}, nil
	}
}

func failWith(pe *ext.ProviderError) func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
	return func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return ext.ModelResponse{}, pe }
}

type behavior struct {
	t       *testing.T
	store   fixtureStore
	s       *Service
	id      core.Identity
	fakes   map[string]*fakellm.Provider
	secrets *extfake.TenantSecretResolver
	logs    *bytes.Buffer
}

// newBehavior wires providers "a", "b" (and "c" unprofiled) behind the fake kind.
func newBehavior(t *testing.T, models []string, prices map[string]Price, grounding bool, hooks ...ext.Hook) *behavior {
	t.Helper()
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 1_000_000_000},
		ext.PlanSpec{Name: "fixture", DailyAIRequests: 100, DailyToolCalls: 100, DailyCostMicroUSD: 1_000_000_000}, plan.Config{})
	profile, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	profile.Models, profile.Grounding = models, grounding
	tenant.Profiles = []core.Profile{profile}
	fakes := map[string]*fakellm.Provider{"a": {ProviderName: "a"}, "b": {ProviderName: "b"}, "c": {ProviderName: "c"}}
	tenant.Providers = map[string]ProviderSpec{}
	resolver := extfake.NewTenantSecretResolver()
	for name := range fakes {
		tenant.Providers[name] = ProviderSpec{Kind: "fake", SecretRef: name + "-ref"}
		resolver.SetTenantSecret("sample", name+"-ref", "synthetic-"+name)
	}
	logs := &bytes.Buffer{}
	s, err := New(Config{Tenants: map[core.TenantID]TenantConfig{"sample": tenant}, Secrets: resolver, Prices: prices,
		Factories: []ext.ProviderFactory{&fakeFactory{providers: fakes}}, Hooks: hooks,
		GroundingCooldown: time.Hour, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	if err != nil {
		t.Fatal(err)
	}
	return &behavior{t: t, store: store, s: s, id: id, fakes: fakes, secrets: resolver, logs: logs}
}

func (b *behavior) request(models ...string) ext.ModelRequest {
	return ext.ModelRequest{Identity: b.id, Models: models, MaxOutputTokens: 16, Purpose: "test",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "private-message-content"}}}}}
}

func (b *behavior) count(query string, args ...any) int {
	b.t.Helper()
	var n int
	if err := b.store.tenants["sample"].QueryRow(query, args...).Scan(&n); err != nil {
		b.t.Fatal(err)
	}
	return n
}

func (b *behavior) aiCounter() int {
	b.t.Helper()
	return b.count("SELECT coalesce(sum(count),0) FROM plan_counters WHERE kind = 'ai_requests'")
}

var cheap = Price{Date: "2026-11-27", Input: 1_000_000, Output: 1_000_000, Search: 1000}

func TestGateway_FallbackOrderAndConsumeAIChargedOnce(t *testing.T) {
	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": cheap}, false)
	b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: 503, Retryable: true, Err: errors.New("unavailable")})
	b.fakes["b"].Reply = ok("from b")
	res, err := b.s.Generate(t.Context(), b.request())
	if err != nil || res.Model != "b/m2" || res.Message.Parts[0].Text != "from b" {
		t.Fatalf("fallback: %+v, %v", res, err)
	}
	if len(b.fakes["a"].Calls()) != 1 || len(b.fakes["b"].Calls()) != 1 {
		t.Fatal("chain order was not a then b")
	}
	if got := b.aiCounter(); got != 1 {
		t.Fatalf("ConsumeAI charged %d times across fallbacks", got)
	}
	// The failed 5xx attempt is charged at its estimate; the success settles actual usage.
	if got := b.count("SELECT count(*) FROM budget_reservations WHERE state = 'settled'"); got != 2 {
		t.Fatalf("settled reservations: %d", got)
	}
	if got := b.count("SELECT count(*) FROM budget_reservations WHERE state = 'open'"); got != 0 {
		t.Fatalf("open reservations: %d", got)
	}
	logged := b.logs.String()
	if !strings.Contains(logged, "model=a/m1") || !strings.Contains(logged, "status=503") {
		t.Fatalf("failed attempt was not logged: %s", logged)
	}
	if strings.Contains(logged, "private-message-content") || strings.Contains(logged, "synthetic-a") {
		t.Fatalf("log leaked content or secret: %s", logged)
	}
}

func TestGateway_NonRetryableClientErrorStopsButDeadCredentialsFallThrough(t *testing.T) {
	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": cheap}, false)
	b.fakes["b"].Reply = ok("from b")
	b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: 400, Err: errors.New("bad request")})
	var pe *ext.ProviderError
	if _, err := b.s.Generate(t.Context(), b.request()); !errors.As(err, &pe) || pe.Status != 400 || len(b.fakes["b"].Calls()) != 0 {
		t.Fatalf("generic 400 must stop the chain: %v", err)
	}
	for _, status := range []int{401, 403, 404, 429} {
		b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: status, Err: errors.New("dead")})
		if res, err := b.s.Generate(t.Context(), b.request()); err != nil || res.Model != "b/m2" {
			t.Fatalf("status %d did not fall through: %+v, %v", status, res, err)
		}
	}
	// A missing tenant secret for the primary must not take the profile down.
	b.fakes["a"].Reply = ok("from a")
	b.secrets.SetTenantSecret("sample", "a-ref", "")
	if res, err := b.s.Generate(t.Context(), b.request()); err != nil || res.Model != "b/m2" {
		t.Fatalf("unbuildable primary did not fall through: %+v, %v", res, err)
	}
}

func TestGateway_NeverSentFailuresReleaseBudgetAndRefundPlanRequest(t *testing.T) {
	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": cheap}, false)
	dead := failWith(&ext.ProviderError{Provider: "x", NeverSent: true, Retryable: true, Err: errors.New("dial")})
	b.fakes["a"].Reply, b.fakes["b"].Reply = dead, dead
	if _, err := b.s.Generate(t.Context(), b.request()); err == nil {
		t.Fatal("expected failure")
	}
	if got := b.aiCounter(); got != 0 {
		t.Fatalf("AI request stayed consumed after calls that never reached a model: %d", got)
	}
	if got := b.count("SELECT count(*) FROM budget_reservations WHERE state = 'released'"); got != 2 {
		t.Fatalf("released reservations: %d", got)
	}
	// A real (charged) first attempt keeps the request consumed even if the next attempt is released.
	b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: 503, Retryable: true, Err: errors.New("down")})
	b.fakes["b"].Reply = failWith(&ext.ProviderError{Provider: "b", Status: 404, Err: errors.New("gone")})
	if _, err := b.s.Generate(t.Context(), b.request()); err == nil {
		t.Fatal("expected failure")
	}
	if got := b.aiCounter(); got != 1 {
		t.Fatalf("charged attempt must keep the request consumed: %d", got)
	}
}

func TestGateway_AllowlistDenialPriceGateAndGroundingCooldown(t *testing.T) {
	zero := Price{Date: "2026-11-27"}
	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": zero, "c/m3": cheap}, true)
	for _, name := range []string{"a", "b", "c"} {
		b.fakes[name].Reply = ok("from " + name)
	}
	// Allowlist: a model outside profile.Models is denied before any provider call.
	if _, err := b.s.Generate(t.Context(), b.request("c/m3")); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("allowlist: %v", err)
	}
	if len(b.fakes["c"].Calls()) != 0 || b.count("SELECT count(*) FROM budget_reservations") != 0 {
		t.Fatal("denied model reached the provider or reserved budget")
	}
	// Price gate: a zero-priced model is skipped, and alone it is refused.
	if res, err := b.s.Generate(t.Context(), b.request("b/m2", "a/m1")); err != nil || res.Model != "a/m1" || len(b.fakes["b"].Calls()) != 0 {
		t.Fatalf("zero price was not skipped: %+v, %v", res, err)
	}
	if _, err := b.s.Generate(t.Context(), b.request("b/m2")); !errors.Is(err, ErrPrice) {
		t.Fatalf("zero price alone: %v", err)
	}
	// Grounding cooldown: a 429 on a grounded call turns grounding off for later calls.
	b.fakes["a"].Reply = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if req.Grounding {
			return ext.ModelResponse{}, &ext.ProviderError{Provider: "a", Status: 429, Retryable: true, Err: errors.New("quota")}
		}
		return ok("ungrounded")(context.Background(), req)
	}
	req := b.request("a/m1")
	req.Grounding = true
	if _, err := b.s.Generate(t.Context(), req); err == nil {
		t.Fatal("grounded call should have hit 429")
	}
	res, err := b.s.Generate(t.Context(), req)
	if err != nil || res.Message.Parts[0].Text != "ungrounded" {
		t.Fatalf("grounding cooldown: %+v, %v", res, err)
	}
	calls := b.fakes["a"].Calls()
	if !calls[len(calls)-2].Grounding || calls[len(calls)-1].Grounding {
		t.Fatalf("grounding flags across calls: %+v", calls)
	}
}

func TestGateway_HooksDenyAndTaint(t *testing.T) {
	deny := extfake.NewHook("deny", ext.StagePreModel)
	b := newBehavior(t, []string{"a/m1"}, map[string]Price{"a/m1": cheap}, false, deny)
	b.fakes["a"].Reply = ok("never")
	if _, err := b.s.Generate(t.Context(), b.request()); !errors.Is(err, core.ErrPermissionDenied) || len(b.fakes["a"].Calls()) != 0 {
		t.Fatalf("pre_model deny: %v", err)
	}
	if b.count("SELECT count(*) FROM budget_reservations") != 0 {
		t.Fatal("denied call reserved budget")
	}

	taint := extfake.NewHook("taint", ext.StagePreModel)
	taint.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) {
		return ext.Verdict{Decision: core.Allow, Taint: true}, nil
	}
	post := extfake.NewHook("post", ext.StagePostModel)
	post.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) { return ext.Verdict{Decision: core.Allow}, nil }
	b = newBehavior(t, []string{"a/m1"}, map[string]Price{"a/m1": cheap}, false, taint, post)
	b.fakes["a"].Reply = ok("fine")
	if _, err := b.s.Generate(t.Context(), b.request()); err != nil {
		t.Fatal(err)
	}
	if events := post.Events(); len(events) != 1 || !events[0].Tainted {
		t.Fatalf("pre_model taint did not reach post_model: %+v", events)
	}

	failing := extfake.NewHook("failing", ext.StagePostModel)
	failing.CheckFn = func(context.Context, ext.Event) (ext.Verdict, error) {
		return ext.Verdict{}, errors.New("hook crashed")
	}
	b = newBehavior(t, []string{"a/m1"}, map[string]Price{"a/m1": cheap}, false, failing)
	b.fakes["a"].Reply = ok("fine")
	if _, err := b.s.Generate(t.Context(), b.request()); err == nil {
		t.Fatal("a failing post_model hook must fail closed")
	}
}

func TestGateway_PaidResponseSurvivesSettlementFailure(t *testing.T) {
	b := newBehavior(t, []string{"a/m1"}, map[string]Price{"a/m1": cheap}, false)
	b.fakes["a"].Reply = func(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		// Break accounting after the provider call succeeded.
		if _, err := b.store.tenants["sample"].ExecContext(ctx, "ALTER TABLE usage RENAME TO usage_broken"); err != nil {
			t.Error(err)
		}
		return ok("paid answer")(ctx, req)
	}
	res, err := b.s.Generate(t.Context(), b.request())
	if err != nil || res.Message.Parts[0].Text != "paid answer" {
		t.Fatalf("paid response dropped on settlement failure: %+v, %v", res, err)
	}
	if got := b.count("SELECT count(*) FROM budget_reservations WHERE state = 'open'"); got != 1 {
		t.Fatalf("reservation must stay open and counted for the sweeper: %d", got)
	}
	if !strings.Contains(b.logs.String(), "settlement failed") {
		t.Fatalf("settlement failure was not logged: %s", b.logs.String())
	}
	// Once accounting works again the sweeper charges the expired hold.
	if _, err := b.store.tenants["sample"].Exec("ALTER TABLE usage_broken RENAME TO usage"); err != nil {
		t.Fatal(err)
	}
	if _, err := b.store.tenants["sample"].Exec("UPDATE budget_reservations SET expires_at = 1"); err != nil {
		t.Fatal(err)
	}
	ledger := b.s.tenants["sample"].Budget
	if n, err := ledger.Sweep(t.Context()); err != nil || n != 1 {
		t.Fatalf("sweep: %d, %v", n, err)
	}
	if b.count("SELECT count(*) FROM budget_reservations WHERE state = 'open'") != 0 || b.count("SELECT count(*) FROM usage") != 1 {
		t.Fatal("sweep did not charge the expired reservation")
	}
	if n, err := ledger.Sweep(t.Context()); err != nil || n != 0 {
		t.Fatalf("second sweep: %d, %v", n, err)
	}
}

func TestBudget_FinishIsIdempotentButNotSilentOnConflict(t *testing.T) {
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 1000}, ext.PlanSpec{Name: "fixture"}, plan.Config{})
	_, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	r, err := tenant.Budget.Reserve(t.Context(), id, "m/x", "test", "2026-11-27", budget.Amount{Tokens: 10, MicroUSD: 10}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Release(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(t.Context()); err != nil {
		t.Fatalf("repeated release must be idempotent: %v", err)
	}
	if err := r.Settle(t.Context(), core.Usage{InputTokens: 1}, 1); !errors.Is(err, budget.ErrReservationFinalized) {
		t.Fatalf("settle after release: %v", err)
	}
	if _, err := store.tenants["sample"].Exec("DELETE FROM budget_reservations"); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(t.Context()); !errors.Is(err, budget.ErrReservationNotFound) {
		t.Fatalf("missing reservation: %v", err)
	}
}

type fakeEmbedder struct {
	dim     int
	vectors func(n int) [][]float32
}

func (fakeEmbedder) Model() string { return "emb" }
func (e fakeEmbedder) Dim() int    { return e.dim }
func (e fakeEmbedder) Embed(_ context.Context, _ core.Identity, _ bool, texts []string) ([][]float32, error) {
	return e.vectors(len(texts)), nil
}

func TestGateway_EmbedLocalAndRemoteBudgeting(t *testing.T) {
	var remoteCalls int
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		remoteCalls++
		if strings.Contains(r.URL.Path, "bad-model") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
			return
		}
		if strings.Contains(r.URL.Path, "down-model") {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		_, _ = io.WriteString(w, `{"embedding":{"values":[0.5,0.25]}}`)
	}))
	defer server.Close()
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 1_000_000_000},
		ext.PlanSpec{Name: "fixture", DailyAIRequests: 100}, plan.Config{})
	profile, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	profile.Models = []string{"local/emb", "local/bad", "gemini/embedding-test", "gemini/bad-model", "gemini/down-model"}
	tenant.Profiles = []core.Profile{profile}
	tenant.Providers = map[string]ProviderSpec{"gemini": {Kind: "gemini", SecretRef: "g", BaseURL: server.URL + "/v1beta"}}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret("sample", "g", "synthetic-key")
	embedPrice := Price{Date: "2026-11-27", Input: 1_000_000, Output: 1}
	s, err := New(Config{Tenants: map[core.TenantID]TenantConfig{"sample": tenant}, Secrets: resolver, AllowLoopbackEndpoints: true,
		Prices: map[string]Price{"gemini/embedding-test": embedPrice, "gemini/bad-model": embedPrice, "gemini/down-model": embedPrice},
		LocalEmbedders: map[string]ext.Embedder{
			"local/emb": fakeEmbedder{dim: 2, vectors: func(n int) [][]float32 {
				out := make([][]float32, n)
				for i := range out {
					out[i] = []float32{1, 2}
				}
				return out
			}},
			"local/bad": fakeEmbedder{dim: 3, vectors: func(n int) [][]float32 {
				out := make([][]float32, n)
				for i := range out {
					out[i] = []float32{1, 2}
				}
				return out
			}},
		}})
	if err != nil {
		t.Fatal(err)
	}
	counter := func() int {
		var n int
		_ = store.tenants["sample"].QueryRow("SELECT coalesce(sum(count),0) FROM plan_counters").Scan(&n)
		return n
	}
	embed := func(model string, texts ...string) (ext.EmbedResponse, error) {
		return s.Embed(t.Context(), ext.EmbedRequest{Identity: id, Model: model, Texts: texts})
	}

	res, err := embed("local/emb", "one", "two")
	if err != nil || res.Dim != 2 || len(res.Vectors) != 2 || res.Model != "local/emb" {
		t.Fatalf("local embed: %+v, %v", res, err)
	}
	var cost int64
	if err := store.tenants["sample"].QueryRow("SELECT coalesce(sum(cost_micro_usd),0) FROM usage").Scan(&cost); err != nil || cost != 0 {
		t.Fatalf("local embedding must be free: %d, %v", cost, err)
	}
	if _, err := embed("local/bad", "one"); err == nil || !strings.Contains(err.Error(), "dimension") {
		t.Fatalf("invalid dimension accepted: %v", err)
	}
	if _, err := embed("local/emb"); err == nil {
		t.Fatal("empty texts accepted")
	}
	if _, err := embed("local/not-allowed", "x"); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("embed allowlist: %v", err)
	}
	before := counter()
	res, err = embed("gemini/embedding-test", "one", "two")
	if err != nil || res.Dim != 2 || len(res.Vectors) != 2 || remoteCalls != 2 {
		t.Fatalf("remote embed: %+v, calls %d, %v", res, remoteCalls, err)
	}
	var charged int64
	if err := store.tenants["sample"].QueryRow("SELECT coalesce(sum(cost_micro_usd),0) FROM usage").Scan(&charged); err != nil || charged <= 0 {
		t.Fatalf("remote embedding was not billed: %d, %v", charged, err)
	}
	if counter() != before {
		t.Fatalf("remote embed consumed %d requests", counter()-before)
	}
	// A definitive 404 releases the budget and leaves the plan requests alone.
	before = counter()
	var open int
	if _, err := embed("gemini/bad-model", "one"); err == nil {
		t.Fatal("expected 404")
	}
	if counter() != before {
		t.Fatal("a refused embedding changed the plan requests")
	}
	// A 502 is charged at its estimate, again without a plan request.
	if _, err := embed("gemini/down-model", "one"); err == nil {
		t.Fatal("expected 502")
	}
	if counter() != before {
		t.Fatal("a failed embedding changed the plan requests")
	}
	total := charged
	if err := store.tenants["sample"].QueryRow("SELECT coalesce(sum(cost_micro_usd),0) FROM usage").Scan(&total); err != nil || total <= charged {
		t.Fatalf("a 502 embedding was not charged: %d after %d, %v", total, charged, err)
	}
	if err := store.tenants["sample"].QueryRow("SELECT count(*) FROM budget_reservations WHERE state = 'open'").Scan(&open); err != nil || open != 0 {
		t.Fatalf("open reservations after embeds: %d, %v", open, err)
	}
}

var _ = sql.ErrNoRows

// A 429 is retried on the same model, honouring Retry-After, before the chain moves on.
func TestGateway_RateLimitRetriesSameModelWithRetryAfter(t *testing.T) {
	var waits []time.Duration
	old := rateLimitSleep
	rateLimitSleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	t.Cleanup(func() { rateLimitSleep = old })

	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": cheap}, false)
	b.fakes["b"].Reply = ok("from b")
	n := 0
	b.fakes["a"].Reply = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		n++
		if n < 3 {
			return ext.ModelResponse{}, &ext.ProviderError{Provider: "a", Status: 429, Retryable: true,
				Err: &httpx.Detail{RetryAfter: 5 * time.Second}}
		}
		return ok("from a")(context.Background(), ext.ModelRequest{})
	}
	res, err := b.s.Generate(t.Context(), b.request())
	if err != nil || res.Model != "a/m1" || n != 3 || len(b.fakes["b"].Calls()) != 0 {
		t.Fatalf("429 was not retried on the same model: %+v err=%v calls=%d", res, err, n)
	}
	if len(waits) != 2 || waits[0] != 5*time.Second || waits[1] != 5*time.Second {
		t.Fatalf("Retry-After not honoured: %v", waits)
	}
}

func TestGateway_RateLimitBackoffIsBoundedAndFallsThrough(t *testing.T) {
	var waits []time.Duration
	old := rateLimitSleep
	rateLimitSleep = func(_ context.Context, d time.Duration) error { waits = append(waits, d); return nil }
	t.Cleanup(func() { rateLimitSleep = old })

	b := newBehavior(t, []string{"a/m1", "b/m2"}, map[string]Price{"a/m1": cheap, "b/m2": cheap}, false)
	b.fakes["b"].Reply = ok("from b")
	b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: 429, Retryable: true, Err: errors.New("quota")})
	res, err := b.s.Generate(t.Context(), b.request())
	if err != nil || res.Model != "b/m2" {
		t.Fatalf("exhausted retries must fall through: %+v %v", res, err)
	}
	if len(waits) != maxRateLimitRetries || waits[0] != time.Second || waits[1] != 2*time.Second || waits[2] != 4*time.Second {
		t.Fatalf("backoff: %v", waits)
	}
	// A wait longer than the cap is not worth blocking the customer: fall through at once.
	waits = nil
	b.fakes["a"].Reply = failWith(&ext.ProviderError{Provider: "a", Status: 429, Retryable: true,
		Err: &httpx.Detail{RetryAfter: 2 * time.Minute}})
	if res, err := b.s.Generate(t.Context(), b.request()); err != nil || res.Model != "b/m2" || len(waits) != 0 {
		t.Fatalf("long Retry-After must not be waited: %+v %v %v", res, err, waits)
	}
}
