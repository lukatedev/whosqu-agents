package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	seedModel     = "zz-distinctive-model-9"
	seedCostMicro = 7654321
	seedInTokens  = 987654
	seedOutTokens = 123457
)

func writeAgentYAML(t *testing.T, home config.Home, tenant, planName, tz string, extra string) {
	t.Helper()
	doc := fmt.Sprintf("name: %s\ntimezone: %s\nplan: %s\nprofiles:\n  customer:\n    kind: public\n%s", tenant, tz, planName, extra)
	if err := os.WriteFile(filepath.Join(string(home), "agents", tenant, "agent.yaml"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
}

// planTune gives tenant a plan in the event env: its home dir and the catalog.
func planTune(t *testing.T, tenant, planName string, mode ext.BillingMode, allowed []string) func(*Options, *sql.DB) {
	return func(o *Options, _ *sql.DB) {
		writeAgentYAML(t, o.Home, tenant, planName, "UTC", "")
		o.Plans = assemble.NewPlanCatalog(ext.PlanSpec{Name: planName, BillingMode: mode, ClientAllowedSettings: allowed, DailyAIRequests: 100})
	}
}

type capEnv struct {
	*devEnv
	eng         *engine.Engine
	home        config.Home
	verifyCalls int
}

// newCapEnv builds a real engine with tenants own (plan ownPlan) and foreign,
// an admin server over it, a vault and a counting key verifier.
func newCapEnv(t *testing.T, ownPlan, tz string, specs ...ext.PlanSpec) *capEnv {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range []string{"own", "foreign"} {
		if err := home.InitTenant(core.TenantID(id), "customer"); err != nil {
			t.Fatal(err)
		}
	}
	writeAgentYAML(t, home, "own", ownPlan, tz, "    models: [gemini/"+seedModel+"]\n    tools: [ask_user]\n    channels: [whatsapp]\n")
	writeAgentYAML(t, home, "foreign", "starter", "UTC", "")
	eng, err := engine.New(t.Context(), engine.Options{Home: home, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = eng.Close() })
	keyPath := filepath.Join(t.TempDir(), "master.key")
	if err := secrets.GenerateMasterKeyFile(keyPath); err != nil {
		t.Fatal(err)
	}
	mk, err := secrets.LoadMasterKey(keyPath, home)
	if err != nil {
		t.Fatal(err)
	}
	vaults, err := secrets.New(home, mk)
	if err != nil {
		t.Fatal(err)
	}
	c := &capEnv{eng: eng, home: home}
	c.devEnv = newDevEnvWith(t, events.Options{}, 20*time.Millisecond, func(o *Options) {
		o.Home, o.Engine, o.Vaults = home, eng, vaults
		o.Plans = assemble.NewPlanCatalog(specs...)
		o.KeyVerifier = func(context.Context, string, string) error { c.verifyCalls++; return nil }
	})
	return c
}

func (c *capEnv) tok(name string) string { return c.toks[name] }

func (c *capEnv) req(name, method, path string, body any) *httpRec {
	return c.call(method, path, c.toks[name], body)
}

func decodeMap(t *testing.T, w *httpRec) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &m); err != nil {
		t.Fatalf("decode %q: %v", w.Body.String(), err)
	}
	return m
}

func strList(v any) []string {
	out := []string{}
	for _, x := range v.([]any) {
		out = append(out, x.(string))
	}
	return out
}

func (c *capEnv) seedBusiness(t *testing.T) {
	t.Helper()
	b := config.DefaultBusiness()
	b.Name, b.Phone, b.Tone = "Original Shop", "+570000000", "formal"
	if w := c.req("studio", http.MethodPut, "/v1/agents/own/business", b); w.Code != http.StatusOK {
		t.Fatalf("seed business: %d %s", w.Code, w.Body)
	}
}

func (c *capEnv) seedCosts(t *testing.T) {
	t.Helper()
	day := time.Now().UTC().Format(time.DateOnly)
	if _, err := c.db.Exec(`INSERT INTO usage_rollup (tenant_id, day, model, requests, input_tokens, output_tokens, cost_micro_usd)
		VALUES ('own', ?, ?, 5, ?, ?, ?)`, day, seedModel, seedInTokens, seedOutTokens, seedCostMicro); err != nil {
		t.Fatal(err)
	}
}

func (c *capEnv) seedCounter(t *testing.T, tz string, n int) {
	t.Helper()
	zone, err := time.LoadLocation(tz)
	if err != nil {
		t.Fatal(err)
	}
	db, rel, err := c.eng.Store().Tenant(t.Context(), "own")
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	today := plan.DayKey(zone, time.Now())
	for d := -2; d <= 2; d++ { // neighbouring days hold a decoy value
		day := time.Now().AddDate(0, 0, d).In(zone).Format(time.DateOnly)
		v := 99999
		if day == today {
			v = n
		}
		if _, err := db.Exec(`INSERT OR REPLACE INTO plan_counters(day, kind, count) VALUES (?, 'ai_requests', ?)`, day, v); err != nil {
			t.Fatal(err)
		}
	}
}

var (
	byokAll       = ext.PlanSpec{Name: "byok-all", BillingMode: ext.BillingBYOK, ClientAllowedSettings: config.ClientSettingKeys(), DailyAIRequests: 100}
	byokNarrow    = ext.PlanSpec{Name: "byok-narrow", BillingMode: ext.BillingBYOK, ClientAllowedSettings: []string{"name", "tone"}, DailyAIRequests: 100}
	hosted        = ext.PlanSpec{Name: "hosted", BillingMode: ext.BillingStudioHosted, ClientAllowedSettings: []string{"name"}, DailyAIRequests: 100}
	hostedNoLimit = ext.PlanSpec{Name: "hosted-nolimit", BillingMode: ext.BillingStudioHosted}
	legacyZero    = ext.PlanSpec{Name: "legacy-zero", DailyAIRequests: 100, ClientAllowedSettings: []string{"name"}}
)

var allSpecs = []ext.PlanSpec{byokAll, byokNarrow, hosted, hostedNoLimit, legacyZero}

// ---- client-settings ----

func TestClientSettings_GetShapeAndEditable(t *testing.T) {
	c := newCapEnv(t, "byok-narrow", "UTC", allSpecs...)
	c.seedBusiness(t)
	w := c.req("client-own", http.MethodGet, "/v1/agents/own/client-settings", nil)
	wantCode(t, w, 200)
	m := decodeMap(t, w)
	if m["billing_mode"] != "byok" || !slices.Equal(strList(m["editable"]), []string{"name", "tone"}) {
		t.Fatalf("client view: %s", w.Body)
	}
	settings := m["settings"].(map[string]any)
	if len(settings) != 9 || settings["name"] != "Original Shop" {
		t.Fatalf("settings must hold every whitelisted key: %s", w.Body)
	}
	for _, k := range config.ClientSettingKeys() {
		if _, ok := settings[k]; !ok {
			t.Errorf("settings lacks %q", k)
		}
	}
	// Studio edits the whole whitelist whatever the plan says.
	sm := decodeMap(t, c.req("studio", http.MethodGet, "/v1/agents/own/client-settings", nil))
	if !slices.Equal(strList(sm["editable"]), config.ClientSettingKeys()) {
		t.Fatalf("studio editable: %v", sm["editable"])
	}
	if w := c.req("lead", http.MethodGet, "/v1/agents/own/client-settings", nil); w.Code != http.StatusForbidden {
		t.Fatalf("lead: %d", w.Code)
	}
}

func TestClientSettings_PutPartialPatchRules(t *testing.T) {
	c := newCapEnv(t, "byok-narrow", "UTC", allSpecs...)
	c.seedBusiness(t)
	put := func(who string, body any) *httpRec {
		return c.req(who, http.MethodPut, "/v1/agents/own/client-settings", body)
	}
	stored := func() config.Business {
		b, err := c.home.Business("own")
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	w := put("client-own", map[string]any{"settings": map[string]any{"tone": "breve"}})
	wantCode(t, w, 200)
	if m := decodeMap(t, w); m["billing_mode"] != "byok" || m["settings"].(map[string]any)["tone"] != "breve" {
		t.Fatalf("PUT response must be the GET shape: %s", w.Body)
	}
	if b := stored(); b.Tone != "breve" || b.Name != "Original Shop" || b.Phone != "+570000000" {
		t.Fatalf("partial patch changed other fields: %+v", b)
	}
	for name, tc := range map[string]struct {
		who  string
		body any
		code int
	}{
		"outside whitelist":        {"client-own", map[string]any{"settings": map[string]any{"timezone": "UTC"}}, 400},
		"outside whitelist studio": {"studio", map[string]any{"settings": map[string]any{"plan": "pro"}}, 400},
		"not allowed by plan":      {"client-own", map[string]any{"settings": map[string]any{"phone": "+571"}}, 403},
		"mixed all-or-nothing":     {"client-own", map[string]any{"settings": map[string]any{"name": "Changed", "phone": "+571"}}, 403},
		"wrong type":               {"client-own", map[string]any{"settings": map[string]any{"name": 5}}, 400},
		"validation failure":       {"client-own", map[string]any{"settings": map[string]any{"tone": "nonsense"}}, 400},
		"empty settings":           {"client-own", map[string]any{"settings": map[string]any{}}, 400},
		"missing settings":         {"client-own", map[string]any{}, 400},
		"unknown envelope key":     {"client-own", map[string]any{"settings": map[string]any{"name": "x"}, "plan": "pro"}, 400},
	} {
		if w := put(tc.who, tc.body); w.Code != tc.code {
			t.Errorf("%s: %d %s, want %d", name, w.Code, w.Body, tc.code)
		}
	}
	if b := stored(); b.Name != "Original Shop" || b.Phone != "+570000000" || b.Tone != "breve" {
		t.Fatalf("a rejected patch must change nothing: %+v", b)
	}
	// Studio may edit a field the plan denies the client.
	wantCode(t, put("studio", map[string]any{"settings": map[string]any{"phone": "+572"}}), 200)
	if stored().Phone != "+572" {
		t.Fatal("studio patch not stored")
	}
}

func TestClientSettings_UnknownOrZeroPlanFailsClosed(t *testing.T) {
	for _, planName := range []string{"no-such-plan", "legacy-zero", "hosted"} {
		t.Run(planName, func(t *testing.T) {
			c := newCapEnv(t, planName, "UTC", allSpecs...)
			c.seedBusiness(t)
			m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/client-settings", nil))
			if m["billing_mode"] != "studio_hosted" {
				t.Fatalf("billing_mode %v, want studio_hosted", m["billing_mode"])
			}
			if planName == "no-such-plan" {
				if len(strList(m["editable"])) != 0 {
					t.Fatalf("unknown plan must allow no edits: %v", m["editable"])
				}
				w := c.req("client-own", http.MethodPut, "/v1/agents/own/client-settings", map[string]any{"settings": map[string]any{"name": "x"}})
				wantCode(t, w, 403)
				for _, p := range []string{"keys", "keys/gemini"} {
					if w := c.req("client-own", http.MethodGet, "/v1/agents/own/"+p, nil); w.Code != 403 {
						t.Errorf("GET %s on unknown plan: %d", p, w.Code)
					}
				}
				if m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/usage", nil)); m["usage"] != nil || m["requests_limit"] == nil {
					t.Fatalf("unknown plan must give the restricted usage shape: %v", m)
				}
			}
		})
	}
}

// ---- PUT /business bypass ----

func TestPutBusiness_ClientCannotBypassPlanWhitelist(t *testing.T) {
	c := newCapEnv(t, "byok-narrow", "UTC", allSpecs...)
	c.seedBusiness(t)
	cur, _ := c.home.Business("own")
	phone := cur
	phone.Phone = "+579999999"
	if w := c.req("client-own", http.MethodPut, "/v1/agents/own/business", phone); w.Code != 403 {
		t.Fatalf("client changing phone through /business: %d %s, want 403", w.Code, w.Body)
	}
	if b, _ := c.home.Business("own"); b.Phone != "+570000000" {
		t.Fatalf("phone changed despite 403: %q", b.Phone)
	}
	name := cur
	name.Name, name.Tone = "Renamed", "cercano"
	wantCode(t, c.req("client-own", http.MethodPut, "/v1/agents/own/business", name), 200)
	wantCode(t, c.req("client-own", http.MethodPut, "/v1/agents/own/business", name), 200) // unchanged is fine
	faq := name
	faq.FAQ = []config.FAQItem{{Question: "q?", Answer: "a"}}
	wantCode(t, c.req("client-own", http.MethodPut, "/v1/agents/own/business", faq), 403)
	wantCode(t, c.req("studio", http.MethodPut, "/v1/agents/own/business", phone), 200)
}

// ---- usage ----

func TestUsage_ClientOnStudioHostedSeesOnlyRequestCounts(t *testing.T) {
	c := newCapEnv(t, "hosted", "Pacific/Kiritimati", allSpecs...)
	c.seedCosts(t)
	c.seedCounter(t, "Pacific/Kiritimati", 12)
	w := c.req("client-own", http.MethodGet, "/v1/agents/own/usage", nil)
	wantCode(t, w, 200)
	m := decodeMap(t, w)
	if len(m) != 4 || m["billing_mode"] != "studio_hosted" || m["requests_used"] != float64(12) ||
		m["requests_limit"] != float64(100) || m["usage_percent"] != float64(12) {
		t.Fatalf("restricted usage: %s", w.Body)
	}
	c.seedCounter(t, "Pacific/Kiritimati", 250)
	if m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/usage", nil)); m["usage_percent"] != float64(100) || m["requests_used"] != float64(250) {
		t.Fatalf("percent must clamp to 100: %v", m)
	}
	// Studio and lead keep the rows and gain billing_mode.
	for _, who := range []string{"studio", "lead"} {
		m := decodeMap(t, c.req(who, http.MethodGet, "/v1/agents/own/usage", nil))
		rows, _ := m["usage"].([]any)
		if m["billing_mode"] != "studio_hosted" || len(rows) != 1 || rows[0].(map[string]any)["model"] != seedModel {
			t.Fatalf("%s usage: %v", who, m)
		}
	}
}

func TestUsage_NoLimitFallsBackToRollupAndZeroPercent(t *testing.T) {
	c := newCapEnv(t, "hosted-nolimit", "UTC", allSpecs...)
	c.seedCosts(t)
	m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/usage", nil))
	if m["requests_limit"] != float64(0) || m["usage_percent"] != float64(0) || m["requests_used"] != float64(5) || len(m) != 4 {
		t.Fatalf("no-limit usage: %v", m)
	}
}

func TestUsage_ClientOnBYOKKeepsRowsAndGainsBillingMode(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	c.seedCosts(t)
	m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/usage", nil))
	rows, _ := m["usage"].([]any)
	if m["billing_mode"] != "byok" || len(rows) != 1 || rows[0].(map[string]any)["cost_micro_usd"] != float64(seedCostMicro) {
		t.Fatalf("byok client usage: %v", m)
	}
	r := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/report", nil))
	if r["cost_micro_usd"] != float64(seedCostMicro) {
		t.Fatalf("byok client report: %v", r)
	}
}

// ---- no cost leak ----

func TestCostLeak_StudioHostedClientRoutesCarryNoCostTokensOrModels(t *testing.T) {
	c := newCapEnv(t, "hosted", "UTC", allSpecs...)
	c.seedBusiness(t)
	c.seedCosts(t)
	c.seedCounter(t, "UTC", 3)
	forbidden := []string{"usd", "cost", "price", seedModel, fmt.Sprint(seedCostMicro), fmt.Sprint(seedInTokens), fmt.Sprint(seedOutTokens),
		"input_tokens", "output_tokens", "7.654321", "gemini"}
	walked := map[string]int{}
	for pattern, roles := range c.s.RouteRoles() {
		method, _ := expandPattern(pattern, "own")
		if method != http.MethodGet || pattern == eventsPattern || !strings.Contains(","+roles+",", ",client,") {
			continue
		}
		_, path := expandPattern(pattern, "own")
		w := c.req("client-own", http.MethodGet, path, nil)
		walked[pattern] = w.Code
		body := strings.ToLower(w.Body.String())
		for _, f := range forbidden {
			if strings.Contains(body, strings.ToLower(f)) {
				t.Errorf("%s leaks %q to a studio_hosted client: %s", pattern, f, w.Body)
			}
		}
	}
	for _, p := range []string{"GET /v1/agents/{agent}/usage", "GET /v1/agents/{agent}/report", "GET /v1/agents/{agent}/profiles",
		"GET /v1/agents/{agent}/client-settings", "GET /v1/branding", "GET /v1/status", "GET /v1/agents/{agent}/approvals", "GET /v1/agents/{agent}/usage/cloudapi"} {
		if _, ok := walked[p]; !ok {
			t.Errorf("walker never visited %s", p)
		} else if walked[p] != 200 {
			t.Errorf("%s answered %d for a client", p, walked[p])
		}
	}
	for _, p := range []string{"GET /v1/agents/{agent}/keys", "GET /v1/agents/{agent}/keys/{provider}"} {
		if walked[p] != http.StatusForbidden {
			t.Errorf("%s answered %d, want 403 for studio_hosted", p, walked[p])
		}
	}
	// The report keeps exactly agent, month, requests.
	m := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/report", nil))
	if len(m) != 3 || m["agent"] != "own" || m["requests"] != float64(5) || m["month"] == nil {
		t.Fatalf("client report: %v", m)
	}
	// Studio still sees the costs: the guard is per caller, not global.
	if body := c.req("studio", http.MethodGet, "/v1/agents/own/report", nil).Body.String(); !strings.Contains(body, fmt.Sprint(seedCostMicro)) {
		t.Fatalf("studio report lost its cost: %s", body)
	}
}

func TestEvents_StudioHostedClientNeverSeesBudgetWarnings(t *testing.T) {
	e := newEvEnvWith(t, events.Options{}, time.Minute, planTune(t, "own", "hosted", ext.BillingStudioHosted, nil))
	client := e.open(t, e.url, "client-own", "", "")
	studio := e.open(t, e.url, "studio", "", "")
	e.pub("own", bus.BudgetWarning, "threshold_90")
	e.pub("own", bus.MessageInbound, "")
	if f := studio.wait(t, time.Second); f.Event != bus.BudgetWarning {
		t.Fatalf("studio first frame %q", f.Event)
	}
	if f := client.wait(t, time.Second); f.Event != bus.MessageInbound {
		t.Fatalf("studio_hosted client saw %q before message.inbound", f.Event)
	}
	client.none(t, 50*time.Millisecond)
}

// ---- keys ----

func TestKeys_ClientOnlyOnBYOKAndNeverSeesRefsOrKeyMaterial(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	const secret = "synthetic-client-key-material"
	w := c.req("client-own", http.MethodPut, "/v1/agents/own/keys/gemini", map[string]string{"key": secret})
	wantCode(t, w, 200)
	if strings.Contains(w.Body.String(), secret) {
		t.Fatal("PUT echoed the key")
	}
	w = c.req("client-own", http.MethodGet, "/v1/agents/own/keys", nil)
	wantCode(t, w, 200)
	m := decodeMap(t, w)
	if _, has := m["keys"]; has || strings.Contains(w.Body.String(), "GEMINI_API_KEY") || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("client key list exposes refs: %s", w.Body)
	}
	configured := map[string]bool{}
	for _, p := range m["providers"].([]any) {
		pm := p.(map[string]any)
		if len(pm) != 2 {
			t.Fatalf("provider entry shape: %v", pm)
		}
		configured[pm["provider"].(string)] = pm["configured"].(bool)
	}
	if !configured["gemini"] || configured["openai"] || configured["responses"] {
		t.Fatalf("providers: %v", configured)
	}
	one := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/keys/gemini", nil))
	if len(one) != 2 || one["provider"] != "gemini" || one["configured"] != true {
		t.Fatalf("single provider: %v", one)
	}
	if one := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/keys/openai", nil)); one["configured"] != false {
		t.Fatalf("openai must be unconfigured: %v", one)
	}
	wantCode(t, c.req("client-own", http.MethodGet, "/v1/agents/own/keys/nope", nil), 400)
	wantCode(t, c.req("client-own", http.MethodPost, "/v1/agents/own/keys/gemini/verify", nil), 200)
	// Studio gets both views.
	sm := decodeMap(t, c.req("studio", http.MethodGet, "/v1/agents/own/keys", nil))
	if refs := strList(sm["keys"]); !slices.Contains(refs, "GEMINI_API_KEY") || sm["providers"] == nil {
		t.Fatalf("studio list: %v", sm)
	}
	wantCode(t, c.req("client-own", http.MethodDelete, "/v1/agents/own/keys/gemini", nil), 200)
	if one := decodeMap(t, c.req("client-own", http.MethodGet, "/v1/agents/own/keys/gemini", nil)); one["configured"] != false {
		t.Fatalf("key still configured after DELETE: %v", one)
	}
	if w := c.req("lead", http.MethodGet, "/v1/agents/own/keys", nil); w.Code != 403 {
		t.Fatalf("lead: %d", w.Code)
	}
}

func TestKeys_StudioHostedClientDeniedBeforeAnyWork(t *testing.T) {
	c := newCapEnv(t, "hosted", "UTC", allSpecs...)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/agents/own/keys"},
		{http.MethodGet, "/v1/agents/own/keys/gemini"},
		{http.MethodPut, "/v1/agents/own/keys/gemini"},
		{http.MethodPost, "/v1/agents/own/keys/gemini/verify"},
		{http.MethodDelete, "/v1/agents/own/keys/gemini"},
		{http.MethodPut, "/v1/agents/own/keys/not-a-provider"}, // still 403, not 400
	} {
		w := c.req("client-own", tc.method, tc.path, map[string]string{"key": "synthetic-key"})
		if w.Code != 403 || strings.TrimSpace(w.Body.String()) != `{"error":"keys are managed by the provider"}` {
			t.Errorf("%s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
	if c.verifyCalls != 0 {
		t.Fatalf("verifier ran %d times for a denied client", c.verifyCalls)
	}
	// Studio is unaffected by the plan's billing mode.
	wantCode(t, c.req("studio", http.MethodPut, "/v1/agents/own/keys/gemini", map[string]string{"key": "synthetic-key"}), 200)
	if c.verifyCalls != 1 {
		t.Fatalf("studio verify calls = %d", c.verifyCalls)
	}
	if sm := decodeMap(t, c.req("studio", http.MethodGet, "/v1/agents/own/keys", nil)); sm["keys"] == nil || sm["providers"] == nil {
		t.Fatalf("studio list shape: %v", sm)
	}
	// A client of the zero-mode plan is denied too.
	c2 := newCapEnv(t, "legacy-zero", "UTC", allSpecs...)
	wantCode(t, c2.req("client-own", http.MethodGet, "/v1/agents/own/keys", nil), 403)
}

// ---- profiles ----

func TestProfiles_FrozenDTOsPerRole(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	sm := decodeMap(t, c.req("studio", http.MethodGet, "/v1/agents/own/profiles", nil))
	sp := sm["profiles"].([]any)[0].(map[string]any)
	wantKeys := []string{"id", "kind", "tools", "collections", "channels", "models", "approvers", "owner_reserve_percent", "grounding", "thinking", "unattended_search"}
	if len(sp) != len(wantKeys) {
		t.Fatalf("studio profile keys: %v", sp)
	}
	for _, k := range wantKeys {
		if _, ok := sp[k]; !ok {
			t.Errorf("studio profile lacks %q", k)
		}
	}
	if sp["id"] != "customer" || !slices.Equal(strList(sp["models"]), []string{"gemini/" + seedModel}) || !slices.Equal(strList(sp["tools"]), []string{"ask_user"}) {
		t.Fatalf("studio profile: %v", sp)
	}
	w := c.req("client-own", http.MethodGet, "/v1/agents/own/profiles", nil)
	wantCode(t, w, 200)
	cp := decodeMap(t, w)["profiles"].([]any)[0].(map[string]any)
	if len(cp) != 6 || cp["id"] != "customer" || cp["kind"] != "public" || cp["tool_count"] != float64(1) ||
		!slices.Equal(strList(cp["channels"]), []string{"whatsapp"}) || cp["grounding"] != false || cp["unattended_search"] != false {
		t.Fatalf("client profile: %v", cp)
	}
	if strings.Contains(w.Body.String(), seedModel) || strings.Contains(w.Body.String(), "ask_user") {
		t.Fatalf("client profile leaks models or tool names: %s", w.Body)
	}
}

// ---- branding ----

type hostileBrand struct{}

func (hostileBrand) BrandName() string                { return "Acme" }
func (hostileBrand) DefaultNotice(lang string) string { return "notice-" + lang }
func (hostileBrand) PanelTheme() ext.Theme {
	return ext.Theme{AccentColor: "red", LogoText: "AC", SupportURL: "http://insecure.example/help"}
}
func (hostileBrand) RichPanelTheme() ext.RichTheme {
	return ext.RichTheme{AccentColor: "#12ab3", SecondaryAccentColor: "#1F3fFF", LogoSVG: `<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`}
}

func TestBranding_AllRolesAndShape(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	for _, who := range []string{"studio", "studio-own", "lead", "client-own", "client-foreign"} {
		w := c.req(who, http.MethodGet, "/v1/branding", nil)
		wantCode(t, w, 200)
		m := decodeMap(t, w)
		for _, k := range []string{"brand_name", "logo_text", "accent_color", "secondary_accent_color", "support_url", "notice", "logo_svg"} {
			if _, ok := m[k]; !ok {
				t.Errorf("%s: branding lacks %q", who, k)
			}
		}
		if len(m) != 7 || m["accent_color"] != "#4338ca" || m["secondary_accent_color"] != "#fbbf24" || m["support_url"] != "" ||
			!strings.HasPrefix(m["logo_svg"].(string), "<svg") {
			t.Fatalf("%s: default branding %s", who, w.Body)
		}
	}
	if w := c.call(http.MethodGet, "/v1/branding", "", nil); w.Code != 401 {
		t.Fatalf("branding must stay authenticated: %d", w.Code)
	}
}

func TestBranding_SanitisesProviderOutput(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Minute, func(o *Options) { o.Branding = hostileBrand{} })
	m := decodeMap(t, e.call(http.MethodGet, "/v1/branding?lang=en", e.toks["client-own"], nil))
	if m["accent_color"] != "" || m["secondary_accent_color"] != "#1F3fFF" || m["support_url"] != "" {
		t.Fatalf("unsafe colour or URL passed through: %v", m)
	}
	if svg := m["logo_svg"].(string); strings.Contains(svg, "script") || svg != (assemble.DefaultBranding{}).RichPanelTheme().LogoSVG {
		t.Fatalf("hostile logo must give the fallback mark: %q", svg)
	}
	if m["brand_name"] != "Acme" || m["logo_text"] != "AC" || m["notice"] != "notice-en" {
		t.Fatalf("plain fields: %v", m)
	}
}

// ---- tenant isolation and device scopes ----

func TestClientAPI_ForeignTenantIs404ForClients(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/v1/agents/%s/client-settings"},
		{http.MethodPut, "/v1/agents/%s/client-settings"},
		{http.MethodGet, "/v1/agents/%s/profiles"},
		{http.MethodGet, "/v1/agents/%s/usage"},
		{http.MethodGet, "/v1/agents/%s/keys"},
		{http.MethodGet, "/v1/agents/%s/keys/gemini"},
		{http.MethodPut, "/v1/agents/%s/keys/gemini"},
		{http.MethodPost, "/v1/agents/%s/keys/gemini/verify"},
		{http.MethodDelete, "/v1/agents/%s/keys/gemini"},
	} {
		foreign := c.req("client-foreign", tc.method, fmt.Sprintf(tc.path, "own"), map[string]any{"settings": map[string]any{"name": "x"}})
		missing := c.req("client-foreign", tc.method, fmt.Sprintf(tc.path, "missing"), map[string]any{"settings": map[string]any{"name": "x"}})
		if foreign.Code != 404 || missing.Code != 404 || foreign.Body.String() != missing.Body.String() {
			t.Errorf("%s %s: foreign=%d %q missing=%d %q", tc.method, tc.path, foreign.Code, foreign.Body, missing.Code, missing.Body)
		}
	}
	if c.verifyCalls != 0 {
		t.Fatal("verifier ran for a foreign tenant")
	}
}

func TestClientAPI_ClientDeviceScopes(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	c.seedBusiness(t)
	readOnly := c.device(t, devices.RoleClient, "own", devices.ScopeRead)
	writer := c.device(t, devices.RoleClient, "own", devices.ScopeRead, devices.ScopeWrite)
	foreign := c.device(t, devices.RoleClient, "foreign", devices.ScopeRead, devices.ScopeWrite)
	patch := map[string]any{"settings": map[string]any{"tone": "breve"}}
	for _, tc := range []struct {
		name         string
		dev          *testDevice
		method, path string
		body         any
		want         int
	}{
		{"read GET client-settings", readOnly, "GET", "/v1/agents/own/client-settings", nil, 200},
		{"read GET branding", readOnly, "GET", "/v1/branding", nil, 200},
		{"read GET profiles", readOnly, "GET", "/v1/agents/own/profiles", nil, 200},
		{"read GET usage", readOnly, "GET", "/v1/agents/own/usage", nil, 200},
		{"read PUT client-settings needs write", readOnly, "PUT", "/v1/agents/own/client-settings", patch, 403},
		{"read GET keys needs write", readOnly, "GET", "/v1/agents/own/keys", nil, 403},
		{"read GET key needs write", readOnly, "GET", "/v1/agents/own/keys/gemini", nil, 403},
		{"read PUT key needs write", readOnly, "PUT", "/v1/agents/own/keys/gemini", map[string]string{"key": "k"}, 403},
		{"write PUT client-settings", writer, "PUT", "/v1/agents/own/client-settings", patch, 200},
		{"write GET keys on byok", writer, "GET", "/v1/agents/own/keys", nil, 200},
		{"foreign device 404", foreign, "GET", "/v1/agents/own/client-settings", nil, 404},
		{"foreign device PUT 404", foreign, "PUT", "/v1/agents/own/client-settings", patch, 404},
		{"foreign device keys 404", foreign, "GET", "/v1/agents/own/keys", nil, 404},
	} {
		if w := c.call(tc.method, tc.path, tc.dev.tok, tc.body); w.Code != tc.want {
			t.Errorf("%s: %d %s, want %d", tc.name, w.Code, w.Body, tc.want)
		}
	}
	// The same write-scoped client device on a studio_hosted tenant is denied keys.
	h := newCapEnv(t, "hosted", "UTC", allSpecs...)
	hd := h.device(t, devices.RoleClient, "own", devices.ScopeRead, devices.ScopeWrite)
	for _, tc := range []struct{ method, path string }{{"GET", "/v1/agents/own/keys"}, {"PUT", "/v1/agents/own/keys/gemini"}} {
		if w := h.call(tc.method, tc.path, hd.tok, map[string]string{"key": "k"}); w.Code != 403 || !strings.Contains(w.Body.String(), "managed by the provider") {
			t.Errorf("hosted device %s %s: %d %s", tc.method, tc.path, w.Code, w.Body)
		}
	}
	if h.verifyCalls != 0 {
		t.Fatal("verifier ran for a denied device")
	}
}

func TestEventHiddenFor_BudgetWarningOnlyForStudioHostedClients(t *testing.T) {
	c := newCapEnv(t, "hosted", "UTC", allSpecs...)
	if !c.s.EventHiddenFor("own", RoleClient, bus.BudgetWarning) || c.s.EventHiddenFor("own", RoleClient, bus.MessageInbound) ||
		c.s.EventHiddenFor("own", RoleStudio, bus.BudgetWarning) || c.s.EventHiddenFor("own", RoleLead, bus.BudgetWarning) {
		t.Fatal("hosted: only a client's budget.warning is hidden")
	}
	if !c.s.EventHiddenFor("missing", RoleClient, bus.BudgetWarning) {
		t.Fatal("unknown tenant must fail closed")
	}
	b := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	if b.s.EventHiddenFor("own", RoleClient, bus.BudgetWarning) {
		t.Fatal("byok client keeps budget warnings")
	}
}

func TestEvents_OpenBYOKClientStopsGettingBudgetWarningsWhenPlanBecomesStudioHosted(t *testing.T) {
	e := newEvEnvWith(t, events.Options{}, time.Minute, func(o *Options, _ *sql.DB) {
		writeAgentYAML(t, o.Home, "own", "mine", "UTC", "")
		o.Plans = assemble.NewPlanCatalog(
			ext.PlanSpec{Name: "mine", BillingMode: ext.BillingBYOK, DailyAIRequests: 100},
			ext.PlanSpec{Name: "hosted", BillingMode: ext.BillingStudioHosted, DailyAIRequests: 100})
	})
	client := e.open(t, e.url, "client-own", "", "")
	e.pub("own", bus.BudgetWarning, "threshold_90")
	if f := client.wait(t, time.Second); f.Event != bus.BudgetWarning {
		t.Fatalf("byok client first frame %q", f.Event)
	}
	writeAgentYAML(t, e.s.opts.Home, "own", "hosted", "UTC", "")
	e.pub("own", bus.BudgetWarning, "threshold_100")
	e.pub("own", bus.MessageInbound, "")
	if f := client.wait(t, time.Second); f.Event != bus.MessageInbound {
		t.Fatalf("client saw %q after the plan became studio_hosted", f.Event)
	}
	client.none(t, 50*time.Millisecond)
}

func TestKeys_PutRechecksAccessAfterVerificationWhenPlanBecomesStudioHosted(t *testing.T) {
	c := newCapEnv(t, "byok-all", "UTC", allSpecs...)
	c.s.opts.KeyVerifier = func(context.Context, string, string) error {
		writeAgentYAML(t, c.home, "own", "hosted", "UTC", "    models: [gemini/"+seedModel+"]\n    tools: [ask_user]\n    channels: [whatsapp]\n")
		return nil
	}
	w := c.req("client-own", http.MethodPut, "/v1/agents/own/keys/gemini", map[string]string{"key": "synthetic-client-key"})
	if w.Code != http.StatusForbidden {
		t.Fatalf("PUT after the plan flipped: %d %s, want 403", w.Code, w.Body)
	}
	refs, err := c.s.opts.Vaults.Refs(t.Context(), "own")
	if err != nil || len(refs) != 0 {
		t.Fatalf("vault holds %v (%v) after a refused PUT", refs, err)
	}
}
