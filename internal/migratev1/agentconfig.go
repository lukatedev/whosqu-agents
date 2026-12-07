package migratev1

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"math"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/agentjob"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/mcp"
	"github.com/lukatedev/whosqu-agents/internal/subagent"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// This file converts a legacy agent.yaml (the old engine's schema) into the v1 agent.yaml
// (internal/config: identity and profiles) plus the new runtime.yaml (internal/engine:
// channels, routes, contacts, budget and every other operational setting). The legacy file
// is decoded strictly: a key the legacy schema does not know fails the upgrade instead of
// being dropped. A key the legacy schema knows but v1 has no place for is dropped only
// loudly, as a "skipped" entry of the report.

// legacy mirrors of the old engine's yaml structs (whosqu-agent internal/config).
type (
	lContact struct {
		Platform string `yaml:"platform"`
		ID       string `yaml:"id"`
		Chat     string `yaml:"chat"`
	}
	lChannel struct {
		Type     string            `yaml:"type"`
		Account  string            `yaml:"account"`
		Secrets  map[string]string `yaml:"secrets"`
		Options  map[string]string `yaml:"options"`
		Disabled bool              `yaml:"disabled"`
	}
	lTarget struct {
		Channel string `yaml:"channel"`
		Account string `yaml:"account"`
		Chat    string `yaml:"chat"`
	}
	lProfile struct {
		Public                bool     `yaml:"public"`
		Tools                 []string `yaml:"tools"`
		MCPServers            []string `yaml:"mcp_servers"`
		Collections           []string `yaml:"collections"`
		Channels              []string `yaml:"channels"`
		Models                []string `yaml:"models"`
		Grounding             bool     `yaml:"grounding"`
		Thinking              string   `yaml:"thinking"`
		SearchWithoutApproval bool     `yaml:"search_without_approval"`
	}
	lRoute struct {
		Channel string `yaml:"channel"`
		Account string `yaml:"account"`
		Match   string `yaml:"match"`
		Value   string `yaml:"value"`
		Profile string `yaml:"profile"`
	}
	lAlerts struct {
		Destinations []lTarget     `yaml:"destinations"`
		ChannelGrace time.Duration `yaml:"channel_grace"`
		QueueAge     time.Duration `yaml:"queue_age"`
		Cooldown     time.Duration `yaml:"cooldown"`
		BackupMaxAge time.Duration `yaml:"backup_max_age"`
	}
	lBudget struct {
		DailyTokens   *int64   `yaml:"daily_tokens"`
		MonthlyTokens *int64   `yaml:"monthly_tokens"`
		DailyUSD      *float64 `yaml:"daily_usd"`
		MonthlyUSD    *float64 `yaml:"monthly_usd"`
		WarnPercent   *int     `yaml:"warn_percent"`
	}
	lRate struct {
		PerMinute float64 `yaml:"per_minute"`
		Burst     int     `yaml:"burst"`
	}
	lRates struct {
		Principal lRate `yaml:"user"`
		Chat      lRate `yaml:"chat"`
		Agent     lRate `yaml:"agent"`
	}
	lProvider struct {
		Secret      string `yaml:"secret"`
		BaseURL     string `yaml:"base_url"`
		Format      string `yaml:"format"`
		CustomerKey bool   `yaml:"customer_key"`
	}
	lLoop struct {
		MaxModelCalls    int           `yaml:"max_model_calls"`
		ToolTimeout      time.Duration `yaml:"tool_timeout"`
		TurnTimeout      time.Duration `yaml:"turn_timeout"`
		MaxContextTokens int           `yaml:"max_context_tokens"`
		MaxOutputTokens  int           `yaml:"max_output_tokens"`
	}
	lSession struct {
		IdleReset      time.Duration `yaml:"idle_reset"`
		DailyResetHour *int          `yaml:"daily_reset_hour"`
	}
	lConsent struct {
		Version string   `yaml:"version"`
		Notice  string   `yaml:"notice"`
		Accept  []string `yaml:"accept"`
		Enabled bool     `yaml:"enabled"`
		OptOut  []string `yaml:"opt_out"`
		OptIn   []string `yaml:"opt_in"`
	}
	lHandoff struct {
		Enabled  bool     `yaml:"enabled"`
		Keywords []string `yaml:"keywords"`
	}
	lPrice struct {
		Input  float64 `yaml:"input"`
		Cached float64 `yaml:"cached"`
		Output float64 `yaml:"output"`
	}
	lPriceGuard struct {
		Sources []string `yaml:"sources"`
	}
	lDelegate struct {
		MaxModelCalls int           `yaml:"max_model_calls"`
		MaxTokens     int64         `yaml:"max_tokens"`
		MaxUSD        float64       `yaml:"max_usd"`
		Timeout       time.Duration `yaml:"timeout"`
	}
	lOutbound struct {
		Allow       []lTarget `yaml:"allow"`
		AllowOwners bool      `yaml:"allow_owners"`
		SendPerHour int       `yaml:"send_per_hour"`
		Files       struct {
			Dirs  []string `yaml:"dirs"`
			MaxMB int      `yaml:"max_mb"`
		} `yaml:"files"`
	}
	lJob struct {
		Name           string    `yaml:"name"`
		Kind           string    `yaml:"kind"`
		Cron           string    `yaml:"cron"`
		Timezone       string    `yaml:"timezone"`
		Profile        string    `yaml:"profile"`
		Prompt         string    `yaml:"prompt"`
		DeliverTo      []lTarget `yaml:"deliver_to"`
		CatchupMinutes *int      `yaml:"catchup_minutes"`
	}
)

// legacyAgent is the strict shape of a legacy agent.yaml. Fields typed yaml.Node are legacy
// keys with no v1 equivalent: they decode (so a typo elsewhere still fails) and are reported.
type legacyAgent struct {
	Execution yaml.Node           `yaml:"execution"`
	Name      string              `yaml:"name"`
	Timezone  string              `yaml:"timezone"`
	Paused    bool                `yaml:"paused"`
	Lead      bool                `yaml:"lead"`
	Profiles  map[string]lProfile `yaml:"profiles"`
	Routes    []lRoute            `yaml:"routes"`

	Embeddings  string     `yaml:"embeddings"`
	MemoryJudge string     `yaml:"memory_judge"`
	Owners      []lContact `yaml:"owners"`
	Approvers   []lContact `yaml:"approvers"`
	Channels    []lChannel `yaml:"channels"`
	Alerts      *lAlerts   `yaml:"alerts"`
	Budget      lBudget    `yaml:"budget"`
	Rates       lRates     `yaml:"rate_limits"`
	AuditDays   *int       `yaml:"audit_retention_days"`

	Providers  map[string]lProvider `yaml:"providers"`
	Loop       lLoop                `yaml:"loop"`
	Session    lSession             `yaml:"session"`
	Consent    lConsent             `yaml:"consent"`
	Handoff    lHandoff             `yaml:"handoff"`
	PriceGuard lPriceGuard          `yaml:"price_guard"`
	Demo       yaml.Node            `yaml:"demo"`

	Consolidation yaml.Node             `yaml:"consolidation"`
	MCP           map[string]mcp.Server `yaml:"mcp"`
	Delegate      lDelegate             `yaml:"delegate"`
	Prices        map[string]lPrice     `yaml:"prices"`
	RetentionDays int                   `yaml:"retention_days"`
	Outbound      lOutbound             `yaml:"outbound"`
	Jobs          []lJob                `yaml:"jobs"`
	Plan          string                `yaml:"plan"`
	GuestShare    int                   `yaml:"guest_share_percent"`
	Debounce      *time.Duration        `yaml:"debounce"`
	DebounceMax   time.Duration         `yaml:"debounce_max_hold"`
}

// v1 agent.yaml (mirrors the unexported shape of internal/config; ParseAgent validates it).
type (
	v1Agent struct {
		Name     string               `yaml:"name"`
		Timezone string               `yaml:"timezone"`
		Plan     string               `yaml:"plan,omitempty"`
		Lead     bool                 `yaml:"lead,omitempty"`
		Profiles map[string]v1Profile `yaml:"profiles"`
	}
	v1Profile struct {
		Kind             string   `yaml:"kind"`
		Tools            []string `yaml:"tools,omitempty"`
		Collections      []string `yaml:"collections,omitempty"`
		Channels         []string `yaml:"channels,omitempty"`
		Models           []string `yaml:"models,omitempty"`
		Grounding        bool     `yaml:"grounding,omitempty"`
		Thinking         string   `yaml:"thinking,omitempty"`
		UnattendedSearch bool     `yaml:"unattended_search,omitempty"`
	}
)

// Legacy engine defaults that v1 spells differently or defaults differently, written out
// explicitly so the converted agent behaves like the legacy one.
const (
	legacyDailyTokens   = 1_000_000
	legacyMonthlyTokens = 20_000_000
	legacyDailyUSD      = 1.0
	legacyMonthlyUSD    = 20.0
	legacyWarnPercent   = 80
	legacyAuditDays     = 90
	legacyUserPerMinute = 10
	legacyUserBurst     = 5
	legacySendPerHour   = 10
	legacyDebounce      = 3 * time.Second
	legacyDebounceMax   = 12 * time.Second
	legacyThinking      = "low" // an empty legacy thinking meant "low"; v1 reads empty as "off"
	legacyKeyRefPrefix  = "CUSTOMER_KEY_"
	noticeFileName      = "consent-notice.v0.txt"
	defaultMigratedPlan = "development"
)

// channelKinds maps the legacy channel kinds to the v1 channel kinds. Removed kinds
// (telegram, discord) are dropped exactly as the legacy loader dropped them, with a report.
var channelKinds = map[string]string{"whatsmeow": "wa-bridge", "cloudapi": "cloudapi", "webrelay": "webrelay", "fake": "fake"}

var removedKinds = []string{"telegram", "discord"}

// providerKinds are the provider factories of the v1 gateway (internal/gateway/providers.go).
var providerKinds = []string{"gemini", "openai", "responses", "anthropic", "opencode-go"}

var refSanitizer = regexp.MustCompile("[^A-Za-z0-9]+")

// converted is the result of one agent.yaml conversion.
type converted struct {
	tenant                 core.Tenant
	agentYAML, runtimeYAML []byte
	notice                 string // legacy consent notice text; stored in noticeFileName
	// skipped lists legacy settings with no v1 equivalent; info lists decisions to review.
	skipped, info []string
}

// providerDefaultModels is the model a replaced provider uses for chat: the one the legacy
// engine ran for that provider (it is in gateway.DefaultPrices, so the price gate passes).
// The hosted embedding model and vector size the legacy engine used for Gemini.
const (
	geminiEmbeddingModel = "gemini/gemini-embedding-2"
	geminiEmbeddingDim   = 768
)

var providerDefaultModels = map[string]string{"gemini": "gemini-3.5-flash-lite"}

type convertOptions struct {
	// ReplaceProviders maps an old provider name to its replacement (--replace-provider old=new).
	ReplaceProviders map[string]string
	Plan             string
	DropProfiles     []string
	EnableConsent    bool
}

// keyRef returns the vault reference under which the legacy customer key of a provider is
// stored in the v1 tenant vault.
func keyRef(provider string) string {
	return legacyKeyRefPrefix + strings.ToUpper(strings.Trim(refSanitizer.ReplaceAllString(provider, "_"), "_"))
}

func present(n yaml.Node) bool {
	return n.Kind != 0 && !(n.Kind == yaml.ScalarNode && n.Tag == "!!null")
}

// convertAgentConfig converts legacy agent.yaml bytes. customerKeys lists the providers that
// have an entry in the legacy customer key file (names only, never values).
func convertAgentConfig(id core.TenantID, data []byte, customerKeys []string) (converted, error) {
	return convertAgentConfigOpts(id, data, customerKeys, convertOptions{})
}

func convertAgentConfigOpts(id core.TenantID, data []byte, customerKeys []string, opts convertOptions) (converted, error) {
	var out converted
	var f legacyAgent
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil {
		if errors.Is(err, io.EOF) {
			return out, errors.New("agent.yaml is empty")
		}
		return out, fmt.Errorf("agent.yaml has content the legacy schema does not know, refusing to drop it: %w", err)
	}
	var extra yaml.Node
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return out, errors.New("agent.yaml: only one YAML document is allowed")
	}
	c := &conv{id: id, f: &f, opts: opts, out: &out, dropSet: map[string]bool{}, replaced: map[string]bool{}}
	for _, p := range opts.DropProfiles {
		c.dropSet[p] = true
	}
	if err := c.run(id, customerKeys); err != nil {
		return out, err
	}
	var err error
	if out.agentYAML, err = yaml.Marshal(c.agent); err != nil {
		return out, err
	}
	if out.runtimeYAML, err = yaml.Marshal(c.rt); err != nil {
		return out, err
	}
	// The v1 loaders are the judges of the result.
	parsedAgent, err := config.ParseAgent(id, out.agentYAML)
	if err != nil {
		return out, fmt.Errorf("converted agent.yaml rejected by the v1 loader: %w", err)
	}
	if _, err := engine.ParseRuntime(out.runtimeYAML); err != nil {
		return out, fmt.Errorf("converted runtime.yaml rejected by the v1 loader: %w", err)
	}
	out.tenant = parsedAgent.Tenant
	return out, nil
}

type conv struct {
	id       core.TenantID
	f        *legacyAgent
	opts     convertOptions
	dropSet  map[string]bool
	replaced map[string]bool
	out      *converted
	agent    v1Agent
	rt       engine.RuntimeConfig
}

func (c *conv) skip(field, why string) {
	c.out.skipped = append(c.out.skipped, "agent.yaml "+field+": "+why)
}

func (c *conv) gone(kind string) bool { return slices.Contains(removedKinds, kind) }

// kind maps a legacy channel kind; ok is false for a removed kind.
func (c *conv) kind(where, k string) (string, bool, error) {
	if c.gone(k) {
		return "", false, nil
	}
	v, ok := channelKinds[k]
	if !ok {
		return "", false, fmt.Errorf("%s: unknown channel kind %q", where, k)
	}
	return v, true, nil
}

func (c *conv) run(id core.TenantID, customerKeys []string) error {
	f := c.f
	plan := strings.TrimSpace(f.Plan)
	if c.opts.Plan != "" {
		if plan != "" && plan != c.opts.Plan {
			c.out.info = append(c.out.info, fmt.Sprintf("plan: %s -> %s (--plan)", plan, c.opts.Plan))
		} else {
			c.out.info = append(c.out.info, fmt.Sprintf("plan: set to %s (--plan)", c.opts.Plan))
		}
		plan = c.opts.Plan
	} else if plan == "" {
		plan = defaultMigratedPlan
		c.out.info = append(c.out.info, fmt.Sprintf("plan: defaulted to %s (legacy agent.yaml had no plan)", defaultMigratedPlan))
	}
	c.agent = v1Agent{Name: f.Name, Timezone: f.Timezone, Plan: plan, Lead: f.Lead, Profiles: map[string]v1Profile{}}
	if strings.TrimSpace(f.Name) == "" || f.Timezone == "" || f.Timezone == "Local" {
		return errors.New("agent.yaml: name and an IANA timezone are required")
	}
	c.rt.Paused = f.Paused
	steps := []func() error{c.profiles, c.channelsAndContacts, c.routes, c.budget, c.limits, c.models,
		c.consent, c.handoff, c.prices, c.outboundAndJobs, c.dropped}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return c.providers(customerKeys)
}

func isHostExecTool(name string) bool {
	return name == "pc_exec" || strings.HasPrefix(name, "claude_")
}

func (c *conv) profiles() error {
	for _, dp := range c.opts.DropProfiles {
		if _, ok := c.f.Profiles[dp]; !ok {
			return fmt.Errorf("drop-profile: tenant %s has no profile %q", c.id, dp)
		}
	}
	names := make([]string, 0, len(c.f.Profiles))
	for n := range c.f.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if c.dropSet[n] {
			c.out.info = append(c.out.info, fmt.Sprintf("profile %s: dropped from config (--drop-profile; database rows kept)", n))
			continue
		}
		p := c.f.Profiles[n]
		kind := "owner"
		if p.Public {
			kind = "public"
		} else {
			// v1 has four kinds; a legacy private profile is the owner profile. An owner
			// profile admits owners only, so a sender routed to it loses access (fails closed).
			c.out.info = append(c.out.info, fmt.Sprintf("profile %s: private -> kind owner", n))
		}
		var normalizedTools []string
		for _, tool := range p.Tools {
			if isHostExecTool(tool) {
				c.out.info = append(c.out.info, fmt.Sprintf("profile %s: removed host-exec tool %s (security normalisation; moves to the separate host-exec instance)", n, tool))
				continue
			}
			if kind == "public" && tool == "send_file" {
				c.out.info = append(c.out.info, fmt.Sprintf("profile %s: removed tool send_file from public profile (security normalisation)", n))
				continue
			}
			normalizedTools = append(normalizedTools, tool)
		}
		out := v1Profile{Kind: kind, Tools: normalizedTools, Collections: p.Collections, Models: c.replaceModels(n, p.Models),
			Grounding: p.Grounding, Thinking: p.Thinking, UnattendedSearch: p.SearchWithoutApproval}
		if out.Thinking == "" {
			out.Thinking = legacyThinking
		}
		for _, ch := range p.Channels {
			k, ok, err := c.kind(fmt.Sprintf("profile %s", n), ch)
			if err != nil {
				return err
			}
			if !ok {
				c.skip("profile "+n+" channels", "removed channel kind "+ch)
				continue
			}
			out.Channels = append(out.Channels, k)
		}
		if len(p.MCPServers) > 0 {
			c.skip("profile "+n+" mcp_servers", "v1 grants MCP per tool (mcp:SERVER:TOOL in tools); list the tools explicitly. Dropped: the profile loses these MCP servers")
		}
		c.agent.Profiles[n] = out
	}
	if len(c.agent.Profiles) == 0 {
		return errors.New("agent.yaml: cannot drop all profiles; at least one profile is required")
	}
	return nil
}

func (c *conv) channelsAndContacts() error {
	f := c.f
	for _, ch := range f.Channels {
		k, ok, err := c.kind("channels", ch.Type)
		if err != nil {
			return err
		}
		if !ok {
			c.skip("channels", "removed channel kind "+ch.Type)
			continue
		}
		if len(ch.Secrets) > 0 {
			return fmt.Errorf("channel %s/%s: secrets references cannot be converted (v1 channels take their credentials from the tenant vault); move them there and remove the secrets key", ch.Type, ch.Account)
		}
		spec := engine.ChannelSpec{Type: k, Account: ch.Account, Disabled: ch.Disabled}
		if len(ch.Options) > 0 {
			spec.Options = map[string]any{}
			for key, v := range ch.Options {
				spec.Options[key] = v
			}
		}
		c.rt.Channels = append(c.rt.Channels, spec)
	}
	contacts := func(what string, in []lContact) []engine.ContactSpec {
		var out []engine.ContactSpec
		for _, x := range in {
			if c.gone(x.Platform) {
				c.skip(what, "removed platform "+x.Platform)
				continue
			}
			if x.Chat != "" {
				c.skip(what+" chat", "v1 contacts have no separate approval chat; approvals go to the alert destinations")
			}
			out = append(out, engine.ContactSpec{Platform: x.Platform, ID: x.ID})
		}
		return out
	}
	c.rt.Owners = contacts("owners", f.Owners)
	c.rt.Approvers = contacts("approvers", f.Approvers)
	if f.Alerts != nil {
		var dests []engine.AlertDestination
		for _, d := range f.Alerts.Destinations {
			k, ok, err := c.kind("alerts", d.Channel)
			if err != nil {
				return err
			}
			if !ok {
				c.skip("alerts.destinations", "removed channel kind "+d.Channel)
				continue
			}
			dests = append(dests, engine.AlertDestination{Channel: k, Account: d.Account, Chat: d.Chat})
		}
		if len(dests) > 0 {
			c.rt.Alerts = &engine.AlertsSpec{Destinations: dests}
		}
		for name, d := range map[string]time.Duration{"channel_grace": f.Alerts.ChannelGrace, "queue_age": f.Alerts.QueueAge,
			"cooldown": f.Alerts.Cooldown, "backup_max_age": f.Alerts.BackupMaxAge} {
			if d != 0 {
				c.skip("alerts."+name, "no v1 equivalent")
			}
		}
	}
	return nil
}

func (c *conv) routes() error {
	for i, r := range c.f.Routes {
		ch := ""
		if r.Channel != "" {
			k, ok, err := c.kind(fmt.Sprintf("route %d", i+1), r.Channel)
			if err != nil {
				return err
			}
			if !ok {
				c.skip(fmt.Sprintf("routes[%d]", i+1), "removed channel kind "+r.Channel)
				continue
			}
			ch = k
		}
		if c.dropSet[r.Profile] {
			c.out.info = append(c.out.info, fmt.Sprintf("route %d: dropped (referenced dropped profile %s)", i+1, r.Profile))
			continue
		}
		if _, ok := c.agent.Profiles[r.Profile]; !ok {
			return fmt.Errorf("route %d: unknown profile %q", i+1, r.Profile)
		}
		c.rt.Routes = append(c.rt.Routes, engine.RouteSpec{Match: r.Match, Channel: ch, Account: r.Account, Value: r.Value, Profile: core.ProfileID(r.Profile)})
	}
	return nil
}

// tokens and usd map a legacy ceiling: unset takes the legacy default, negative (unlimited)
// becomes 0 (v1 reads zero as unlimited), and zero (the legacy "allow nothing") has no v1 spelling.
func ceilingTokens(name string, v *int64, def int64) (int64, error) {
	switch {
	case v == nil:
		return def, nil
	case *v < 0:
		return 0, nil
	case *v == 0:
		return 0, fmt.Errorf("budget.%s: 0 (allow nothing) has no v1 equivalent; use paused: true or a positive limit", name)
	}
	return *v, nil
}

func ceilingUSD(name string, v *float64, def float64) (float64, error) {
	switch {
	case v == nil:
		return def, nil
	case math.IsNaN(*v) || math.IsInf(*v, 0):
		return 0, fmt.Errorf("budget.%s: invalid amount", name)
	case *v < 0:
		return 0, nil
	case *v == 0:
		return 0, fmt.Errorf("budget.%s: 0 (allow nothing) has no v1 equivalent; use paused: true or a positive limit", name)
	case *v > 1e9:
		return 0, fmt.Errorf("budget.%s: exceeds maximum ceiling", name)
	}
	return *v, nil
}

func (c *conv) budget() error {
	b := c.f.Budget
	var err error
	spec := &c.rt.Budget
	if spec.DailyTokens, err = ceilingTokens("daily_tokens", b.DailyTokens, legacyDailyTokens); err != nil {
		return err
	}
	if spec.MonthlyTokens, err = ceilingTokens("monthly_tokens", b.MonthlyTokens, legacyMonthlyTokens); err != nil {
		return err
	}
	if spec.DailyUSD, err = ceilingUSD("daily_usd", b.DailyUSD, legacyDailyUSD); err != nil {
		return err
	}
	if spec.MonthlyUSD, err = ceilingUSD("monthly_usd", b.MonthlyUSD, legacyMonthlyUSD); err != nil {
		return err
	}
	spec.WarnPercent = legacyWarnPercent
	if b.WarnPercent != nil {
		spec.WarnPercent = *b.WarnPercent
		if spec.WarnPercent == 0 {
			c.skip("budget.warn_percent", "0 (no warning) has no v1 equivalent; v1 warns at 80%")
			spec.WarnPercent = 80
		}
	}
	// Rates: v1 derives the chat, profile and tenant buckets from the per-principal rate.
	user := c.f.Rates.Principal
	pm, burst := float64(legacyUserPerMinute), legacyUserBurst
	if user != (lRate{}) {
		pm, burst = user.PerMinute, user.Burst
	}
	if math.IsNaN(pm) || math.IsInf(pm, 0) || pm != math.Trunc(pm) || pm < 1 || pm > 1e6 || burst < 1 {
		return errors.New("rate_limits.user: per_minute must be a whole number >= 1 and burst >= 1 in v1")
	}
	c.rt.Rates = engine.RateSpec{PerMinute: int(pm), Burst: burst}
	if c.f.Rates.Chat != (lRate{}) {
		c.skip("rate_limits.chat", "v1 derives the chat rate from rate_limits.user")
	}
	if c.f.Rates.Agent != (lRate{}) {
		c.skip("rate_limits.agent", "v1 derives the tenant rate from rate_limits.user")
	}
	return nil
}

func (c *conv) limits() error {
	f := c.f
	days := legacyAuditDays
	if f.AuditDays != nil {
		days = *f.AuditDays
	}
	c.rt.Memory.AuditDays = days
	c.rt.Memory.MaxModelCalls = f.Loop.MaxModelCalls
	c.rt.Memory.MaxContextTokens = f.Loop.MaxContextTokens
	c.rt.Memory.MaxOutputTokens = f.Loop.MaxOutputTokens
	if f.Loop.ToolTimeout != 0 {
		c.skip("loop.tool_timeout", "no v1 equivalent")
	}
	if f.Loop.TurnTimeout != 0 {
		c.skip("loop.turn_timeout", "no v1 equivalent")
	}
	c.rt.Memory.IdleReset = f.Session.IdleReset
	if h := f.Session.DailyResetHour; h != nil {
		if *h < 0 || *h > 23 {
			return errors.New("session.daily_reset_hour must be 0..23")
		}
		c.rt.Memory.DailyReset, c.rt.Memory.ResetHour = true, *h
	}
	c.rt.Debounce = engine.DebounceSpec{Delay: legacyDebounce, MaxHold: legacyDebounceMax}
	if f.Debounce != nil {
		c.rt.Debounce.Delay = *f.Debounce
	}
	if f.DebounceMax != 0 {
		c.rt.Debounce.MaxHold = f.DebounceMax
	}
	if c.rt.Debounce.Delay < 0 || c.rt.Debounce.MaxHold < 0 {
		return errors.New("debounce and debounce_max_hold cannot be negative")
	}
	c.rt.Debounce.MaxHold = max(c.rt.Debounce.MaxHold, c.rt.Debounce.Delay)
	if f.Delegate != (lDelegate{}) {
		c.rt.Subagent = subagent.Limits{MaxModelCalls: f.Delegate.MaxModelCalls, MaxTokens: f.Delegate.MaxTokens,
			MaxUSD: f.Delegate.MaxUSD, Timeout: f.Delegate.Timeout}
	}
	if len(f.MCP) > 0 {
		c.rt.MCP = f.MCP
		for name, s := range f.MCP {
			if len(s.WriteTools) > 0 {
				c.out.info = append(c.out.info, "mcp "+name+": write_tools meant internal writes in the legacy engine and mean write-sensitive in v1 (stricter approval)")
			}
		}
	}
	c.rt.PriceGuard.Sources = f.PriceGuard.Sources
	if f.RetentionDays < 0 {
		return errors.New("retention_days cannot be negative")
	}
	c.rt.RetentionDays = f.RetentionDays
	return nil
}

func (c *conv) models() error {
	if m := c.f.Embeddings; m != "" {
		prov, _, _ := strings.Cut(m, "/")
		if nw := c.opts.ReplaceProviders[prov]; nw == "gemini" || (prov == "gemini" && c.replacesWith("gemini")) {
			// v1 needs a vector size; use the model and size the legacy engine used for Gemini.
			c.rt.Embeddings = engine.EmbeddingsSpec{Kind: "hosted", Model: geminiEmbeddingModel, Dim: geminiEmbeddingDim}
			c.out.info = append(c.out.info, fmt.Sprintf("agent.yaml embeddings: %s replaced by %s with dim %d (--replace-provider ...=gemini)", m, geminiEmbeddingModel, geminiEmbeddingDim))
			return c.modelsRest()
		}
		c.rt.Embeddings = engine.EmbeddingsSpec{Kind: "hosted", Model: m}
		c.skip("embeddings", "v1 enables embeddings only with a vector size; set embeddings.dim in runtime.yaml (model "+m+" kept)")
	}
	return c.modelsRest()
}

func (c *conv) modelsRest() error {
	if c.f.MemoryJudge != "" {
		c.skip("memory_judge", "no v1 equivalent")
	}
	return nil
}

// replacesWith reports whether any --replace-provider mapping targets provider.
func (c *conv) replacesWith(provider string) bool {
	for _, nw := range c.opts.ReplaceProviders {
		if nw == provider {
			return true
		}
	}
	return false
}

const (
	defaultConsentVersion = "1"
	defaultConsentNotice  = "Para atender esta solicitud, el negocio necesita tratar los datos compartidos en esta conversación. Puede consultar la política de tratamiento y solicitar acceso, corrección o retiro de la autorización por el canal de atención del negocio. Responda SÍ para autorizar el tratamiento o NO para continuar con atención humana."
)

func (c *conv) consent() error {
	k := c.f.Consent
	c.rt.Consent = engine.ConsentSpec{
		Enabled: k.Enabled,
		Version: k.Version,
		Accept:  k.Accept,
		OptOut:  k.OptOut,
		OptIn:   k.OptIn,
	}
	notice := k.Notice
	if c.opts.EnableConsent {
		if strings.TrimSpace(c.rt.Consent.Version) == "" {
			c.rt.Consent.Version = defaultConsentVersion
			c.out.info = append(c.out.info, fmt.Sprintf("consent: version defaulted to %q (--enable-consent)", defaultConsentVersion))
		}
		if strings.TrimSpace(notice) == "" {
			notice = defaultConsentNotice
			c.out.info = append(c.out.info, "consent: notice defaulted to standard data-processing notice (--enable-consent)")
		}
		if !k.Enabled {
			c.out.info = append(c.out.info, fmt.Sprintf("consent: enabled false -> true (version %q; --enable-consent)", c.rt.Consent.Version))
		} else {
			c.out.info = append(c.out.info, fmt.Sprintf("consent: enabled true (version %q; --enable-consent)", c.rt.Consent.Version))
		}
		c.rt.Consent.Enabled = true
	} else if k.Version != "" && !k.Enabled {
		c.skip("consent", fmt.Sprintf("version %q was set with enabled: false; v1 requires consent.enabled: true to enforce the consent notice (enable consent.enabled in runtime.yaml to keep the notice gate active)", k.Version))
	}
	if notice != "" {
		c.out.notice = notice
		c.rt.Consent.NoticeFile = noticeFileName
	}
	return nil
}

func (c *conv) handoff() error {
	h := c.f.Handoff
	c.rt.Handoff = engine.HandoffSpec{
		Enabled:  h.Enabled,
		Keywords: h.Keywords,
	}
	return nil
}

func (c *conv) prices() error {
	if len(c.f.Prices) > 0 {
		c.rt.Prices = make(map[string]engine.PriceSpec, len(c.f.Prices))
		for model, p := range c.f.Prices {
			c.rt.Prices[model] = engine.PriceSpec{Input: p.Input, Cached: p.Cached, Output: p.Output}
		}
	}
	merged := c.rt.MergedPrices()
	names := make([]string, 0, len(c.agent.Profiles))
	for n := range c.agent.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, model := range c.agent.Profiles[n].Models {
			if _, ok := merged[model]; !ok {
				c.out.info = append(c.out.info, fmt.Sprintf("profile %s model %q: no price in default catalog or runtime.yaml prices (will fail at runtime unless a price override is added)", n, model))
			}
		}
	}
	return nil
}

func (c *conv) targets(where string, in []lTarget) ([]agentjob.Target, error) {
	var out []agentjob.Target
	for _, t := range in {
		k, ok, err := c.kind(where, t.Channel)
		if err != nil {
			return nil, err
		}
		if !ok {
			c.skip(where, "removed channel kind "+t.Channel)
			continue
		}
		out = append(out, agentjob.Target{Channel: k, Account: t.Account, Chat: t.Chat})
	}
	return out, nil
}

func (c *conv) outboundAndJobs() error {
	o := c.f.Outbound
	c.rt.Outbound = engine.OutboundSpec{PerHour: o.SendPerHour, Files: engine.OutboundFilesSpec{MaxMB: o.Files.MaxMB}}
	for _, d := range o.Files.Dirs {
		// v1 confines send_file to the tenant directory; legacy allowed absolute directories.
		if _, err := config.CleanRel(d); err != nil {
			c.skip("outbound.files.dirs", fmt.Sprintf("%q is outside the tenant directory, which v1 does not allow; move the files into the tenant directory and list it again", d))
			continue
		}
		c.rt.Outbound.Files.Dirs = append(c.rt.Outbound.Files.Dirs, d)
	}
	if o.SendPerHour == 0 {
		c.rt.Outbound.PerHour = legacySendPerHour
	}
	if len(o.Allow) > 0 || o.AllowOwners {
		c.skip("outbound.allow/allow_owners", "v1 allows proactive messages only to the alert destinations")
	}
	for i, j := range c.f.Jobs {
		where := fmt.Sprintf("jobs[%d]", i+1)
		if c.dropSet[j.Profile] {
			c.out.info = append(c.out.info, fmt.Sprintf("job %q: dropped (referenced dropped profile %s)", j.Name, j.Profile))
			continue
		}
		prof, ok := c.agent.Profiles[j.Profile]
		if !ok {
			return fmt.Errorf("%s: unknown profile %q", where, j.Profile)
		}
		if j.Kind != "" && j.Kind != "agent_prompt" {
			return fmt.Errorf("%s: unsupported job kind %q", where, j.Kind)
		}
		to, err := c.targets(where+".deliver_to", j.DeliverTo)
		if err != nil {
			return err
		}
		if len(j.DeliverTo) > 0 && len(to) == 0 {
			c.skip(where, fmt.Sprintf("job %q dropped: all deliver_to targets used removed channel kinds", j.Name))
			continue
		}
		for _, t := range to {
			if len(prof.Channels) > 0 && !slices.Contains(prof.Channels, t.Channel) {
				return fmt.Errorf("%s: deliver_to channel %q is not allowed on profile %q", where, t.Channel, j.Profile)
			}
		}
		job := agentjob.Job{Name: j.Name, Cron: j.Cron, Timezone: j.Timezone, Profile: core.ProfileID(j.Profile),
			Prompt: j.Prompt, DeliverTo: to, CatchupMinutes: 30}
		if job.Timezone == "" {
			job.Timezone = c.f.Timezone
		}
		if j.CatchupMinutes != nil {
			job.CatchupMinutes = *j.CatchupMinutes
		}
		c.rt.Jobs = append(c.rt.Jobs, job)
	}
	return nil
}

// dropped reports the known legacy settings that v1 has no place for.
func (c *conv) dropped() error {
	f := c.f
	for _, d := range []struct {
		name string
		set  bool
	}{
		{"execution", present(f.Execution)},
		{"demo", present(f.Demo)},
		{"consolidation", present(f.Consolidation)},
		{"guest_share_percent", f.GuestShare != 0},
	} {
		if d.set {
			c.skip(d.name, "no v1 equivalent")
		}
	}
	return nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// operatorKeyRef is the operator-vault reference for a built-in provider, for example
// OPERATOR_OPENCODE_GO for opencode-go.
func operatorKeyRef(provider string) string {
	return "OPERATOR_" + strings.ToUpper(strings.NewReplacer("-", "_", ".", "_").Replace(provider))
}

// replaceModels rewrites every "<old>/<model>" reference to "<new>/<default model>" for the
// --replace-provider mappings, dropping the duplicates the rewrite creates.
func (c *conv) replaceModels(profile string, models []string) []string {
	if len(c.opts.ReplaceProviders) == 0 {
		return models
	}
	out := make([]string, 0, len(models))
	for _, m := range models {
		prov, _, ok := strings.Cut(m, "/")
		if nw, hit := c.opts.ReplaceProviders[prov]; ok && hit {
			r := nw + "/" + providerDefaultModels[nw]
			c.replaced[prov] = true
			c.out.info = append(c.out.info, fmt.Sprintf("profile %s model %s: replaced by %s (--replace-provider %s=%s)", profile, m, r, prov, nw))
			m = r
		}
		if !slices.Contains(out, m) {
			out = append(out, m)
		}
	}
	return out
}

// providers maps the model providers and the customer-key vault entries.
func (c *conv) providers(customerKeys []string) error {
	refs := map[string]string{}
	for _, p := range customerKeys {
		r := keyRef(p)
		if r == legacyKeyRefPrefix {
			return fmt.Errorf("customer key provider %q has no usable reference name", p)
		}
		if other, dup := refs[r]; dup {
			return fmt.Errorf("customer key providers %q and %q map to the same vault reference", other, p)
		}
		refs[r] = p
	}
	names := make([]string, 0, len(c.f.Providers))
	for n := range c.f.Providers {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if nw, ok := c.opts.ReplaceProviders[n]; ok {
			// The old block (its endpoint and key) does not apply to the replacement: the new
			// provider uses its built-in operator key.
			c.replaced[n] = true
			c.out.info = append(c.out.info, fmt.Sprintf("providers.%s: replaced by built-in %s block (--replace-provider %s=%s)", n, nw, n, nw))
			continue
		}
		p := c.f.Providers[n]
		kind := p.Format
		if kind == "" {
			kind = n
		}
		if !slices.Contains(providerKinds, kind) {
			return fmt.Errorf("providers.%s: format must be one of %s", n, strings.Join(providerKinds, ", "))
		}
		spec := gateway.ProviderSpec{Kind: kind, BaseURL: p.BaseURL, SecretRef: p.Secret}
		if p.Secret == "" && !p.CustomerKey {
			// An empty legacy block meant "use the built-in operator key". v1 expresses that as
			// a reference into the operator vault, which only built-in (no base_url) providers read.
			if p.BaseURL != "" {
				return fmt.Errorf("providers.%s: base_url requires a secret or customer_key", n)
			}
			spec.SecretRef = operatorKeyRef(n)
		}
		if p.CustomerKey {
			if p.Secret != "" {
				return fmt.Errorf("providers.%s: secret and customer_key are mutually exclusive", n)
			}
			spec.SecretRef = keyRef(n)
		}
		if c.rt.Providers == nil {
			c.rt.Providers = map[string]gateway.ProviderSpec{}
		}
		c.rt.Providers[n] = spec
	}
	for _, old := range sortedKeys(c.replaced) {
		nw := c.opts.ReplaceProviders[old]
		if _, has := c.rt.Providers[nw]; has {
			continue
		}
		if c.rt.Providers == nil {
			c.rt.Providers = map[string]gateway.ProviderSpec{}
		}
		c.rt.Providers[nw] = gateway.ProviderSpec{Kind: nw, SecretRef: operatorKeyRef(nw)}
	}
	return c.implicitProviders()
}

// implicitProviders gives every built-in provider a profile model refers to, without the
// legacy agent.yaml declaring a block for it, the operator-key block the legacy engine
// resolved implicitly. Without it the v1 gateway has no credentials for that model.
func (c *conv) implicitProviders() error {
	names := make([]string, 0, len(c.agent.Profiles))
	for n := range c.agent.Profiles {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		for _, m := range c.agent.Profiles[n].Models {
			prov, _, ok := strings.Cut(m, "/")
			if !ok || !slices.Contains(providerKinds, prov) {
				continue
			}
			if _, has := c.rt.Providers[prov]; has {
				continue
			}
			if c.rt.Providers == nil {
				c.rt.Providers = map[string]gateway.ProviderSpec{}
			}
			c.rt.Providers[prov] = gateway.ProviderSpec{Kind: prov, SecretRef: operatorKeyRef(prov)}
			c.out.info = append(c.out.info, fmt.Sprintf("providers.%s: added built-in block with operator key %s (profile %s model %s used it implicitly)", prov, operatorKeyRef(prov), n, m))
		}
	}
	return nil
}
