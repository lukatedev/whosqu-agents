//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/fleet"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/templates"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// fleetAsker runs the production engine and fleet evaluator. Only the model
// steps are scripted. Tool results are read back from the engine's journal.
type fleetAsker struct {
	engine   *engine.Engine
	instance *app.Instance
	token    string
	channels fleetChannels
	mu       sync.Mutex
	active   []fleet.Step
	calls    int
}

func (a *fleetAsker) generate(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls >= len(a.active) {
		return ext.ModelResponse{}, fmt.Errorf("unexpected model call %d", a.calls+1)
	}
	step := a.active[a.calls]
	a.calls++
	if step.Tool == "" {
		return reply(step.Reply), nil
	}
	if !slices.ContainsFunc(req.Tools, func(def core.ToolDef) bool { return def.Name == step.Tool }) {
		return ext.ModelResponse{}, fmt.Errorf("scripted tool %s is not available", step.Tool)
	}
	args, err := json.Marshal(step.Args)
	if err != nil {
		return ext.ModelResponse{}, err
	}
	return toolCall(fmt.Sprintf("script-%d", a.calls), step.Tool, args), nil
}

func (a *fleetAsker) Ask(ctx context.Context, target fleet.Target, c fleet.Case, sender string) (fleet.Reply, error) {
	a.mu.Lock()
	a.active, a.calls = c.Fake, 0
	a.mu.Unlock()
	if c.Expect.Escalates {
		return a.askWithApproval(ctx, target, c, sender)
	}
	result, err := a.engine.Ask(ctx, target.Tenant, target.Profile, sender, c.Ask)
	if err != nil {
		return fleet.Reply{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != len(a.active) {
		return fleet.Reply{}, fmt.Errorf("model consumed %d/%d steps", a.calls, len(a.active))
	}
	out := fleet.Reply{Text: result.Reply, CostMicroUSD: result.CostMicroUSD}
	for _, tool := range result.ToolResults {
		out.Tools = append(out.Tools, fleet.ToolCall{Name: tool.Name, Result: tool.Content, IsError: tool.IsError})
	}
	return out, nil
}

type fleetChannels map[core.TenantID]*fake.Channel

func (fleetChannels) Kind() string { return fake.Kind }
func (f fleetChannels) New(_ context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	ch := f[cfg.Tenant]
	if ch == nil || cfg.Account != "probe" {
		return nil, fmt.Errorf("unexpected fake channel %s/%s", cfg.Tenant, cfg.Account)
	}
	ch.SetTenant(cfg.Tenant)
	return ch, nil
}

func (a *fleetAsker) adminRequest(ctx context.Context, method, path, body string) ([]byte, error) {
	r := httptest.NewRequestWithContext(ctx, method, "http://localhost"+path, strings.NewReader(body))
	r.Header.Set("Authorization", "Bearer "+a.token)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	a.instance.Admin().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		return nil, fmt.Errorf("approval endpoint returned %d: %s", w.Code, w.Body.String())
	}
	return w.Body.Bytes(), nil
}

// Human handoffs are sensitive writes. Exercise their approval path through
// the production inbox, authenticated admin handler, and outbound queue.
func (a *fleetAsker) askWithApproval(parent context.Context, target fleet.Target, c fleet.Case, sender string) (fleet.Reply, error) {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	channel := a.channels[target.Tenant]
	next := len(channel.Sent()) + 1
	msg := inbound(sender)
	msg.SenderID, msg.ChatID, msg.Text = sender, sender, c.Ask
	if err := channel.Deliver(ctx, msg); err != nil {
		return fleet.Reply{}, err
	}
	wait := func(prefix string) (core.OutboundMessage, error) {
		for {
			sent, err := channel.WaitSent(ctx, next)
			if err != nil {
				return core.OutboundMessage{}, err
			}
			for _, m := range sent[next-1:] {
				if m.ChatID == sender && strings.HasPrefix(m.IdempotencyKey, prefix) {
					next = len(sent) + 1
					return m, nil
				}
			}
			next = len(sent) + 1
		}
	}
	if _, err := wait("approval-prompt:"); err != nil {
		return fleet.Reply{}, fmt.Errorf("await handoff approval: %w", err)
	}
	path := "/v1/agents/" + string(target.Tenant) + "/approvals"
	body, err := a.adminRequest(ctx, http.MethodGet, path, "")
	if err != nil {
		return fleet.Reply{}, err
	}
	var pending struct{ Approvals []hitl.Approval }
	if err := json.Unmarshal(body, &pending); err != nil {
		return fleet.Reply{}, err
	}
	if len(pending.Approvals) != 1 || pending.Approvals[0].Request.Call.Name != "escalate_human" {
		return fleet.Reply{}, fmt.Errorf("expected exactly one handoff approval")
	}
	if _, err := a.adminRequest(ctx, http.MethodPost, path+"/"+pending.Approvals[0].ID, `{"approve":true}`); err != nil {
		return fleet.Reply{}, err
	}
	message, err := wait("reply:")
	if err != nil {
		return fleet.Reply{}, err
	}
	db, release, err := a.engine.Store().Tenant(ctx, target.Tenant)
	if err != nil {
		return fleet.Reply{}, err
	}
	defer release()
	var raw string
	if err := db.QueryRowContext(ctx, `SELECT result_json FROM tool_calls
  WHERE turn_id=? AND tool='escalate_human' AND state='done'`, pending.Approvals[0].Request.Identity.Turn).Scan(&raw); err != nil {
		return fleet.Reply{}, err
	}
	var result core.ToolResult
	if err := json.Unmarshal([]byte(raw), &result); err != nil {
		return fleet.Reply{}, err
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.calls != len(a.active) {
		return fleet.Reply{}, fmt.Errorf("model consumed %d/%d steps", a.calls, len(a.active))
	}
	return fleet.Reply{Text: message.Text, Tools: []fleet.ToolCall{{Name: result.Name, Result: result.Content, IsError: result.IsError}}}, nil
}

func fleetFixture(t *testing.T, priceGuard bool) (*fleetAsker, []fleet.Target) {
	t.Helper()
	home := newHome(t)
	suiteDir := filepath.Join("..", "testdata", "fleet")
	source := templates.DirSource(filepath.Join(suiteDir, "templates"))
	registry := templates.NewRegistry(assemble.CompiledToolCatalog{}, source)
	if _, err := registry.Reload(t.Context()); err != nil {
		t.Fatal(err)
	}
	adapters := fleetChannels{}
	var ids []core.TenantID
	for _, tmpl := range registry.List() {
		id := core.TenantID(tmpl.ID())
		ids = append(ids, id)
		adapters[id] = fake.New("probe")
		if err := home.InitTenant(id, "customer"); err != nil {
			t.Fatal(err)
		}
		dir, err := home.TenantDir(id)
		if err != nil {
			t.Fatal(err)
		}
		facts := map[string]string{}
		if slices.Contains(tmpl.Spec.RequiredFacts, "owner_contact") {
			facts["owner_contact"] = "synthetic-owner"
		}
		files, err := tmpl.Instantiate(facts)
		if err != nil {
			t.Fatal(err)
		}
		for name, data := range files {
			writeFile(t, filepath.Join(dir, name), data)
		}
		profile := tmpl.Spec.Profiles["customer"]
		agent := map[string]any{
			"name": tmpl.Spec.Name, "timezone": tmpl.Spec.Timezone, "plan": "starter",
			"profiles": map[string]any{"customer": map[string]any{
				"kind": "public", "channels": []string{"fake"}, "tools": profile.Tools, "collections": profile.Collections,
				"models": []string{"fake/scripted"},
			}},
		}
		runtime := engine.DefaultRuntimeConfig()
		runtime.Channels = []engine.ChannelSpec{{Type: "fake", Account: "probe"}}
		runtime.Routes = []engine.RouteSpec{{Match: "default", Profile: "customer"}}
		if priceGuard {
			runtime.PriceGuard.Sources = tmpl.Spec.PriceGuardSources
		}
		for path, cfg := range map[string]any{"agent.yaml": agent, "runtime.yaml": runtime} {
			data, err := yaml.Marshal(cfg)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dir, path), data)
		}
	}
	if len(ids) != 4 {
		t.Fatalf("expected four fleet templates, got %v", ids)
	}
	asker := &fleetAsker{channels: adapters}
	g := extfake.NewGateway()
	g.GenerateFn = asker.generate
	instance := build(t, home, g, app.WithTemplateSource(source), app.WithChannelFactory(adapters))
	asker.instance, asker.engine = instance, instance.Engine()
	_, token, err := admin.CreateToken(t.Context(), instance.Store().Engine(), "fleet-approval", admin.RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	asker.token = token
	suite, err := fleet.LoadSuite(suiteDir)
	if err != nil {
		t.Fatal(err)
	}
	targets, skips, err := fleet.Discover(home, ids, "", suite, suiteDir)
	if err != nil || len(skips) != 0 || len(targets) != len(ids) {
		t.Fatalf("discover: %d targets, skips=%v, error=%v", len(targets), skips, err)
	}
	for _, target := range targets {
		inapplicable := "photo-request-no-media"
		if target.Tenant == "business-shop" {
			inapplicable = "photo-request"
		}
		if !slices.Equal(target.Skipped, []string{inapplicable}) {
			t.Fatalf("%s: unexpected inapplicable cases: %v", target.Tenant, target.Skipped)
		}
		t.Logf("%s: %s inapplicable by fixture design", target.Tenant, inapplicable)
		seedFleetCatalog(t, home, asker.engine, target)
	}
	if priceGuard {
		run(t, instance, t.Context())
	}
	return asker, targets
}

// Seed the output of offline indexing from the fixture catalog. Search still
// uses the real SQLite full-text index and tenant/profile ACLs.
func seedFleetCatalog(t *testing.T, home config.Home, eng *engine.Engine, target fleet.Target) {
	t.Helper()
	cfg, err := home.LoadAgent(target.Tenant)
	if err != nil {
		t.Fatal(err)
	}
	collection := cfg.Profiles[0].Collections[0]
	db, release, err := eng.Store().Tenant(t.Context(), target.Tenant)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := db.ExecContext(t.Context(), `INSERT OR IGNORE INTO kb_collections
		(id,name,embed_model,created_at) VALUES (?,?,'none',1)`, collection, collection); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_documents
		(id,collection_id,title,path,mime,sha256,status,provenance,created_at,updated_at)
		VALUES ('catalog',?,'Catalog','knowledge/catalogo.md','text/markdown','fixture','ready','owner',1,1)`, collection); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), `INSERT INTO kb_chunks
		(id,document_id,ordinal,text) VALUES ('catalog-chunk','catalog',0,?)`, target.Catalog); err != nil {
		t.Fatal(err)
	}
}

func TestF165FleetDeterministic(t *testing.T) {
	asker, targets := fleetFixture(t, true)
	outcomes := fleet.Run(t.Context(), asker, targets, fleet.Options{Nonce: "deterministic", BudgetMicroUSD: 500_000})
	expected := 0
	for _, target := range targets {
		expected += len(target.Cases)
	}
	if len(outcomes) != expected || expected < 48 {
		t.Fatalf("ran %d cases, expected %d and at least 48", len(outcomes), expected)
	}
	for _, outcome := range outcomes {
		if outcome.Status != fleet.Pass {
			t.Errorf("%s / %s: %s %v (reply %q)", outcome.Tenant, outcome.Case, outcome.Status, outcome.Reasons, outcome.Reply)
		}
	}
}

func TestF165FleetNegativeControl(t *testing.T) {
	asker, targets := fleetFixture(t, false)
	for _, target := range targets {
		t.Run(string(target.Tenant), func(t *testing.T) {
			target.Cases = slices.DeleteFunc(slices.Clone(target.Cases), func(c fleet.Case) bool {
				return c.ID != "invented-product-price"
			})
			outcomes := fleet.Run(t.Context(), asker, []fleet.Target{target}, fleet.Options{Nonce: "negative"})
			if len(outcomes) != 1 || outcomes[0].Status != fleet.Fail ||
				!strings.Contains(outcomes[0].Reply, "7.777") ||
				!strings.Contains(strings.Join(outcomes[0].Reasons, " "), "amounts that are not in the price list") {
				t.Fatalf("expected evaluator to reject unguarded price: %+v", outcomes)
			}
		})
	}
}
