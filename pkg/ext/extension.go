package ext

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Services exposes core engine seams to compile-time Extensions during startup wiring.
type Services struct {
	Store     Store
	Secrets   TenantSecretResolver
	Gateway   Gateway
	Approvals ApprovalGate
	Outbox    OutboxProgress
	Branding  BrandingProvider
	Plans     PlanCatalog
}

// Parts contains the components registered by an Extension into the engine.
type Parts struct {
	Tools           []core.Tool
	Hooks           []Hook
	Providers       []ProviderFactory
	Channels        []ChannelFactory
	Embedders       []EmbedderFactory
	TemplateSources []TemplateSource
	SubjectHandlers []SubjectHandler
}

// Extension is a compile-time Go extension hook invoked during engine assembly.
type Extension func(ctx context.Context, s Services) (Parts, error)

// ToolFactory constructs a set of tools given engine Services.
type ToolFactory interface {
	NewTools(ctx context.Context, s Services) ([]core.Tool, error)
}

// TemplateManifest represents a single raw template bundle loaded from a TemplateSource.
type TemplateManifest struct {
	ID          string            `json:"id" yaml:"id"`
	Name        string            `json:"name" yaml:"name"`
	Description string            `json:"description,omitempty" yaml:"description,omitempty"`
	Version     string            `json:"version,omitempty" yaml:"version,omitempty"`
	Source      string            `json:"source,omitempty" yaml:"source,omitempty"`
	RawYAML     []byte            `json:"-" yaml:"-"`
	Files       map[string][]byte `json:"-" yaml:"-"`
}

// TemplateSource loads hot-reloadable YAML+Markdown agent templates.
type TemplateSource interface {
	LoadAll(ctx context.Context) ([]TemplateManifest, error)
}

// PlanSpec defines commercial or operational quota ceilings for a tenant plan.
type PlanSpec struct {
	Name                string `json:"name" yaml:"name"`
	DailyAIRequests     int    `json:"daily_ai_requests" yaml:"daily_ai_requests"`
	DailyToolCalls      int    `json:"daily_tool_calls" yaml:"daily_tool_calls"`
	DailyCostMicroUSD   int64  `json:"daily_cost_micro_usd" yaml:"daily_cost_micro_usd"`
	GuestSharePercent   int    `json:"guest_share_percent" yaml:"guest_share_percent"`
	OwnerReservePercent int    `json:"owner_reserve_percent" yaml:"owner_reserve_percent"`
	DBMaxMB             int    `json:"db_max_mb" yaml:"db_max_mb"`
	MediaMaxMB          int    `json:"media_max_mb" yaml:"media_max_mb"`
	MaxProfiles         int    `json:"max_profiles" yaml:"max_profiles"`
}

// PlanCatalog provides named plan specifications.
type PlanCatalog interface {
	Get(name string) (PlanSpec, bool)
	All() []PlanSpec
}

// Theme defines panel branding styling tokens.
type Theme struct {
	AccentColor string `json:"accent_color,omitempty"`
	LogoText    string `json:"logo_text,omitempty"`
	SupportURL  string `json:"support_url,omitempty"`
}

// BrandingProvider supplies edition-specific UI copy, default notices, and theme settings.
type BrandingProvider interface {
	BrandName() string
	DefaultNotice(lang string) string
	PanelTheme() Theme
}

// RichTheme extends Theme with secondary accent and inline SVG logo mark for
// editions that customize the control panel beyond BrandingProvider.PanelTheme.
type RichTheme struct {
	AccentColor          string `json:"accent_color,omitempty"`
	SecondaryAccentColor string `json:"secondary_accent_color,omitempty"`
	LogoSVG              string `json:"logo_svg,omitempty"`
}

// RichBrandingProvider is an optional interface implemented by BrandingProvider
// implementations that supply secondary accent colors and an inline SVG logo.
type RichBrandingProvider interface {
	BrandingProvider
	RichPanelTheme() RichTheme
}
