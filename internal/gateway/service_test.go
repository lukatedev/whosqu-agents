package gateway

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/gateway/opencodego"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// extfake has no Store fake. This adapter exercises the frozen schemas using
// synthetic single-connection SQLite databases scoped to the test.
type fixtureStore struct {
	engine  *sql.DB
	tenants map[core.TenantID]*sql.DB
}

func (s fixtureStore) Engine() *sql.DB { return s.engine }
func (s fixtureStore) Tenant(_ context.Context, id core.TenantID) (*sql.DB, func(), error) {
	if db := s.tenants[id]; db != nil {
		return db, func() {}, nil
	}
	return nil, nil, core.ErrNotFound
}
func (fixtureStore) SyncTenant(context.Context, core.Tenant) error { return core.ErrPermissionDenied }
func (fixtureStore) Close() error                                  { return nil }

func fixtureDB(t *testing.T, kind migrations.Kind) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	files, err := migrations.Files(kind)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if _, err := db.ExecContext(t.Context(), file.SQL); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

func makeStore(t *testing.T, ids ...core.TenantID) fixtureStore {
	t.Helper()
	s := fixtureStore{engine: fixtureDB(t, migrations.KindEngine), tenants: make(map[core.TenantID]*sql.DB)}
	for _, id := range ids {
		s.tenants[id] = fixtureDB(t, migrations.KindAgent)
	}
	return s
}

func identity(t *testing.T, tenant core.TenantID, profile core.ProfileID, kind core.ProfileKind, trust core.Trust) (core.Profile, core.Identity) {
	t.Helper()
	p := core.Profile{TenantID: tenant, ID: profile, Kind: kind}
	id, err := core.NewIdentity(tenant, p, core.PrincipalID(profile), trust, core.OriginDirect, "chat-fixture", "turn-fixture")
	if err != nil {
		t.Fatal(err)
	}
	return p, id
}

func fixtureTenant(t *testing.T, store fixtureStore, name core.TenantID, cfg budget.Config, limits ext.PlanSpec, pc plan.Config) TenantConfig {
	t.Helper()
	tenant := core.Tenant{ID: name, Timezone: "UTC", Plan: limits.Name}
	b, err := budget.New(store, tenant, cfg)
	if err != nil {
		t.Fatal(err)
	}
	p, err := plan.New(store, extfake.NewPlanCatalog(limits), tenant, pc)
	if err != nil {
		t.Fatal(err)
	}
	return TenantConfig{Budget: b, Plan: p}
}

func gatewayFixture(t *testing.T, tenant TenantConfig, resolver ext.TenantSecretResolver, ref string, price Price) *Service {
	t.Helper()
	s, err := New(Config{Tenants: map[core.TenantID]TenantConfig{"sample": tenant}, Secrets: resolver, Prices: map[string]Price{ref: price},
		AllowLoopbackEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestQuotaAndBudget_NoBypassAndOwnerHeadroomReserved(t *testing.T) {
	// Security test #25. P4 and P6 mutation/download callers use these P2
	// boundaries. Exercise the shared guard with real synthetic SQLite rows.
	store := makeStore(t, "sample", "other")
	tenant := fixtureTenant(t, store, "sample", budget.Config{
		Daily: budget.Amount{Tokens: 1000, MicroUSD: 1000}, HostDailyMicroUSD: 1000,
	}, ext.PlanSpec{Name: "fixture", MediaMaxMB: 1, DBMaxMB: 16, DailyAIRequests: 2}, plan.Config{MemoryMaxMB: 1, SenderAI: 2})
	_, owner := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	_, guest := identity(t, "sample", "guest", core.ProfilePublic, core.TrustCustomer)
	_, other := identity(t, "other", "guest", core.ProfilePublic, core.TrustCustomer)
	ctx := t.Context()

	err := tenant.Plan.WriteMemory(ctx, owner, func(tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO memories(id, owner_profile, content, valid_from, created_at, updated_at)
			VALUES ('synthetic-memory','owner',?,0,0,0)`, string(bytes.Repeat([]byte{'x'}, plan.MiB)))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, mutation := range []string{"Apply", "AddEpisode", "Decide", "Consolidate", "Undo"} {
		t.Run(mutation, func(t *testing.T) {
			err := tenant.Plan.WriteMemory(t.Context(), owner, func(*sql.Tx) error {
				t.Error("full memory admitted a mutation")
				return nil
			})
			if !errors.Is(err, plan.ErrLimit) {
				t.Fatalf("full memory: %v", err)
			}
		})
	}
	t.Run("actual attachment bytes", func(t *testing.T) {
		channel := extfake.NewChannel("fixture", "fixture")
		att := core.Attachment{Ref: "synthetic", Size: 1}
		channel.PutBlob(att.Ref, make([]byte, 5*plan.MiB))
		payload, err := channel.Fetch(t.Context(), att)
		if err != nil {
			t.Fatal(err)
		}
		defer payload.Close()
		n, err := tenant.Plan.CopyAttachment(owner, 0, io.Discard, payload)
		if !errors.Is(err, plan.ErrLimit) || n != plan.MiB+1 {
			t.Fatalf("spoofed attachment size accepted, read %d: %v", n, err)
		}
		if err := tenant.Plan.CheckFiles(other, 0, 1); !errors.Is(err, core.ErrInvalidIdentity) {
			t.Fatalf("cross-tenant file quota query: %v", err)
		}
	})
	t.Run("atomic plan counters", func(t *testing.T) {
		principals := []core.Identity{guest, guest, guest, guest}
		var allowed atomic.Int32
		var wg sync.WaitGroup
		for _, principal := range principals {
			wg.Go(func() {
				err := tenant.Plan.ConsumeAI(t.Context(), principal)
				if err == nil {
					allowed.Add(1)
				} else if !errors.Is(err, plan.ErrLimit) {
					t.Errorf("plan counter: %v", err)
				}
			})
		}
		wg.Wait()
		if allowed.Load() != 2 {
			t.Fatalf("allowed %d AI requests", allowed.Load())
		}
		if err := tenant.Plan.ConsumeAI(t.Context(), owner); !errors.Is(err, plan.ErrLimit) {
			t.Fatalf("tenant counter bypass: %v", err)
		}
		var rows int
		if err := store.tenants["sample"].QueryRow("SELECT count(*) FROM plan_sender_counters WHERE principal = ?", owner.Principal).Scan(&rows); err != nil || rows != 0 {
			t.Fatalf("rejected tenant write left sender counter: %d, %v", rows, err)
		}
	})
	t.Run("database footprint", func(t *testing.T) {
		err := tenant.Plan.Write(t.Context(), owner, func(tx *sql.Tx) error {
			_, err := tx.ExecContext(t.Context(), "CREATE TABLE synthetic_data(payload BLOB)")
			if err != nil {
				return err
			}
			_, err = tx.ExecContext(t.Context(), "INSERT INTO synthetic_data VALUES (zeroblob(?))", 16*plan.MiB)
			return err
		})
		if !errors.Is(err, plan.ErrLimit) {
			t.Fatalf("oversize database write: %v", err)
		}
	})
	t.Run("owner reserve and host circuit breaker", func(t *testing.T) {
		reserve := func(b *budget.Ledger, id core.Identity, amount int64) (*budget.Reservation, error) {
			return b.Reserve(t.Context(), id, "fixture/model", "test", "2026-11-27",
				budget.Amount{Tokens: amount, MicroUSD: amount}, time.Minute)
		}
		r, err := reserve(tenant.Budget, guest, 750)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Settle(t.Context(), core.Usage{InputTokens: 750}, 750); err != nil {
			t.Fatal(err)
		}
		if _, err := reserve(tenant.Budget, guest, 1); !errors.Is(err, budget.ErrLimit) {
			t.Fatalf("public budget bypass: %v", err)
		}
		o, err := reserve(tenant.Budget, owner, 250)
		if err != nil {
			t.Fatalf("owner reserve unusable: %v", err)
		}
		b := fixtureTenant(t, store, "other", budget.Config{HostDailyMicroUSD: 1000}, ext.PlanSpec{Name: "fixture"}, plan.Config{}).Budget
		if _, err := reserve(b, other, 1); !errors.Is(err, budget.ErrLimit) {
			t.Fatalf("host budget bypass: %v", err)
		}
		if err := o.Settle(t.Context(), core.Usage{InputTokens: 250}, 250); err != nil {
			t.Fatalf("owner could not complete: %v", err)
		}
	})
}

func TestOpenCodeGo_ContractAndNeverSentBudgetRelease(t *testing.T) {
	// Findings 1.7 and 1.10: OpenCode Go dialects, configurable deadlines,
	// and full token and USD release only for definitive pre-send failures.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := requestBody(t, r)
		if r.URL.Path == "/zen/go/v1/messages" {
			if r.Header.Get("X-Api-Key") != "synthetic-key" || body["model"] != "minimax-test" {
				t.Errorf("wrong OpenCode Messages request: %v", body)
			}
			_, _ = io.WriteString(w, `{"stop_reason":"end_turn","content":[{"type":"text","text":"fixture"}],"usage":{"input_tokens":2,"output_tokens":1}}`)
			return
		}
		if r.URL.Path != "/zen/go/v1/chat/completions" || r.Header.Get("Authorization") != "Bearer synthetic-key" ||
			body["max_tokens"] != float64(32) || field(body, "thinking", "type") != "enabled" {
			t.Errorf("wrong OpenCode Chat contract: %s %v", r.URL.Path, body)
		}
		if body["model"] == "deepseek-slow" {
			select {
			case <-r.Context().Done():
			case <-time.After(time.Second):
			}
			return
		}
		_, _ = io.WriteString(w, `{"choices":[{"finish_reason":"stop","message":{"content":"fixture"}}],"usage":{"prompt_tokens":2,"completion_tokens":1}}`)
	}))
	defer server.Close()
	p := opencodego.New(server.URL+"/zen/go/v1", "synthetic-key", server.Client())
	req := ext.ModelRequest{Models: []string{"opencode-go/deepseek-test"}, Thinking: "low", MaxOutputTokens: 32,
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "fixture"}}}}}
	res, err := p.Generate(t.Context(), req)
	if err != nil || res.Usage.InputTokens != 2 || res.Message.Parts[0].Text != "fixture" {
		t.Fatalf("OpenCode Chat: %+v, %v", res, err)
	}
	messages := req
	messages.Models = []string{"opencode-go/minimax-test"}
	messages.Thinking = "off"
	if res, err := p.Generate(t.Context(), messages); err != nil || res.Usage.OutputTokens != 1 {
		t.Fatalf("OpenCode Messages: %+v, %v", res, err)
	}
	slow := req
	slow.Models = []string{"opencode-go/deepseek-slow"}
	slow.Timeout = 80 * time.Millisecond
	var pe *ext.ProviderError
	if _, err := p.Generate(t.Context(), slow); !errors.Is(err, context.DeadlineExceeded) || !errors.As(err, &pe) || pe.NeverSent {
		t.Fatalf("sent timeout classification: %v", err)
	}

	server.Close()
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 10_000}, ext.PlanSpec{Name: "fixture"}, plan.Config{})
	profile, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	profile.Models = req.Models
	tenant.Profiles = []core.Profile{profile}
	tenant.Providers = map[string]ProviderSpec{"opencode-go": {Kind: "opencode-go", SecretRef: "fixture", BaseURL: server.URL + "/zen/go/v1"}}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret("sample", "fixture", "synthetic-key")
	s := gatewayFixture(t, tenant, resolver, req.Models[0], Price{Date: "2026-11-27", Input: 1_000_000, Output: 1_000_000})
	req.Identity = id
	pe = nil
	if _, err := s.Generate(t.Context(), req); !errors.As(err, &pe) || !pe.NeverSent {
		t.Fatalf("pre-send transport failure: %v", err)
	}
	var state string
	var usage, host int64
	if err := store.tenants["sample"].QueryRow("SELECT state, (SELECT count(*) FROM usage) FROM budget_reservations").Scan(&state, &usage); err != nil || state != "released" || usage != 0 {
		t.Fatalf("reservation after dial failure: %s, billed %d, %v", state, usage, err)
	}
	if err := store.Engine().QueryRow("SELECT cost_micro_usd FROM host_budget_day").Scan(&host); err != nil || host != 0 {
		t.Fatalf("host hold after dial failure: %d, %v", host, err)
	}
}

func TestGateway_BlocksOperatorSecretToCustomBaseURL(t *testing.T) {
	// A2: a provider alias or even a built-in kind with a configured base
	// URL may resolve only tenant-vault credentials. Redirects stay blocked.
	var customCalls, redirected atomic.Int32
	sink := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		redirected.Add(1)
	}))
	defer sink.Close()
	custom := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		customCalls.Add(1)
		if r.Header.Get("Authorization") != "Bearer tenant-fixture" {
			t.Error("custom HTTP endpoint received the wrong credential")
		}
		http.Redirect(w, r, sink.URL, http.StatusTemporaryRedirect)
	}))
	defer custom.Close()

	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{}, ext.PlanSpec{Name: "fixture"}, plan.Config{})
	profile, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	ref := "openai/gpt-fixture"
	profile.Models = []string{ref}
	tenant.Profiles = []core.Profile{profile}
	tenant.Providers = map[string]ProviderSpec{"openai": {Kind: "openai", SecretRef: "fixture", BaseURL: custom.URL + "/v1"}}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetOperatorSecret("fixture", "operator-fixture")
	resolver.SetTenantSecret("other", "fixture", "other-fixture")
	s := gatewayFixture(t, tenant, resolver, ref, Price{Date: "2026-11-27", Input: 1_000_000, Output: 1_000_000})
	req := ext.ModelRequest{Identity: id, MaxOutputTokens: 8, Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "fixture"}}}}}
	if _, err := s.Generate(t.Context(), req); err == nil || customCalls.Load() != 0 {
		t.Fatalf("operator or another tenant credential reached custom endpoint: %v", err)
	}
	resolver.SetTenantSecret("sample", "fixture", "tenant-fixture")
	var pe *ext.ProviderError
	if _, err := s.Generate(t.Context(), req); !errors.As(err, &pe) || pe.Status != 307 || customCalls.Load() != 1 || redirected.Load() != 0 {
		t.Fatalf("tenant credential or redirect handling: %v, custom %d, redirected %d", err, customCalls.Load(), redirected.Load())
	}
}

// Regression for Finding #9: DefaultPrices includes all legacy opencode-go/* and
// newer Gemini/OpenAI/Anthropic catalog models, all valid and priceable.
func TestGateway_DefaultPricesIncludesOpenCodeGoAndCatalogParity(t *testing.T) {
	prices := DefaultPrices()
	required := []string{
		"gemini/gemini-4-carbon", "gemini/gemini-4-argon", "gemini/gemini-4-neon", "gemini/gemini-4-hydrogen",
		"gemini/gemini-3.8-flash", "gemini/gemini-3.5-flash-lite", "gemini/gemini-3.1-flash-lite", "gemini/gemini-embedding-2",
		"openai/gpt-6.2-sol", "openai/gpt-6.1-sol", "openai/gpt-6.1-terra", "openai/gpt-6-luna",
		"openai/gpt-5.4-mini", "openai/gpt-5.4-nano", "openai/text-embedding-3-small", "openai/text-embedding-3-large",
		"responses/gpt-6.2-sol", "responses/gpt-6.1-sol", "responses/gpt-6.1-terra", "responses/gpt-6-luna",
		"responses/gpt-5.4-mini", "responses/gpt-5.4-nano", "responses/text-embedding-3-small", "responses/text-embedding-3-large",
		"anthropic/claude-fable-5-2", "anthropic/claude-opus-5-5", "anthropic/claude-sonnet-5-5", "anthropic/claude-haiku-5-5",
		"opencode-go/deepseek-v4.1-flash", "opencode-go/deepseek-v4-pro",
		"opencode-go/glm-5.3", "opencode-go/glm-5.3-flash", "opencode-go/glm-5.4",
		"opencode-go/hy3", "opencode-go/hy4", "opencode-go/hy4-flash",
		"opencode-go/kimi-k3", "opencode-go/kimi-k3.1-pro", "opencode-go/longcat-2.5",
		"opencode-go/mimo-v2.6-flash", "opencode-go/mimo-v2.6-pro",
		"opencode-go/minimax-m3.1-flash", "opencode-go/minimax-m4", "opencode-go/step-5",
	}
	for _, ref := range required {
		p, ok := prices[ref]
		if !ok {
			t.Errorf("DefaultPrices missing %q", ref)
			continue
		}
		if !p.valid() {
			t.Errorf("DefaultPrices[%q] invalid: %+v", ref, p)
		}
		if _, err := p.cost(core.Usage{InputTokens: 1000, CachedTokens: 100, OutputTokens: 500}, 0); err != nil {
			t.Errorf("DefaultPrices[%q].cost failed: %v", ref, err)
		}
	}
}
