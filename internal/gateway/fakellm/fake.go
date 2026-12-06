// Package fakellm provides a scripted in-process model provider for other P2 tests.
package fakellm

import (
	"context"
	"sync"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type Provider struct {
	ProviderName string
	Reply        func(context.Context, ext.ModelRequest) (ext.ModelResponse, error)

	mu    sync.Mutex
	calls []ext.ModelRequest
}

func (p *Provider) Name() string { return p.ProviderName }

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	event := ext.Event{ModelReq: &req}
	p.mu.Lock()
	p.calls = append(p.calls, *event.Clone().ModelReq)
	p.mu.Unlock()
	if p.Reply == nil {
		return ext.ModelResponse{}, &ext.ProviderError{Provider: p.Name(), NeverSent: true}
	}
	return p.Reply(ctx, req)
}

func (p *Provider) Calls() []ext.ModelRequest {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]ext.ModelRequest, 0, len(p.calls))
	for _, req := range p.calls {
		event := ext.Event{ModelReq: &req}
		out = append(out, *event.Clone().ModelReq)
	}
	return out
}
