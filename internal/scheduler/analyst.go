package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// AnalystConfig configures the KindSalesAnalyst scheduler handler for one tenant.
type AnalystConfig struct {
	DB     *sql.DB
	Tenant core.TenantID
	Policy config.Analyst
	// Location is the agent time zone; the report covers the local day so far.
	Location *time.Location
	Audit    audit.Logger
	Now      func() time.Time
}

// AnalystHandler returns a scheduler Handler for KindSalesAnalyst. It computes
// the deterministic metrics of the local day (no model call, no message text)
// and stores one row per day: a second run of the same day stores nothing.
func AnalystHandler(cfg AnalystConfig) (Handler, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: sales analyst requires database and valid tenant")
	}
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("scheduler: sales analyst invalid policy: %w", err)
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return func(ctx context.Context, jobID core.Identity, _ Job) error {
		if !cfg.Policy.Enabled {
			return nil
		}
		now := cfg.Now()
		local := now.In(cfg.Location)
		day := local.Format("2006-01-02")
		start := time.Date(local.Year(), local.Month(), local.Day(), 0, 0, 0, 0, cfg.Location)
		m, err := analyst.Compute(ctx, cfg.DB, day, start, now)
		if err != nil {
			return fmt.Errorf("scheduler: sales analyst: %w", err)
		}
		stored, err := analyst.Save(ctx, cfg.DB, m, now)
		if err != nil {
			return fmt.Errorf("scheduler: sales analyst: %w", err)
		}
		if !stored {
			return nil
		}
		id := core.Identity{Tenant: cfg.Tenant, Principal: jobID.Principal, Trust: core.TrustUntrusted, Origin: core.OriginJob, Turn: jobID.Turn}
		return cfg.Audit.Record(ctx, audit.Event{At: now, Identity: id, Stage: "sales_analyst", Decision: core.Allow, Reason: "report stored " + day})
	}, nil
}
