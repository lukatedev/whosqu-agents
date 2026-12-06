package ext

import (
	"context"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ProviderError represents a structured failure from an upstream model or embedding provider.
type ProviderError struct {
	Provider  string
	Status    int
	Retryable bool
	NeverSent bool // true on DNS/dial/TLS errors before write -> release full budget
	Err       error
}

// Error implements error.
func (e *ProviderError) Error() string {
	if e == nil {
		return "<nil>"
	}
	if e.Status > 0 {
		return fmt.Sprintf("provider %s (status %d): %v", e.Provider, e.Status, e.Err)
	}
	return fmt.Sprintf("provider %s: %v", e.Provider, e.Err)
}

// Unwrap exposes the underlying cause for errors.Is / errors.As.
func (e *ProviderError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.Err
}

// Source represents a web or grounding citation returned by a model.
// Sources are always untrusted and taint the active turn.
type Source struct {
	Title string `json:"title,omitempty"`
	URL   string `json:"url"`
}

// ModelRequest carries a single turn generation request to a Provider or Gateway.
type ModelRequest struct {
	Identity        core.Identity
	Purpose         string
	Models          []string
	SystemStatic    string // cacheable prefix (system + rules + static template) for prompt caching
	SystemDynamic   string // per-turn memory/docs placed after cache boundary
	Messages        []core.Message
	Tools           []core.ToolDef // sorted, immutable
	MaxOutputTokens int
	Grounding       bool
	Thinking        string
	Timeout         time.Duration // configurable per profile
}

// ModelResponse is the normalized result of a single generation call.
type ModelResponse struct {
	Model         string
	Message       core.Message
	Usage         core.Usage // OutputTokens excludes ThinkingTokens
	Sources       []Source   // always untrusted; taints turn
	Truncated     bool       // loop MUST inspect and refuse partial tool execution
	SearchQueries int
}

// EmbedRequest carries a batch embedding request to a Gateway.
type EmbedRequest struct {
	Identity core.Identity
	Model    string
	Query    bool
	Texts    []string
	Timeout  time.Duration
}

// EmbedResponse is the normalized result of a batch embedding call.
type EmbedResponse struct {
	Model   string
	Dim     int
	Vectors [][]float32
	Usage   core.Usage
}

// Provider executes model generation against one LLM backend.
type Provider interface {
	Name() string
	Generate(ctx context.Context, req ModelRequest) (ModelResponse, error)
}

// ProviderConfig supplies provider instantiation settings.
type ProviderConfig struct {
	Name    string
	BaseURL string
	APIKey  string
	Options map[string]any
}

// ProviderFactory constructs a named Provider implementation.
type ProviderFactory interface {
	Kind() string
	New(ctx context.Context, cfg ProviderConfig) (Provider, error)
}

// Embedder computes dense vector embeddings for retrieval and indexing.
type Embedder interface {
	Model() string
	Dim() int
	Embed(ctx context.Context, id core.Identity, query bool, texts []string) ([][]float32, error)
}

// EmbedderConfig supplies embedder instantiation settings.
type EmbedderConfig struct {
	Kind    string
	Model   string
	Socket  string
	Options map[string]any
}

// EmbedderFactory constructs a named Embedder implementation.
type EmbedderFactory interface {
	Kind() string
	New(ctx context.Context, cfg EmbedderConfig) (Embedder, error)
}

// Gateway routes model generation and embedding requests with fallback, pricing, and budgets.
type Gateway interface {
	Generate(ctx context.Context, req ModelRequest) (ModelResponse, error)
	Embed(ctx context.Context, req EmbedRequest) (EmbedResponse, error)
}
