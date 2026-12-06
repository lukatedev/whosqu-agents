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

// BuiltinFactories returns the built-in extension factories in registration order.
func BuiltinFactories() []ext.ProviderFactory {
	// Map entries and public registration share the same constructors.
	return []ext.ProviderFactory{
		providerFactory{"gemini", func(url, key string, c *http.Client) ext.Provider { return gemini.New(url, key, c) }},
		providerFactory{"anthropic", func(url, key string, c *http.Client) ext.Provider { return anthropic.New(url, key, c) }},
		providerFactory{"openai", func(url, key string, c *http.Client) ext.Provider { return openai.New(url, key, c) }},
		providerFactory{"responses", func(url, key string, c *http.Client) ext.Provider { return responses.New(url, key, c) }},
		providerFactory{"opencode-go", func(url, key string, c *http.Client) ext.Provider { return opencodego.New(url, key, c) }},
	}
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
