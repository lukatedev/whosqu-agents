// Package opencodego implements the OpenCode Go API.
package opencodego

import (
	"context"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/gateway/anthropic"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/gateway/openai"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const BaseURL = "https://opencode.ai/zen/go/v1"

type Provider struct {
	base, key string
	client    *http.Client
}

func New(baseURL, key string, client *http.Client) *Provider {
	if baseURL == "" {
		baseURL = BaseURL
	}
	return &Provider{base: baseURL, key: key, client: client}
}

func (*Provider) Name() string { return "opencode-go" }

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	model, err := httpx.Model(req.Models, p.Name())
	if err != nil {
		return ext.ModelResponse{}, err
	}
	req.Models = []string{model}
	var backend ext.Provider
	if strings.HasPrefix(model, "minimax-") {
		backend = anthropic.New(p.base, p.key, p.client)
	} else {
		reasoning := "reasoning_effort"
		if strings.HasPrefix(model, "deepseek-") || strings.HasPrefix(model, "glm-") {
			reasoning = "thinking"
		}
		backend = openai.NewCompatible(p.Name(), p.base, p.key, p.client, true, reasoning)
	}
	response, err := backend.Generate(ctx, req)
	if pe, ok := err.(*ext.ProviderError); ok && pe.Provider != p.Name() {
		failure := *pe
		failure.Provider = p.Name()
		err = &failure
	}
	return response, err
}

var _ ext.Provider = (*Provider)(nil)
