package scheduler

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// CatalogTagConfig configures the KindCatalogTag scheduler handler for one tenant.
type CatalogTagConfig struct {
	Tenant core.TenantID
	Policy config.CatalogAutotag
	// Run tags the untagged images of the catalog with the job identity.
	Run   func(ctx context.Context, id core.Identity) (catmedia.TagReport, error)
	Audit audit.Logger
	Now   func() time.Time
}

// CatalogTagHandler returns a scheduler Handler for KindCatalogTag. A disabled
// policy does nothing, so no image reaches a model unless the owner opted in.
func CatalogTagHandler(cfg CatalogTagConfig) (Handler, error) {
	if cfg.Run == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: catalog tagging requires a runner and a valid tenant")
	}
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return func(ctx context.Context, jobID core.Identity, _ Job) error {
		if !cfg.Policy.Enabled {
			return nil
		}
		rep, err := cfg.Run(ctx, jobID)
		if err != nil {
			return fmt.Errorf("scheduler: catalog tagging: %w", err)
		}
		if rep.Tagged == 0 && len(rep.Videos) == 0 && rep.Failed == 0 {
			return nil
		}
		id := core.Identity{Tenant: cfg.Tenant, Principal: jobID.Principal, Trust: core.TrustUntrusted, Origin: core.OriginJob, Turn: jobID.Turn}
		return cfg.Audit.Record(ctx, audit.Event{At: cfg.Now(), Identity: id, Stage: "catalog_tag", Decision: core.Allow,
			Reason: fmt.Sprintf("tagged %d, failed %d, videos skipped %d", rep.Tagged, rep.Failed, len(rep.Videos))})
	}, nil
}
