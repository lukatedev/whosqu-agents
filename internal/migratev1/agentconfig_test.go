package migratev1

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"filippo.io/age"
	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Synthetic only: no real tenant data or key material appears in these tests.
const syntheticKey = "synthetic-test-key-value-0123456789"

func fullLegacyYAML(t *testing.T) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", "legacy-agent-full.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func hasPrefixIn(list []string, sub string) bool {
	return slices.ContainsFunc(list, func(s string) bool { return strings.Contains(s, sub) })
}

// The full fixture must set every top-level key of the legacy schema, so a new field in
// legacyAgent cannot go untested.
func TestLegacyFixtureCoversEveryLegacyField(t *testing.T) {
	var top map[string]any
	if err := yaml.Unmarshal(fullLegacyYAML(t), &top); err != nil {
		t.Fatal(err)
	}
	typ := reflect.TypeOf(legacyAgent{})
	for i := 0; i < typ.NumField(); i++ {
		key := strings.Split(typ.Field(i).Tag.Get("yaml"), ",")[0]
		if _, ok := top[key]; !ok {
			t.Errorf("fixture does not set legacy field %q", key)
		}
	}
}

func TestConvertAgentConfig_MapsEveryField(t *testing.T) {
	res, err := convertAgentConfig("shop", fullLegacyYAML(t), []string{"gemini"})
	if err != nil {
		t.Fatal(err)
	}
	a, err := config.ParseAgent("shop", res.agentYAML)
	if err != nil {
		t.Fatal(err)
	}
	if a.Tenant.Name != "Synthetic Shop" || a.Tenant.Timezone != "America/Bogota" || a.Tenant.Plan != "starter" || !a.Tenant.Lead {
		t.Fatalf("tenant: %+v", a.Tenant)
	}
	byID := map[core.ProfileID]core.Profile{}
	for _, p := range a.Profiles {
		byID[p.ID] = p
	}
	cust, own := byID["customer"], byID["owner"]
	if cust.Kind != core.ProfilePublic || own.Kind != core.ProfileOwner {
		t.Fatalf("kinds: %s %s", cust.Kind, own.Kind)
	}
	if !slices.Equal(cust.Channels, []string{wabridge.Kind}) || !cust.Grounding || cust.Thinking != "low" {
		t.Fatalf("customer profile: %+v", cust)
	}
	if !own.UnattendedSearch || own.Thinking != "high" || !slices.Equal(own.Tools, []string{"memory_search"}) {
		t.Fatalf("owner profile: %+v", own)
	}

	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.Paused {
		t.Error("paused lost")
	}
	if len(rt.Channels) != 1 || rt.Channels[0].Type != wabridge.Kind || rt.Channels[0].Account != "main" || rt.Channels[0].Options["label"] != "synthetic" {
		t.Errorf("channels: %+v", rt.Channels)
	}
	if len(rt.Routes) != 2 || rt.Routes[1].Channel != wabridge.Kind || rt.Routes[1].Match != "sender" || rt.Routes[1].Profile != "owner" {
		t.Errorf("routes: %+v", rt.Routes)
	}
	if len(rt.Owners) != 1 || rt.Owners[0].ID != "573000000000" || len(rt.Approvers) != 1 || rt.Approvers[0].ID != "573000000001" {
		t.Errorf("contacts: %+v %+v", rt.Owners, rt.Approvers)
	}
	if rt.Alerts == nil || len(rt.Alerts.Destinations) != 1 || rt.Alerts.Destinations[0].Channel != wabridge.Kind {
		t.Errorf("alerts: %+v", rt.Alerts)
	}
	b := rt.Budget
	if b.DailyTokens != 500000 || b.MonthlyTokens != 0 || b.DailyUSD != 2.5 || b.MonthlyUSD != 30 || b.WarnPercent != 70 {
		t.Errorf("budget: %+v", b)
	}
	if rt.Rates.PerMinute != 12 || rt.Rates.Burst != 6 {
		t.Errorf("rates: %+v", rt.Rates)
	}
	m := rt.Memory
	if m.AuditDays != 30 || m.MaxModelCalls != 5 || m.MaxContextTokens != 16000 || m.MaxOutputTokens != 800 ||
		m.IdleReset.Minutes() != 30 || !m.DailyReset || m.ResetHour != 4 {
		t.Errorf("memory: %+v", m)
	}
	if rt.Providers["gemini"].SecretRef != "CUSTOMER_KEY_GEMINI" || rt.Providers["gemini"].Kind != "gemini" {
		t.Errorf("gemini provider: %+v", rt.Providers["gemini"])
	}
	if p := rt.Providers["custom"]; p.Kind != "openai" || p.BaseURL != "https://llm.example.com/v1" || p.SecretRef != "CUSTOM_API_KEY" {
		t.Errorf("custom provider: %+v", p)
	}
	if !rt.Consent.Enabled || rt.Consent.Version != "v2" || rt.Consent.NoticeFile != noticeFileName ||
		!slices.Equal(rt.Consent.Accept, []string{"acepto"}) ||
		!slices.Equal(rt.Consent.OptOut, []string{"stop"}) ||
		!slices.Equal(rt.Consent.OptIn, []string{"alta"}) ||
		res.notice != "Synthetic notice text" {
		t.Errorf("consent: %+v", rt.Consent)
	}
	if !rt.Handoff.Enabled || !slices.Equal(rt.Handoff.Keywords, []string{"asesor"}) {
		t.Errorf("handoff: %+v", rt.Handoff)
	}
	if got := rt.Prices["gemini/gemini-2.5-flash"]; got != (engine.PriceSpec{Input: 1, Cached: 0.1, Output: 2}) {
		t.Errorf("prices: %+v", rt.Prices)
	}
	if rt.RetentionDays != 365 {
		t.Errorf("retention_days: %d", rt.RetentionDays)
	}
	if !slices.Equal(rt.PriceGuard.Sources, []string{"knowledge/catalog.md"}) {
		t.Errorf("price guard: %+v", rt.PriceGuard)
	}
	if rt.Subagent.MaxModelCalls != 3 || rt.Subagent.MaxTokens != 1000 || rt.Subagent.MaxUSD != 0.5 || rt.Subagent.Timeout.Minutes() != 1 {
		t.Errorf("subagent: %+v", rt.Subagent)
	}
	if rt.Outbound.PerHour != 5 || rt.Outbound.Files.MaxMB != 10 || !slices.Equal(rt.Outbound.Files.Dirs, []string{"outbox"}) {
		t.Errorf("outbound: %+v", rt.Outbound)
	}
	if len(rt.Jobs) != 1 || rt.Jobs[0].Timezone != "America/Bogota" || rt.Jobs[0].CatchupMinutes != 15 || rt.Jobs[0].DeliverTo[0].Channel != wabridge.Kind {
		t.Errorf("jobs: %+v", rt.Jobs)
	}
	if rt.Debounce.Delay.Seconds() != 2 || rt.Debounce.MaxHold.Seconds() != 8 {
		t.Errorf("debounce: %+v", rt.Debounce)
	}
	if rt.MCP["docs"].Command != "/usr/bin/true" {
		t.Errorf("mcp: %+v", rt.MCP)
	}
	if rt.Embeddings.Model != "gemini/text-embedding-004" {
		t.Errorf("embeddings: %+v", rt.Embeddings)
	}

	// Ported fields (prices, handoff, retention_days, consent.opt_out/opt_in) must NOT be skipped.
	for _, ported := range []string{"prices", "handoff", "retention_days", "consent.opt_out/opt_in"} {
		if hasPrefixIn(res.skipped, ported) {
			t.Errorf("ported field %q was still reported as skipped in %q", ported, res.skipped)
		}
	}

	// Everything with no v1 home is reported, never silently dropped.
	for _, want := range []string{"execution", "demo", "consolidation",
		"guest_share_percent", "memory_judge", "embeddings", "loop.tool_timeout", "loop.turn_timeout",
		"rate_limits.chat", "rate_limits.agent", "outbound.allow/allow_owners",
		"outbound.files.dirs", "alerts.channel_grace", "alerts.queue_age", "alerts.cooldown", "alerts.backup_max_age",
		"profile owner mcp_servers", "removed channel kind telegram", "removed platform telegram"} {
		if !hasPrefixIn(res.skipped, want) {
			t.Errorf("no skipped entry for %q in %q", want, res.skipped)
		}
	}
	if !hasPrefixIn(res.info, "profile owner: private -> kind owner") || !hasPrefixIn(res.info, "mcp docs: write_tools") {
		t.Errorf("info: %q", res.info)
	}
}

func TestConvertAgentConfig_LegacyDefaultsStayExplicit(t *testing.T) {
	min := "name: Min\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [gemini/gemini-2.5-flash]\n"
	res, err := convertAgentConfig("min", []byte(min), nil)
	if err != nil {
		t.Fatal(err)
	}
	a, err := config.ParseAgent("min", res.agentYAML)
	if err != nil {
		t.Fatal(err)
	}
	if a.Tenant.Plan != "development" {
		t.Fatalf("missing legacy plan should default to development, got %q", a.Tenant.Plan)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	if rt.Budget.DailyTokens != 1_000_000 || rt.Budget.MonthlyTokens != 20_000_000 || rt.Budget.DailyUSD != 1 || rt.Budget.MonthlyUSD != 20 ||
		rt.Rates.PerMinute != 10 || rt.Rates.Burst != 5 || rt.Debounce.Delay.Seconds() != 3 || rt.Debounce.MaxHold.Seconds() != 12 ||
		rt.Memory.AuditDays != 90 || rt.Outbound.PerHour != 10 {
		t.Fatalf("legacy defaults not preserved: %+v", rt)
	}
	if len(res.skipped) != 0 {
		t.Fatalf("nothing should be skipped: %q", res.skipped)
	}
}

func TestConvertAgentConfig_RejectsUnknownAndUnconvertible(t *testing.T) {
	base := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [gemini/gemini-2.5-flash]\n"
	cases := map[string]string{
		"unknown top-level field":  base + "surprise: 1\n",
		"unknown profile field":    strings.Replace(base, "    public: true\n", "    public: true\n    surprise: 1\n", 1),
		"unknown nested field":     base + "budget:\n  surprise: 1\n",
		"unknown inside dropped":   base + "handoff:\n  surprise: 1\n",
		"second document":          base + "---\nname: other\n",
		"empty":                    "",
		"zero budget":              base + "budget:\n  daily_tokens: 0\n",
		"fractional rate":          base + "rate_limits:\n  user: {per_minute: 7.5, burst: 2}\n",
		"channel secrets":          base + "channels:\n  - {type: cloudapi, account: a, secrets: {token: NAME}}\n",
		"unknown channel kind":     base + "channels:\n  - {type: carrierpigeon, account: a}\n",
		"route to unknown profile": base + "routes:\n  - {match: default, profile: ghost}\n",
		"bad provider format":      base + "providers:\n  x: {format: nope}\n",
		"secret and customer key":  base + "providers:\n  gemini: {secret: A, customer_key: true}\n",
		"bad job kind":             base + "jobs:\n  - {name: j, kind: shell, cron: \"* * * * *\", profile: p, prompt: x}\n",
		"missing timezone":         strings.Replace(base, "timezone: UTC\n", "", 1),
		"unknown mcp server field": base + "mcp:\n  docs:\n    command: /usr/bin/true\n    surprise: 1\n",
	}
	for name, y := range cases {
		if _, err := convertAgentConfig("s", []byte(y), nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	_, err := convertAgentConfig("s", []byte(base+"surprise: 1\n"), nil)
	if err == nil || !strings.Contains(err.Error(), "refusing to drop") || !strings.Contains(err.Error(), "surprise") {
		t.Fatalf("unclear error: %v", err)
	}
}

func TestConvertAgentConfig_BuiltinProviderNamesNeedNoFormat(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\nproviders:\n  opencode-go: {secret: OPENCODE_KEY}\n"
	res, err := convertAgentConfig("s", []byte(y), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil || rt.Providers["opencode-go"].Kind != "opencode-go" || rt.Providers["opencode-go"].SecretRef != "OPENCODE_KEY" {
		t.Fatalf("%+v %v", rt.Providers, err)
	}
}

func TestConvertAgentConfig_EmptyProviderBlockUsesOperatorKey(t *testing.T) {
	base := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n"
	res, err := convertAgentConfig("s", []byte(base+"providers:\n  opencode-go: {}\n"), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	got := rt.Providers["opencode-go"]
	if got.Kind != "opencode-go" || got.SecretRef != "OPERATOR_OPENCODE_GO" || got.BaseURL != "" {
		t.Fatalf("empty block: %+v", got)
	}
	if err := gateway.ValidateProviderSpec(got); err != nil {
		t.Fatalf("migrated provider rejected by the gateway: %v", err)
	}
	if _, err := convertAgentConfig("s", []byte(base+"providers:\n  custom: {format: openai, base_url: \"https://llm.example.com/v1\"}\n"), nil); err == nil {
		t.Fatal("custom base_url without a secret must be rejected")
	}
}

func TestConvertAgentConfig_CustomerKeyRefsMustNotCollide(t *testing.T) {
	base := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n"
	if _, err := convertAgentConfig("s", []byte(base), []string{"my-provider", "my_provider"}); err == nil {
		t.Fatal("colliding references accepted")
	}
}

// legacyKeys writes a synthetic legacy customer-keys.age and identity.
func legacyKeys(t *testing.T, srcDir, identity string) {
	t.Helper()
	id, err := age.GenerateX25519Identity()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(identity, []byte(id.String()+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	w, err := age.Encrypt(&buf, id.Recipient())
	if err != nil {
		t.Fatal(err)
	}
	_, _ = fmt.Fprintf(w, `{"gemini":{"value":%q,"set_at":"2026-01-01T00:00:00Z","verified":true}}`, syntheticKey)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(srcDir, "customer-keys.age"), buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func masterKey(t *testing.T, home config.Home) *secrets.MasterKey {
	t.Helper()
	path := filepath.Join(t.TempDir(), "master.key")
	if err := secrets.GenerateMasterKeyFile(path); err != nil {
		t.Fatal(err)
	}
	k, err := secrets.LoadMasterKey(path, home)
	if err != nil {
		t.Fatal(err)
	}
	return k
}

func TestUpgradeHome_ConvertsAgentYAMLAndVault(t *testing.T) {
	src := legacyHome(t)
	shop := filepath.Join(string(src), "agents", "shop")
	full := fullLegacyYAML(t)
	if err := os.WriteFile(filepath.Join(shop, "agent.yaml"), full, 0o600); err != nil {
		t.Fatal(err)
	}
	identity := filepath.Join(string(src), "customer-keys.identity")
	legacyKeys(t, shop, identity)
	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	mk := masterKey(t, dst)

	reps, err := UpgradeHomeOpts(context.Background(), src, dst, HomeOptions{MasterKey: mk})
	if err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(string(dst), "agents", "shop")
	got, err := os.ReadFile(filepath.Join(out, "agent.v0.yaml.bak"))
	if err != nil || !bytes.Equal(got, full) {
		t.Fatal("legacy agent.yaml not preserved as agent.v0.yaml.bak", err)
	}
	for _, name := range []string{"agent.v0.yaml.bak", "agent.yaml", "runtime.yaml", noticeFileName, "secrets.age"} {
		info, err := os.Stat(filepath.Join(out, name))
		if err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("%s: %v %v", name, err, info)
		}
	}
	if _, err := os.Stat(filepath.Join(out, "customer-keys.age")); err == nil {
		t.Fatal("legacy vault copied into the new home")
	}
	if _, err := dst.LoadAgent("shop"); err != nil {
		t.Fatal(err)
	}
	if _, err := engine.LoadRuntime(dst, "shop"); err != nil {
		t.Fatal(err)
	}
	v, err := secrets.New(dst, mk)
	if err != nil {
		t.Fatal(err)
	}
	val, err := v.SecretFor(context.Background(), "shop", ext.PurposeProviderCustom, "CUSTOMER_KEY_GEMINI")
	if err != nil || val != syntheticKey {
		t.Fatal("customer key not carried into the v1 vault", err)
	}
	if !hasPrefixIn(reps["shop"].Converted, "1 customer keys re-encrypted") || !hasPrefixIn(reps["shop"].Skipped, "agent.yaml execution") {
		t.Fatalf("report: %+v", reps["shop"])
	}
	for _, s := range append(reps["shop"].Converted, reps["shop"].Skipped...) {
		if strings.Contains(s, syntheticKey) {
			t.Fatal("report leaks a key value")
		}
	}
}

func TestUpgradeHome_VaultNeedsMasterKeyAndIdentity(t *testing.T) {
	src := legacyHome(t)
	shop := filepath.Join(string(src), "agents", "shop")
	if err := os.WriteFile(filepath.Join(shop, "agent.yaml"), fullLegacyYAML(t), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyKeys(t, shop, filepath.Join(string(src), "customer-keys.identity"))
	_, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n1")))
	if err == nil || !strings.Contains(err.Error(), "master key") {
		t.Fatalf("missing master key accepted: %v", err)
	}
	if err := os.Remove(filepath.Join(string(src), "customer-keys.identity")); err != nil {
		t.Fatal(err)
	}
	dst := config.Home(filepath.Join(t.TempDir(), "n2"))
	_, err = UpgradeHomeOpts(context.Background(), src, dst, HomeOptions{MasterKey: masterKey(t, dst)})
	if err == nil || strings.Contains(err.Error(), syntheticKey) {
		t.Fatalf("missing identity: %v", err)
	}
}

func TestUpgradeHome_MissingOrInvalidAgentYAMLFails(t *testing.T) {
	src := legacyHome(t)
	shop := filepath.Join(string(src), "agents", "shop", "agent.yaml")
	if err := os.Remove(shop); err != nil {
		t.Fatal(err)
	}
	if _, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n1"))); err == nil {
		t.Fatal("tenant without agent.yaml accepted")
	}
	if err := os.WriteFile(shop, []byte(minimalLegacyYAML+"surprise: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n2"))); err == nil {
		t.Fatal("unknown legacy field accepted")
	}
}

func TestUpgradeHome_DryRunConvertsConfigWithoutTouchingDestination(t *testing.T) {
	src := legacyHome(t)
	shop := filepath.Join(string(src), "agents", "shop")
	if err := os.WriteFile(filepath.Join(shop, "agent.yaml"), fullLegacyYAML(t), 0o600); err != nil {
		t.Fatal(err)
	}
	legacyKeys(t, shop, filepath.Join(string(src), "customer-keys.identity"))
	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reps, err := UpgradeHomeOpts(context.Background(), src, dst, HomeOptions{DryRun: true, MasterKey: masterKey(t, dst)})
	if err != nil {
		t.Fatal(err)
	}
	if !hasPrefixIn(reps["shop"].Converted, "agent.yaml ->") {
		t.Fatalf("dry run did not convert the config: %+v", reps["shop"])
	}
	if _, err := os.Stat(string(dst)); err == nil {
		t.Fatal("dry run touched the destination")
	}
}

func TestConvertAgentConfig_ReplaceProvider(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [opencode-go/kimi-x, opencode-go/glm-y, other/m]\nproviders:\n  opencode-go:\n    secret: SOME_REF\n"
	res, err := convertAgentConfigOpts("s", []byte(y), nil, convertOptions{ReplaceProviders: map[string]string{"opencode-go": "gemini"}})
	if err != nil {
		t.Fatal(err)
	}
	var ag struct {
		Profiles map[string]struct {
			Models []string `yaml:"models"`
		} `yaml:"profiles"`
	}
	if err := yaml.Unmarshal(res.agentYAML, &ag); err != nil {
		t.Fatal(err)
	}
	if got := ag.Profiles["p"].Models; !reflect.DeepEqual(got, []string{"gemini/gemini-3.5-flash-lite", "other/m"}) {
		t.Fatalf("models %v", got)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	if _, old := rt.Providers["opencode-go"]; old {
		t.Fatalf("old provider kept: %+v", rt.Providers)
	}
	if g := rt.Providers["gemini"]; g.Kind != "gemini" || g.SecretRef != "OPERATOR_GEMINI" {
		t.Fatalf("%+v", g)
	}
	if _, ok := rt.MergedPrices()["gemini/gemini-3.5-flash-lite"]; !ok {
		t.Fatal("replacement model has no price")
	}
	if !hasPrefixIn(res.info, "--replace-provider opencode-go=gemini") {
		t.Fatalf("not reported: %v", res.info)
	}
}

func TestConvertAgentConfig_ReplaceProviderGeminiSetsEmbeddingDim(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [opencode-go/kimi-x]\nproviders:\n  opencode-go: {}\nembeddings: gemini/text-embedding-004\n"
	res, err := convertAgentConfigOpts("s", []byte(y), nil, convertOptions{ReplaceProviders: map[string]string{"opencode-go": "gemini"}})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	if e := rt.Embeddings; e.Kind != "hosted" || e.Model != "gemini/gemini-embedding-2" || e.Dim != 768 {
		t.Fatalf("embeddings %+v", e)
	}
	if !hasPrefixIn(res.info, "agent.yaml embeddings: gemini/text-embedding-004 replaced by gemini/gemini-embedding-2") {
		t.Fatalf("not reported: %v", res.info)
	}
	// Without the flag the legacy behaviour (model kept, dim skipped) is unchanged.
	res, err = convertAgentConfig("s", []byte(y), nil)
	if err != nil {
		t.Fatal(err)
	}
	if rt, _ := engine.ParseRuntime(res.runtimeYAML); rt.Embeddings.Dim != 0 {
		t.Fatalf("dim set without the flag: %+v", rt.Embeddings)
	}
}

func TestConvertAgentConfig_NoReplaceKeepsProvider(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [opencode-go/kimi-x]\nproviders:\n  opencode-go: {}\n"
	res, err := convertAgentConfig("s", []byte(y), nil)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(res.agentYAML), "opencode-go/kimi-x") || !strings.Contains(string(res.runtimeYAML), "opencode-go") {
		t.Fatalf("%s\n%s", res.agentYAML, res.runtimeYAML)
	}
}

func TestParseReplaceProviderFlag(t *testing.T) {
	if o, n, err := ParseReplaceProviderFlag("opencode-go=gemini"); err != nil || o != "opencode-go" || n != "gemini" {
		t.Fatal(o, n, err)
	}
	for _, bad := range []string{"", "a", "a=", "=b", "gemini=gemini", "opencode-go=unknownprov", "Bad Name=gemini"} {
		if _, _, err := ParseReplaceProviderFlag(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
}

func TestConvertAgentConfig_ImplicitBuiltinProviderGetsOperatorBlock(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [gemini/gemini-3.5-flash-lite]\n"
	res, err := convertAgentConfig("s", []byte(y), nil)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := engine.ParseRuntime(res.runtimeYAML)
	if err != nil {
		t.Fatal(err)
	}
	got := rt.Providers["gemini"]
	if got.Kind != "gemini" || got.SecretRef != "OPERATOR_GEMINI" || got.BaseURL != "" {
		t.Fatalf("implicit gemini block: %+v", got)
	}
	if err := gateway.ValidateProviderSpec(got); err != nil {
		t.Fatal(err)
	}
	if !hasPrefixIn(res.info, "providers.gemini: added built-in block") {
		t.Errorf("info: %v", res.info)
	}
}

func TestConvertAgentConfig_ImplicitProviderKeepsExplicitBlock(t *testing.T) {
	y := "name: S\ntimezone: UTC\nprofiles:\n  p:\n    public: true\n    models: [gemini/gemini-3.5-flash-lite]\nproviders:\n  gemini: {customer_key: true}\n"
	res, err := convertAgentConfig("s", []byte(y), []string{"gemini"})
	if err != nil {
		t.Fatal(err)
	}
	rt, _ := engine.ParseRuntime(res.runtimeYAML)
	if rt.Providers["gemini"].SecretRef != "CUSTOMER_KEY_GEMINI" {
		t.Fatalf("explicit block overridden: %+v", rt.Providers["gemini"])
	}
}
