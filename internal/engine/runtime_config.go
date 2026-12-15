package engine

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"math"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/advisors"
	"github.com/lukatedev/whosqu-agents/internal/agentjob"
	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/limits"
	"github.com/lukatedev/whosqu-agents/internal/mcp"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/subagent"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ChannelSpec declares one channel instance in runtime.yaml.
type ChannelSpec struct {
	Type     string         `yaml:"type" json:"type"`
	Account  string         `yaml:"account" json:"account"`
	Disabled bool           `yaml:"disabled,omitempty" json:"disabled,omitempty"`
	Options  map[string]any `yaml:"options,omitempty" json:"options,omitempty"`
}

// RouteSpec declares one routing rule in runtime.yaml.
type RouteSpec struct {
	Match   string         `yaml:"match" json:"match"` // chat, group, sender, channel, default
	Channel string         `yaml:"channel,omitempty" json:"channel,omitempty"`
	Account string         `yaml:"account,omitempty" json:"account,omitempty"`
	Value   string         `yaml:"value,omitempty" json:"value,omitempty"`
	Profile core.ProfileID `yaml:"profile" json:"profile"`
}

// ContactSpec declares a configured owner, staff, customer, or approver identity.
type ContactSpec struct {
	Platform string `yaml:"platform" json:"platform"`
	ID       string `yaml:"id" json:"id"`
}

// BudgetSpec configures per-tenant monetary and token ceilings.
type BudgetSpec struct {
	DailyUSD            float64 `yaml:"daily_usd,omitempty" json:"daily_usd,omitempty"`
	MonthlyUSD          float64 `yaml:"monthly_usd,omitempty" json:"monthly_usd,omitempty"`
	DailyTokens         int64   `yaml:"daily_tokens,omitempty" json:"daily_tokens,omitempty"`
	MonthlyTokens       int64   `yaml:"monthly_tokens,omitempty" json:"monthly_tokens,omitempty"`
	OwnerReservePercent int     `yaml:"owner_reserve_percent,omitempty" json:"owner_reserve_percent,omitempty"`
	WarnPercent         int     `yaml:"warn_percent,omitempty" json:"warn_percent,omitempty"`
}

// RateSpec configures per-tenant admission rate limits.
type RateSpec struct {
	PerMinute int `yaml:"per_minute,omitempty" json:"per_minute,omitempty"`
	Burst     int `yaml:"burst,omitempty" json:"burst,omitempty"`
	BucketCap int `yaml:"bucket_cap,omitempty" json:"bucket_cap,omitempty"`
}

// AlertDestination is a direct chat that receives operator alerts and owner asks.
type AlertDestination struct {
	Channel string `yaml:"channel" json:"channel"`
	Account string `yaml:"account" json:"account"`
	Chat    string `yaml:"chat" json:"chat"`
}

// AlertsSpec configures operator alerts for a tenant.
type AlertsSpec struct {
	Destinations []AlertDestination `yaml:"destinations,omitempty" json:"destinations,omitempty"`
	QuietStart   string             `yaml:"quiet_start,omitempty" json:"quiet_start,omitempty"`
	QuietEnd     string             `yaml:"quiet_end,omitempty" json:"quiet_end,omitempty"`
}

// OutboundFilesSpec configures tenant-confined directories for send_file.
type OutboundFilesSpec struct {
	Dirs  []string `yaml:"dirs,omitempty" json:"dirs,omitempty"`
	MaxMB int      `yaml:"max_mb,omitempty" json:"max_mb,omitempty"`
}

// OutboundSpec configures send_message, send_file and send_options limits.
type OutboundSpec struct {
	Files      OutboundFilesSpec `yaml:"files,omitempty" json:"files,omitempty"`
	PerHour    int               `yaml:"per_hour,omitempty" json:"per_hour,omitempty"`
	CTADomains []string          `yaml:"cta_domains,omitempty" json:"cta_domains,omitempty"`
}

// ConsentSpec configures public-profile privacy consent prompts and Ley 1581
// opt-out/opt-in keywords.
type ConsentSpec struct {
	Enabled    bool     `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Version    string   `yaml:"version,omitempty" json:"version,omitempty"`
	NoticeFile string   `yaml:"notice_file,omitempty" json:"notice_file,omitempty"`
	Accept     []string `yaml:"accept,omitempty" json:"accept,omitempty"`
	OptOut     []string `yaml:"opt_out,omitempty" json:"opt_out,omitempty"`
	OptIn      []string `yaml:"opt_in,omitempty" json:"opt_in,omitempty"`
}

// HandoffSpec configures human takeover keywords (F-088).
type HandoffSpec struct {
	Enabled  bool     `yaml:"enabled,omitempty" json:"enabled,omitempty"`
	Keywords []string `yaml:"keywords,omitempty" json:"keywords,omitempty"`
}

// PriceSpec is an operator model price override in USD per million tokens,
// matching the legacy agent.yaml prices block.
type PriceSpec struct {
	Input  float64 `yaml:"input" json:"input"`
	Cached float64 `yaml:"cached,omitempty" json:"cached,omitempty"`
	Output float64 `yaml:"output" json:"output"`
}

// Default keywords compared after Keyword normalization.
var (
	DefaultOptOut = []string{
		"baja", "darme de baja", "dar de baja", "salir",
		"cancelar suscripcion", "stop", "no mas mensajes",
	}
	DefaultOptIn           = []string{"alta", "reanudar", "suscribirme"}
	DefaultHandoffKeywords = []string{
		"asesor", "humano", "persona",
		"hablar con una persona", "hablar con un asesor", "hablar con un humano",
	}
)

var (
	keywordAccents = strings.NewReplacer(
		"á", "a", "à", "a", "ä", "a", "â", "a",
		"é", "e", "è", "e", "ë", "e", "ê", "e",
		"í", "i", "ì", "i", "ï", "i", "î", "i",
		"ó", "o", "ò", "o", "ö", "o", "ô", "o",
		"ú", "u", "ù", "u", "ü", "u", "û", "u",
		"ñ", "n",
	)
	priceModelRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
)

// Keyword reduces a whole message to the form opt-out, opt-in, and handoff
// keywords are compared in: lower case, without accents, punctuation, or
// repeated spaces.
func Keyword(text string) string {
	text = keywordAccents.Replace(strings.ToLower(text))
	return strings.Join(strings.FieldsFunc(text, func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}), " ")
}

func normalizeKeywords(list, def []string) ([]string, error) {
	if len(list) == 0 {
		list = def
	}
	out := make([]string, 0, len(list))
	for _, w := range list {
		k := Keyword(w)
		if k == "" {
			return nil, fmt.Errorf("keyword %q has no letters", w)
		}
		if !slices.Contains(out, k) {
			out = append(out, k)
		}
	}
	return out, nil
}

// AdvisorSpec names one staff contact that can hold handoffs. Platform and ID
// are the same keys as a staff entry; the principal is resolved from the
// agent's contacts when a handoff starts.
type AdvisorSpec struct {
	Platform string   `yaml:"platform" json:"platform"`
	ID       string   `yaml:"id" json:"id"`
	Name     string   `yaml:"name,omitempty" json:"name,omitempty"`
	Tags     []string `yaml:"tags,omitempty" json:"tags,omitempty"`
	MaxOpen  int      `yaml:"max_open,omitempty" json:"max_open,omitempty"`
}

// AdvisorsSpec configures multi-advisor handoff routing. An empty list means
// off: handoffs are not assigned.
type AdvisorsSpec struct {
	Strategy string        `yaml:"strategy,omitempty" json:"strategy,omitempty"` // round_robin | least_open (default) | by_tag
	List     []AdvisorSpec `yaml:"list,omitempty" json:"list,omitempty"`
	// NoticeTemplate is an approved Cloud API template for the assignment notice
	// to an advisor reached on the Cloud API; its one body parameter is the
	// conversation id. Without it such advisors are told by push only.
	NoticeTemplate string `yaml:"notice_template,omitempty" json:"notice_template,omitempty"`
	NoticeLanguage string `yaml:"notice_language,omitempty" json:"notice_language,omitempty"`
}

// noticeTemplate is the Cloud API advisor notice for conv, or nil when none is configured.
func (a AdvisorsSpec) noticeTemplate(conv core.ConversationID) *core.Template {
	if a.NoticeTemplate == "" {
		return nil
	}
	lang := a.NoticeLanguage
	if lang == "" {
		lang = config.DefaultFollowUpTemplateLanguage
	}
	return &core.Template{Name: a.NoticeTemplate, Language: lang, Parameters: []string{string(conv)}}
}

// Enabled reports whether any advisor is configured.
func (a AdvisorsSpec) Enabled() bool { return len(a.List) > 0 }

const maxAdvisors = 50

// validate checks the advisors against the staff list of the same file: only a
// configured staff contact (never an owner or customer) can be an advisor.
func (c *RuntimeConfig) validateAdvisors() error {
	a := c.Advisors
	if len(a.List) == 0 {
		if a.Strategy != "" {
			return errors.New("runtime.yaml: advisors: strategy needs at least one advisor in list")
		}
		return nil
	}
	if _, err := advisors.ParseStrategy(a.Strategy); err != nil {
		return fmt.Errorf("runtime.yaml: advisors: %w", err)
	}
	if len(a.List) > maxAdvisors {
		return fmt.Errorf("runtime.yaml: advisors: at most %d advisors", maxAdvisors)
	}
	if tpl := a.noticeTemplate("c"); tpl != nil {
		if err := cloudapi.CheckTemplate(*tpl); err != nil {
			return fmt.Errorf("runtime.yaml: advisors: notice_template: %w", err)
		}
	} else if a.NoticeLanguage != "" {
		return errors.New("runtime.yaml: advisors: notice_language needs notice_template")
	}
	same := func(x ContactSpec, platform, id string) bool {
		return x.Platform == platform && strings.TrimSpace(x.ID) == id
	}
	seen := map[string]bool{}
	for i, adv := range a.List {
		platform, id := strings.TrimSpace(adv.Platform), strings.TrimSpace(adv.ID)
		if platform == "" || id == "" {
			return fmt.Errorf("runtime.yaml: advisors.list[%d]: platform and id are required", i)
		}
		if seen[platform+"\x00"+id] {
			return fmt.Errorf("runtime.yaml: advisors.list[%d]: duplicate advisor", i)
		}
		seen[platform+"\x00"+id] = true
		if slices.ContainsFunc(c.Owners, func(x ContactSpec) bool { return same(x, platform, id) }) ||
			!slices.ContainsFunc(c.Staff, func(x ContactSpec) bool { return same(x, platform, id) }) {
			return fmt.Errorf("runtime.yaml: advisors.list[%d]: only a configured staff contact can be an advisor", i)
		}
		if adv.MaxOpen < 0 || adv.MaxOpen > 1000 {
			return fmt.Errorf("runtime.yaml: advisors.list[%d]: max_open must be 0..1000", i)
		}
		if len(adv.Tags) > 10 {
			return fmt.Errorf("runtime.yaml: advisors.list[%d]: at most 10 tags", i)
		}
		for _, tag := range adv.Tags {
			if t := strings.TrimSpace(tag); t == "" || len(t) > 32 {
				return fmt.Errorf("runtime.yaml: advisors.list[%d]: tags need 1 to 32 characters", i)
			}
		}
	}
	return nil
}

// PriceGuardSpec configures catalog files parsed by priceguard.
type PriceGuardSpec struct {
	Sources []string `yaml:"sources,omitempty" json:"sources,omitempty"`
}

// EmbeddingsSpec configures local or hosted embeddings for memory and RAG.
type EmbeddingsSpec struct {
	Kind  string `yaml:"kind,omitempty" json:"kind,omitempty"` // local | hosted
	Model string `yaml:"model,omitempty" json:"model,omitempty"`
	Dim   int    `yaml:"dim,omitempty" json:"dim,omitempty"`
}

// DebounceSpec configures inbound message coalescing.
type DebounceSpec struct {
	Delay   time.Duration `yaml:"delay,omitempty" json:"delay,omitempty"`
	MaxHold time.Duration `yaml:"max_hold,omitempty" json:"max_hold,omitempty"`
}

// MemorySpec configures context, compaction, retention, and backfill settings.
type MemorySpec struct {
	AuditDays        int           `yaml:"audit_days,omitempty" json:"audit_days,omitempty"`
	IdleReset        time.Duration `yaml:"idle_reset,omitempty" json:"idle_reset,omitempty"`
	DailyReset       bool          `yaml:"daily_reset,omitempty" json:"daily_reset,omitempty"`
	ResetHour        int           `yaml:"reset_hour,omitempty" json:"reset_hour,omitempty"`
	KeepTurns        int           `yaml:"keep_turns,omitempty" json:"keep_turns,omitempty"`
	MaxContextTokens int           `yaml:"max_context_tokens,omitempty" json:"max_context_tokens,omitempty"`
	MaxOutputTokens  int           `yaml:"max_output_tokens,omitempty" json:"max_output_tokens,omitempty"`
	MaxModelCalls    int           `yaml:"max_model_calls,omitempty" json:"max_model_calls,omitempty"`
	BackfillInterval time.Duration `yaml:"backfill_interval,omitempty" json:"backfill_interval,omitempty"`
}

// RuntimeConfig holds the optional operational configuration of one tenant
// stored in agents/<tenant>/runtime.yaml and strictly decoded through the
// tenant's os.Root.
type RuntimeConfig struct {
	Paused         bool                            `yaml:"paused,omitempty" json:"paused,omitempty"`
	Development    bool                            `yaml:"development,omitempty" json:"development,omitempty"`
	Channels       []ChannelSpec                   `yaml:"channels,omitempty" json:"channels,omitempty"`
	Routes         []RouteSpec                     `yaml:"routes,omitempty" json:"routes,omitempty"`
	Owners         []ContactSpec                   `yaml:"owners,omitempty" json:"owners,omitempty"`
	Staff          []ContactSpec                   `yaml:"staff,omitempty" json:"staff,omitempty"`
	Customers      []ContactSpec                   `yaml:"customers,omitempty" json:"customers,omitempty"`
	Approvers      []ContactSpec                   `yaml:"approvers,omitempty" json:"approvers,omitempty"`
	Providers      map[string]gateway.ProviderSpec `yaml:"providers,omitempty" json:"providers,omitempty"`
	Budget         BudgetSpec                      `yaml:"budget,omitempty" json:"budget,omitempty"`
	Rates          RateSpec                        `yaml:"rates,omitempty" json:"rates,omitempty"`
	Alerts         *AlertsSpec                     `yaml:"alerts,omitempty" json:"alerts,omitempty"`
	MCP            map[string]mcp.Server           `yaml:"mcp,omitempty" json:"mcp,omitempty"`
	Outbound       OutboundSpec                    `yaml:"outbound,omitempty" json:"outbound,omitempty"`
	Jobs           []agentjob.Job                  `yaml:"jobs,omitempty" json:"jobs,omitempty"`
	Consent        ConsentSpec                     `yaml:"consent,omitempty" json:"consent,omitempty"`
	Handoff        HandoffSpec                     `yaml:"handoff,omitempty" json:"handoff,omitempty"`
	Advisors       AdvisorsSpec                    `yaml:"advisors,omitempty" json:"advisors,omitempty"`
	Prices         map[string]PriceSpec            `yaml:"prices,omitempty" json:"prices,omitempty"`
	RetentionDays  int                             `yaml:"retention_days,omitempty" json:"retention_days,omitempty"`
	PriceGuard     PriceGuardSpec                  `yaml:"price_guard,omitempty" json:"price_guard,omitempty"`
	Embeddings     EmbeddingsSpec                  `yaml:"embeddings,omitempty" json:"embeddings,omitempty"`
	Debounce       DebounceSpec                    `yaml:"debounce,omitempty" json:"debounce,omitempty"`
	Memory         MemorySpec                      `yaml:"memory,omitempty" json:"memory,omitempty"`
	Subagent       subagent.Limits                 `yaml:"subagent,omitempty" json:"subagent,omitempty"`
	SearXNGURL     string                          `yaml:"searxng_url,omitempty" json:"searxng_url,omitempty"`
	SearchFallback *bool                           `yaml:"search_fallback,omitempty" json:"search_fallback,omitempty"`
	WhatsApp       *WhatsAppSpec                   `yaml:"whatsapp,omitempty" json:"whatsapp,omitempty"`
}

// LoadRuntime reads and strictly validates agents/<id>/runtime.yaml through the
// tenant root. A missing file returns safe defaults.
func LoadRuntime(home config.Home, id core.TenantID) (RuntimeConfig, error) {
	b, err := home.ReadTenantFile(id, "runtime.yaml")
	if errors.Is(err, fs.ErrNotExist) {
		return DefaultRuntimeConfig(), nil
	}
	if err != nil {
		return RuntimeConfig{}, err
	}
	return ParseRuntime(b)
}

// DefaultRuntimeConfig returns safe default operational settings.
func DefaultRuntimeConfig() RuntimeConfig {
	return RuntimeConfig{
		Rates: RateSpec{PerMinute: 30, Burst: 10, BucketCap: 4096},
		Budget: BudgetSpec{
			OwnerReservePercent: budget.DefaultOwnerReservePercent,
			WarnPercent:         80,
		},
		Memory: MemorySpec{
			AuditDays:        90,
			MaxContextTokens: 32_000,
			MaxOutputTokens:  1024,
			MaxModelCalls:    8,
		},
		Outbound: OutboundSpec{
			Files:   OutboundFilesSpec{MaxMB: 15},
			PerHour: 10,
		},
	}
}

// ParseRuntime strictly decodes and validates runtime.yaml bytes.
func ParseRuntime(data []byte) (RuntimeConfig, error) {
	if err := config.CheckText(string(data)); err != nil {
		return RuntimeConfig{}, fmt.Errorf("runtime.yaml: %w", err)
	}
	cfg := DefaultRuntimeConfig()
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return RuntimeConfig{}, fmt.Errorf("runtime.yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return RuntimeConfig{}, errors.New("runtime.yaml: must contain exactly one document")
	}
	if err := cfg.Validate(); err != nil {
		return RuntimeConfig{}, err
	}
	return cfg, nil
}

// Validate checks invariants on RuntimeConfig.
func (c *RuntimeConfig) Validate() error {
	if !(c.Budget.DailyUSD >= 0 && c.Budget.DailyUSD <= 1e9) || !(c.Budget.MonthlyUSD >= 0 && c.Budget.MonthlyUSD <= 1e9) {
		return errors.New("runtime.yaml: budget USD ceilings must be finite and between 0 and 1e9")
	}
	if c.Budget.DailyTokens < 0 || c.Budget.MonthlyTokens < 0 {
		return errors.New("runtime.yaml: budget ceilings cannot be negative")
	}
	if c.Budget.OwnerReservePercent < 0 || c.Budget.OwnerReservePercent > 90 {
		return errors.New("runtime.yaml: owner_reserve_percent must be 0..90")
	}
	if c.Budget.OwnerReservePercent == 0 {
		c.Budget.OwnerReservePercent = budget.DefaultOwnerReservePercent
	}
	if c.Budget.WarnPercent <= 0 {
		c.Budget.WarnPercent = 80
	}
	if c.Memory.AuditDays <= 0 {
		c.Memory.AuditDays = 90
	}
	if c.Memory.MaxContextTokens <= 0 {
		c.Memory.MaxContextTokens = 32_000
	}
	if c.Memory.MaxModelCalls <= 0 {
		c.Memory.MaxModelCalls = 8
	}
	for _, dir := range c.Outbound.Files.Dirs {
		if _, err := config.CleanRel(dir); err != nil {
			return fmt.Errorf("runtime.yaml: outbound.files.dirs %q: %w", dir, err)
		}
	}
	for _, dom := range c.Outbound.CTADomains {
		d := strings.TrimSpace(dom)
		if d == "" || strings.ContainsAny(d, ":/ \t\r\n") {
			return fmt.Errorf("runtime.yaml: outbound.cta_domains %q: invalid domain", dom)
		}
	}
	for _, src := range c.PriceGuard.Sources {
		if _, err := config.CleanRel(src); err != nil {
			return fmt.Errorf("runtime.yaml: price_guard.sources %q: %w", src, err)
		}
	}
	for name, srv := range c.MCP {
		if err := srv.Validate(name); err != nil {
			return fmt.Errorf("runtime.yaml: %w", err)
		}
	}
	for _, r := range c.Routes {
		switch router.MatchKind(r.Match) {
		case router.MatchChat, router.MatchGroup, router.MatchSender, router.MatchChannel, router.MatchDefault:
		default:
			return fmt.Errorf("runtime.yaml: invalid route match %q", r.Match)
		}
	}
	if c.RetentionDays < 0 {
		return errors.New("runtime.yaml: retention_days cannot be negative")
	}
	if c.Consent.Enabled {
		if strings.TrimSpace(c.Consent.Version) == "" {
			return errors.New("runtime.yaml: consent.version is required when consent.enabled is true")
		}
		var err error
		if c.Consent.OptOut, err = normalizeKeywords(c.Consent.OptOut, DefaultOptOut); err != nil {
			return fmt.Errorf("runtime.yaml: consent.opt_out: %w", err)
		}
		if c.Consent.OptIn, err = normalizeKeywords(c.Consent.OptIn, DefaultOptIn); err != nil {
			return fmt.Errorf("runtime.yaml: consent.opt_in: %w", err)
		}
		for _, w := range c.Consent.OptIn {
			if slices.Contains(c.Consent.OptOut, w) {
				return fmt.Errorf("runtime.yaml: consent: %q is both an opt-out and an opt-in keyword", w)
			}
		}
	} else if len(c.Consent.OptOut) > 0 || len(c.Consent.OptIn) > 0 {
		return errors.New("runtime.yaml: consent: opt_out and opt_in need enabled: true")
	}
	if c.Handoff.Enabled {
		var err error
		if c.Handoff.Keywords, err = normalizeKeywords(c.Handoff.Keywords, DefaultHandoffKeywords); err != nil {
			return fmt.Errorf("runtime.yaml: handoff.keywords: %w", err)
		}
	} else if len(c.Handoff.Keywords) > 0 {
		return errors.New("runtime.yaml: handoff: keywords need enabled: true")
	}
	if err := c.validateAdvisors(); err != nil {
		return err
	}
	for model, p := range c.Prices {
		if !priceModelRef.MatchString(model) {
			return fmt.Errorf("runtime.yaml: prices: %q must be provider/model", model)
		}
		for _, v := range []float64{p.Input, p.Cached, p.Output} {
			if !(v >= 0 && v <= 1e6) {
				return fmt.Errorf("runtime.yaml: prices.%s: invalid amount", model)
			}
		}
		if p.Cached > p.Input {
			return fmt.Errorf("runtime.yaml: prices.%s: cached rate cannot exceed input rate", model)
		}
	}
	if c.Alerts != nil && len(c.Alerts.Destinations) == 0 {
		c.Alerts = nil
	}
	if err := c.validateWhatsApp(); err != nil {
		return err
	}
	return nil
}

// Validate checks a new embeddings block. Loading stays lenient: an incomplete
// block from an older configuration only turns embeddings off, with a warning.
func (s EmbeddingsSpec) Validate() error {
	hosted := s.Kind == "" || s.Kind == "hosted"
	switch {
	case !hosted && s.Kind != "local":
		return fmt.Errorf("runtime.yaml: embeddings.kind %q must be local or hosted", s.Kind)
	case strings.TrimSpace(s.Model) == "" || s.Dim <= 0:
		return errors.New("runtime.yaml: embeddings needs a model and a dim above zero")
	case hosted && !priceModelRef.MatchString(s.Model):
		return fmt.Errorf("runtime.yaml: embeddings.model %q must be provider/model", s.Model)
	}
	return nil
}

// DefaultEmbeddingsEnv names the embedding model, as MODEL:DIM, of every agent
// whose runtime.yaml does not configure one. Unset keeps embeddings optional.
const DefaultEmbeddingsEnv = "WHOSQU_DEFAULT_EMBEDDINGS"

// DefaultEmbeddings reads DefaultEmbeddingsEnv. The zero value means no default.
func DefaultEmbeddings() (EmbeddingsSpec, error) {
	raw := os.Getenv(DefaultEmbeddingsEnv)
	if raw == "" {
		return EmbeddingsSpec{}, nil
	}
	i := strings.LastIndexByte(raw, ':')
	if i < 0 {
		return EmbeddingsSpec{}, fmt.Errorf("%s must be MODEL:DIM", DefaultEmbeddingsEnv)
	}
	dim, err := strconv.Atoi(raw[i+1:])
	if err != nil {
		return EmbeddingsSpec{}, fmt.Errorf("%s must be MODEL:DIM", DefaultEmbeddingsEnv)
	}
	spec := EmbeddingsSpec{Kind: "local", Model: raw[:i], Dim: dim}
	if strings.Contains(spec.Model, "/") {
		spec.Kind = "hosted"
	}
	if err := spec.Validate(); err != nil {
		return EmbeddingsSpec{}, fmt.Errorf("%s: %w", DefaultEmbeddingsEnv, err)
	}
	return spec, nil
}

// Or returns s, or def when s is empty. An incomplete block is kept, so texts
// never go to a provider the agent did not choose.
func (s EmbeddingsSpec) Or(def EmbeddingsSpec) EmbeddingsSpec {
	if s == (EmbeddingsSpec{}) {
		return def
	}
	return s
}

// MergedPrices merges operator model price overrides over gateway.DefaultPrices.
// PriceSpec amounts are USD per million tokens; gateway.Price uses micro-USD per
// million tokens.
func (c RuntimeConfig) MergedPrices() map[string]gateway.Price {
	out := maps.Clone(gateway.DefaultPrices())
	for model, p := range c.Prices {
		price, known := out[model]
		if !known {
			price.Date = gateway.DefaultPriceDate
			provider, _, _ := strings.Cut(model, "/")
			price.Search = gateway.DefaultSearchPrice(provider)
		}
		price.Input = int64(math.Round(p.Input * 1_000_000))
		price.CachedInput = int64(math.Round(p.Cached * 1_000_000))
		price.Output = int64(math.Round(p.Output * 1_000_000))
		out[model] = price
	}
	return out
}

// RouterConfig builds a router.Config from the tenant config and RuntimeConfig.
func (c RuntimeConfig) RouterConfig(tenant core.TenantID, profiles map[core.ProfileID]core.Profile) *router.Config {
	toRefs := func(in []ContactSpec) []router.ContactRef {
		out := make([]router.ContactRef, len(in))
		for i, x := range in {
			out[i] = router.ContactRef{Platform: x.Platform, ID: x.ID}
		}
		return out
	}
	routes := make([]router.Route, len(c.Routes))
	for i, r := range c.Routes {
		routes[i] = router.Route{
			Kind:    router.MatchKind(r.Match),
			Channel: r.Channel,
			Account: r.Account,
			Value:   r.Value,
			Profile: r.Profile,
		}
	}
	return &router.Config{
		Tenant:    tenant,
		Profiles:  profiles,
		Routes:    routes,
		Owners:    toRefs(c.Owners),
		Staff:     toRefs(c.Staff),
		Customers: toRefs(c.Customers),
		Approvers: toRefs(c.Approvers),
	}
}

// RateConfig builds a limits.RateConfig from RateSpec.
func (c RuntimeConfig) RateConfig() limits.RateConfig {
	pm := c.Rates.PerMinute
	if pm <= 0 {
		pm = 30
	}
	burst := c.Rates.Burst
	if burst <= 0 {
		burst = 10
	}
	ps := float64(pm) / 60.0
	return limits.RateConfig{
		Principal: limits.Rate{PerSecond: ps, Burst: burst},
		Chat:      limits.Rate{PerSecond: ps * 2, Burst: burst * 2},
		Profile:   limits.Rate{PerSecond: ps * 4, Burst: burst * 4},
		Tenant:    limits.Rate{PerSecond: ps * 8, Burst: burst * 8},
		BucketCap: c.Rates.BucketCap,
	}
}

// BudgetConfig builds a budget.Config from BudgetSpec and host daily cap.
func (c RuntimeConfig) BudgetConfig(hostDailyMicroUSD int64) budget.Config {
	return budget.Config{
		Daily: budget.Amount{
			Tokens:   c.Budget.DailyTokens,
			MicroUSD: int64(c.Budget.DailyUSD * 1_000_000),
		},
		Monthly: budget.Amount{
			Tokens:   c.Budget.MonthlyTokens,
			MicroUSD: int64(c.Budget.MonthlyUSD * 1_000_000),
		},
		HostDailyMicroUSD:   hostDailyMicroUSD,
		OwnerReservePercent: c.Budget.OwnerReservePercent,
	}
}

// OutboundChats returns the operator-allowlisted chats for a channel (e.g.
// alert destinations and owner refs) for reply-only channel exceptions.
func (c RuntimeConfig) OutboundChats(ch ChannelSpec) []string {
	var out []string
	if c.Alerts != nil {
		for _, d := range c.Alerts.Destinations {
			if d.Channel == ch.Type && (d.Account == "" || d.Account == ch.Account) && d.Chat != "" {
				if !slices.Contains(out, d.Chat) {
					out = append(out, d.Chat)
				}
			}
		}
	}
	return out
}

// DisableSearchFallback reports whether SearchFallback was explicitly set to false.
func (c RuntimeConfig) DisableSearchFallback() bool {
	return c.SearchFallback != nil && !*c.SearchFallback
}

// channelSpecEqual reports whether two channel specs have identical connection
// settings so reload can preserve a live wa-bridge channel without dropping it.
func channelSpecEqual(a, b ChannelSpec) bool {
	if a.Type != b.Type || a.Account != b.Account || a.Disabled != b.Disabled || len(a.Options) != len(b.Options) {
		return false
	}
	for k, va := range a.Options {
		vb, ok := b.Options[k]
		if !ok || fmt.Sprint(va) != fmt.Sprint(vb) {
			return false
		}
	}
	return true
}

// IsOwnerChannelAllowed checks whether a channel/account is listed on any alert destination.
func (c RuntimeConfig) IsAlertDestination(channel, account, chat string) bool {
	if c.Alerts == nil {
		return false
	}
	for _, d := range c.Alerts.Destinations {
		if d.Channel == channel && d.Account == account && strings.EqualFold(d.Chat, chat) {
			return true
		}
	}
	return false
}
