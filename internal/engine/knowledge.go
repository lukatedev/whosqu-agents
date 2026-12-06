package engine

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var ErrKBUnavailable = errors.New("engine: knowledge base unavailable")

// KnowledgeBase returns the tenant index and its owner profiles. The caller
// must hold release until the operation finishes.
func (e *Engine) KnowledgeBase(ctx context.Context, tenant core.TenantID) (*rag.DB, []core.Profile, func(), error) {
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return nil, nil, nil, err
	}
	if rt.rag == nil {
		release()
		return nil, nil, nil, ErrKBUnavailable
	}
	var owners []core.Profile
	for _, pc := range rt.tCfg.Profiles {
		p := pc.Profile
		if p.Kind == core.ProfileOwner {
			p.Collections = slices.Clone(p.Collections)
			owners = append(owners, p)
		}
	}
	slices.SortFunc(owners, func(a, b core.Profile) int { return strings.Compare(string(a.ID), string(b.ID)) })
	return rt.rag, owners, release, nil
}
