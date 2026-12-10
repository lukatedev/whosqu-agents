package gateway

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/gateway/anthropic"
	"github.com/lukatedev/whosqu-agents/internal/gateway/gemini"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/gateway/openai"
	"github.com/lukatedev/whosqu-agents/internal/gateway/opencodego"
	"github.com/lukatedev/whosqu-agents/internal/gateway/responses"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type ProviderSpec struct {
	Kind, BaseURL, SecretRef string
}

type providerFactory struct {
	kind  string
	build func(string, string, *http.Client) ext.Provider
}

func (f providerFactory) Kind() string { return f.kind }

func (f providerFactory) New(_ context.Context, cfg ext.ProviderConfig) (ext.Provider, error) {
	return f.build(cfg.BaseURL, cfg.APIKey, nil), nil
}

// withClient returns the factory bound to the service's SSRF-guarded client.
func (f providerFactory) withClient(c *http.Client) ext.ProviderFactory {
	return boundFactory{f, c}
}

type boundFactory struct {
	providerFactory
	client *http.Client
}

func (f boundFactory) New(_ context.Context, cfg ext.ProviderConfig) (ext.Provider, error) {
	return f.build(cfg.BaseURL, cfg.APIKey, f.client), nil
}

type builtinProvider struct {
	factory      providerFactory
	secretRef    string
	probeBaseURL string
	probeHeaders func(string) http.Header
	searchPrice  int64
}

var builtinProviders = [...]builtinProvider{
	{
		factory:      providerFactory{"gemini", func(url, key string, c *http.Client) ext.Provider { return gemini.New(url, key, c) }},
		secretRef:    "GEMINI_API_KEY",
		probeBaseURL: gemini.BaseURL,
		probeHeaders: func(key string) http.Header { return http.Header{"X-Goog-Api-Key": {key}} },
		searchPrice:  14_000,
	},
	{
		factory:      providerFactory{"anthropic", func(url, key string, c *http.Client) ext.Provider { return anthropic.New(url, key, c) }},
		secretRef:    "ANTHROPIC_API_KEY",
		probeBaseURL: anthropic.BaseURL,
		probeHeaders: func(key string) http.Header {
			return http.Header{"X-Api-Key": {key}, "Anthropic-Version": {"2023-06-01"}}
		},
		searchPrice: 10_000,
	},
	{
		factory:      providerFactory{"openai", func(url, key string, c *http.Client) ext.Provider { return openai.New(url, key, c) }},
		secretRef:    "OPENAI_API_KEY",
		probeBaseURL: openai.BaseURL,
		probeHeaders: httpx.Bearer,
		searchPrice:  10_000,
	},
	{
		// The Responses protocol has no separate BYOK endpoint.
		factory:     providerFactory{"responses", func(url, key string, c *http.Client) ext.Provider { return responses.New(url, key, c) }},
		searchPrice: 10_000,
	},
	{
		factory:      providerFactory{"opencode-go", func(url, key string, c *http.Client) ext.Provider { return opencodego.New(url, key, c) }},
		secretRef:    "OPENCODE_GO_API_KEY",
		probeBaseURL: opencodego.BaseURL,
		probeHeaders: httpx.Bearer,
	},
}

// BuiltinFactories returns the built-in extension factories in registration order.
func BuiltinFactories() []ext.ProviderFactory {
	factories := make([]ext.ProviderFactory, 0, len(builtinProviders))
	for _, provider := range builtinProviders {
		factories = append(factories, provider.factory)
	}
	return factories
}

// KnownProviders returns the registered built-in provider names in registration order.
func KnownProviders() []string {
	names := make([]string, 0, len(builtinProviders))
	for _, provider := range builtinProviders {
		names = append(names, provider.factory.Kind())
	}
	return names
}

func lookupBuiltinProvider(name string) builtinProvider {
	for _, provider := range builtinProviders {
		if provider.factory.Kind() == name {
			return provider
		}
	}
	return builtinProvider{}
}

// ProviderSecretRef returns the tenant vault reference for a built-in BYOK provider.
func ProviderSecretRef(name string) (string, bool) {
	ref := lookupBuiltinProvider(name).secretRef
	return ref, ref != ""
}

// NewProviderKeyProbe creates a read-only request to a built-in BYOK provider's fixed endpoint.
func NewProviderKeyProbe(ctx context.Context, name, key string) (*http.Request, error) {
	provider := lookupBuiltinProvider(name)
	if provider.secretRef == "" {
		return nil, errors.New("unsupported provider")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, provider.probeBaseURL+"/models", nil)
	if err != nil {
		return nil, err
	}
	req.Header = provider.probeHeaders(key)
	return req, nil
}

// DefaultSearchPrice returns the per-query price for an unlisted model of the provider.
func DefaultSearchPrice(name string) int64 {
	return lookupBuiltinProvider(name).searchPrice
}

func (s *Service) provider(ctx context.Context, id core.Identity, name string) (ext.Provider, error) {
	spec, configured := s.providers[id.Tenant][name]
	if !configured || spec.SecretRef == "" || s.secrets == nil {
		return nil, &ext.ProviderError{Provider: name, NeverSent: true, Retryable: true, Err: errors.New("provider credentials unavailable")}
	}
	factory, ok := s.factories[spec.Kind]
	if !ok {
		return nil, &ext.ProviderError{Provider: name, NeverSent: true, Err: errors.New("unknown provider kind")}
	}
	purpose := ext.PurposeProviderCustom
	if builtin, ok := factory.(providerFactory); ok {
		if spec.BaseURL == "" {
			purpose = ext.PurposeProviderBuiltin
		}
		factory = builtin.withClient(s.client)
	}
	key, err := s.secrets.SecretFor(ctx, id.Tenant, purpose, spec.SecretRef)
	if err != nil || key == "" {
		return nil, &ext.ProviderError{Provider: name, NeverSent: true, Retryable: true, Err: errors.New("provider credentials unavailable")}
	}
	cfg := ext.ProviderConfig{Name: name, BaseURL: spec.BaseURL, APIKey: key}
	p, err := factory.New(ctx, cfg)
	if err != nil || p == nil {
		return nil, &ext.ProviderError{Provider: name, NeverSent: true, Err: errors.New("provider initialization failed")}
	}
	return p, nil
}

func splitModel(ref string) (provider, model string, ok bool) {
	provider, model, ok = strings.Cut(ref, "/")
	return provider, model, ok && provider != "" && model != ""
}

func validProviderSpec(spec ProviderSpec) bool {
	return spec.Kind != "" && spec.SecretRef != "" && (spec.BaseURL == "" || httpx.ValidateBaseURL(spec.BaseURL) == nil)
}

// ValidateProviderSpec reports why the gateway would reject spec as invalid provider
// configuration, or nil when it accepts it.
func ValidateProviderSpec(spec ProviderSpec) error {
	switch {
	case spec.Kind == "":
		return errors.New("kind is empty")
	case spec.SecretRef == "":
		return errors.New("secret reference is empty")
	case spec.BaseURL != "":
		if err := httpx.ValidateBaseURL(spec.BaseURL); err != nil {
			return fmt.Errorf("base_url: %w", err)
		}
	}
	return nil
}
