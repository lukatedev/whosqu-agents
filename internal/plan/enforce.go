// Package plan enforces tenant-scoped request and storage quotas.
package plan

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var ErrLimit = errors.New("plan limit exceeded")

const MiB = 1 << 20

type Config struct {
	Development bool
	MemoryMaxMB int
	FilesMaxMB  int // Overrides the plan's media limit when set.
	SenderAI    int
	SenderTools int
}

type Enforcer struct {
	store ext.Store
	id    core.TenantID
	spec  ext.PlanSpec
	cfg   Config
	zone  *time.Location
}

func New(store ext.Store, catalog ext.PlanCatalog, tenant core.Tenant, cfg Config) (*Enforcer, error) {
	if store == nil || !core.ValidTenantID(tenant.ID) {
		return nil, core.ErrInvalidIdentity
	}
	zone, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		return nil, err
	}
	var spec ext.PlanSpec
	if tenant.Plan != "" {
		if catalog == nil {
			return nil, errors.New("plan catalog unavailable")
		}
		var ok bool
		spec, ok = catalog.Get(tenant.Plan)
		if !ok {
			return nil, fmt.Errorf("unknown plan %q", tenant.Plan)
		}
	} else if !cfg.Development {
		return nil, errors.New("tenant plan is required")
	}
	for _, size := range []int{cfg.MemoryMaxMB, cfg.FilesMaxMB, spec.DBMaxMB, spec.MediaMaxMB} {
		if size < 0 || int64(size) > math.MaxInt64/MiB {
			return nil, errors.New("invalid plan size limit")
		}
	}
	if spec.DailyAIRequests < 0 || spec.DailyToolCalls < 0 || spec.DailyCostMicroUSD < 0 || spec.MaxProfiles < 0 ||
		spec.GuestSharePercent < 0 || spec.GuestSharePercent > 100 || spec.OwnerReservePercent < 0 ||
		spec.OwnerReservePercent > 100 || cfg.SenderAI < 0 || cfg.SenderTools < 0 {
		return nil, errors.New("invalid plan limit")
	}
	if !cfg.Development {
		// Zero means unlimited, so a catalog entry that omits a limit would
		// silently grant it. Surface that at startup.
		for name, v := range map[string]int64{"daily_ai_requests": int64(spec.DailyAIRequests),
			"daily_tool_calls": int64(spec.DailyToolCalls), "daily_cost_micro_usd": spec.DailyCostMicroUSD} {
			if v == 0 {
				slog.Warn("plan limit is unset and therefore unlimited", "tenant", string(tenant.ID), "plan", tenant.Plan, "limit", name)
			}
		}
	}
	return &Enforcer{store: store, id: tenant.ID, spec: spec, cfg: cfg, zone: zone}, nil
}

// DayKey is the plan counter day for now in the tenant's timezone. Every plan
// counter reader and writer derives the day here.
func DayKey(zone *time.Location, now time.Time) string {
	return now.In(zone).Format(time.DateOnly)
}

// UsedAIRequests reads today's ai_requests plan counter from a tenant database.
// A day without a row has used none.
func UsedAIRequests(ctx context.Context, db *sql.DB, zone *time.Location, now time.Time) (int, error) {
	var n int
	err := db.QueryRowContext(ctx, `SELECT count FROM plan_counters WHERE day = ? AND kind = 'ai_requests'`,
		DayKey(zone, now)).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	return n, err
}

func (e *Enforcer) validate(id core.Identity) error {
	if !id.Valid() || id.Tenant != e.id {
		return core.ErrInvalidIdentity
	}
	return nil
}

func (e *Enforcer) BudgetLimits(id core.Identity) (dailyMicroUSD int64, ownerReserve int, err error) {
	if err := e.validate(id); err != nil {
		return 0, 0, err
	}
	return e.spec.DailyCostMicroUSD, e.spec.OwnerReservePercent, nil
}

func (e *Enforcer) CheckProfiles(id core.Identity, count int) error {
	if err := e.validate(id); err != nil {
		return err
	}
	if count < 0 || (e.spec.MaxProfiles > 0 && count > e.spec.MaxProfiles) {
		return fmt.Errorf("%w: profiles", ErrLimit)
	}
	return nil
}

func (e *Enforcer) ConsumeAI(ctx context.Context, id core.Identity) error {
	return e.consume(ctx, id, "ai_requests", e.spec.DailyAIRequests, e.cfg.SenderAI)
}

func (e *Enforcer) ConsumeTool(ctx context.Context, id core.Identity) error {
	return e.consume(ctx, id, "tool_calls", e.spec.DailyToolCalls, e.cfg.SenderTools)
}

// effectiveLimits resolves the tenant and sender ceilings for one counter.
func (e *Enforcer) effectiveLimits(id core.Identity, kind string, tenantMax, senderMax int) (int, int, error) {
	if senderMax == 0 && e.spec.GuestSharePercent > 0 && id.EffectiveTrust() < core.TrustStaff {
		senderMax = tenantMax/100*e.spec.GuestSharePercent + tenantMax%100*e.spec.GuestSharePercent/100
		if tenantMax > 0 && senderMax == 0 {
			return 0, 0, fmt.Errorf("%w: sender %s", ErrLimit, kind)
		}
	}
	return tenantMax, senderMax, nil
}

func (e *Enforcer) consume(ctx context.Context, id core.Identity, kind string, tenantMax, senderMax int) error {
	if err := e.validate(id); err != nil {
		return err
	}
	if tenantMax == 0 && senderMax == 0 {
		return nil
	}
	tenantMax, senderMax, err := e.effectiveLimits(id, kind, tenantMax, senderMax)
	if err != nil {
		return err
	}
	return e.Write(ctx, id, func(tx *sql.Tx) error {
		day := DayKey(e.zone, time.Now())
		if senderMax > 0 {
			result, err := tx.ExecContext(ctx, `INSERT INTO plan_sender_counters(day, principal, kind, count)
				VALUES (?, ?, ?, 1) ON CONFLICT(day, principal, kind) DO UPDATE SET count = count + 1 WHERE count < ?`,
				day, id.Principal, kind, senderMax)
			if err := counterResult(result, err, kind); err != nil {
				return err
			}
		}
		if tenantMax > 0 {
			result, err := tx.ExecContext(ctx, `INSERT INTO plan_counters(day, kind, count)
				VALUES (?, ?, 1) ON CONFLICT(day, kind) DO UPDATE SET count = count + 1 WHERE count < ?`,
				day, kind, tenantMax)
			return counterResult(result, err, kind)
		}
		return nil
	})
}

// RefundAI gives back one AI request consumed by ConsumeAI when the model was
// never actually called (the budget reservation was released). It bypasses the
// storage quota so a full database cannot strand a refund, and never goes
// below zero.
func (e *Enforcer) RefundAI(ctx context.Context, id core.Identity) error {
	return e.refund(ctx, id, "ai_requests", e.spec.DailyAIRequests, e.cfg.SenderAI)
}

func (e *Enforcer) refund(ctx context.Context, id core.Identity, kind string, tenantMax, senderMax int) error {
	if err := e.validate(id); err != nil {
		return err
	}
	if tenantMax == 0 && senderMax == 0 {
		return nil
	}
	tenantMax, senderMax, err := e.effectiveLimits(id, kind, tenantMax, senderMax)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	db, release, err := e.store.Tenant(ctx, e.id)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	day := DayKey(e.zone, time.Now())
	if senderMax > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE plan_sender_counters SET count = count - 1
			WHERE day = ? AND principal = ? AND kind = ? AND count > 0`, day, id.Principal, kind); err != nil {
			return err
		}
	}
	if tenantMax > 0 {
		if _, err := tx.ExecContext(ctx, `UPDATE plan_counters SET count = count - 1
			WHERE day = ? AND kind = ? AND count > 0`, day, kind); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func counterResult(result sql.Result, err error, kind string) error {
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return fmt.Errorf("%w: %s", ErrLimit, kind)
	}
	return err
}

func (e *Enforcer) CheckFiles(id core.Identity, existingBytes, actualBytes int64) error {
	if err := e.validate(id); err != nil {
		return err
	}
	limit := e.fileLimit()
	if existingBytes < 0 || actualBytes < 0 || actualBytes > math.MaxInt64-existingBytes ||
		(limit > 0 && actualBytes+existingBytes > limit) {
		return fmt.Errorf("%w: files", ErrLimit)
	}
	return nil
}

func (e *Enforcer) fileLimit() int64 {
	files, media := e.cfg.FilesMaxMB, e.spec.MediaMaxMB
	if files == 0 || (media > 0 && media < files) {
		files = media
	}
	return int64(files) * MiB
}

// CopyAttachment checks bytes actually read from the channel. The destination
// must be a staging writer whose contents are published only on success.
func (e *Enforcer) CopyAttachment(id core.Identity, existingBytes int64, dst io.Writer, payload io.Reader) (int64, error) {
	if err := e.CheckFiles(id, existingBytes, 0); err != nil {
		return 0, err
	}
	if limit := e.fileLimit(); limit > 0 {
		payload = io.LimitReader(payload, limit-existingBytes+1)
	}
	n, err := io.Copy(dst, payload)
	if err != nil {
		return n, err
	}
	return n, e.CheckFiles(id, existingBytes, n)
}

// Write guards a tenant DB mutation with the database footprint quota.
func (e *Enforcer) Write(ctx context.Context, id core.Identity, mutate func(*sql.Tx) error) error {
	return e.write(ctx, id, mutate, false)
}

// WriteMemory is the common write boundary for Apply, AddEpisode, Decide,
// Consolidate and Undo. Their reads and writes belong in the supplied transaction.
func (e *Enforcer) WriteMemory(ctx context.Context, id core.Identity, mutate func(*sql.Tx) error) error {
	return e.write(ctx, id, mutate, true)
}

func (e *Enforcer) write(ctx context.Context, id core.Identity, mutate func(*sql.Tx) error, memory bool) error {
	if err := e.validate(id); err != nil {
		return err
	}
	db, release, err := e.store.Tenant(ctx, e.id)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Acquire the write lock before quota reads even for a deferred SQLite DSN.
	if e.spec.DBMaxMB > 0 || (memory && e.cfg.MemoryMaxMB > 0) {
		if _, err := tx.ExecContext(ctx, "UPDATE plan_counters SET count = count WHERE 0"); err != nil {
			return err
		}
	}
	if err := e.checkStorage(ctx, tx, memory, true); err != nil {
		return err
	}
	if err := mutate(tx); err != nil {
		return err
	}
	if err := e.checkStorage(ctx, tx, memory, false); err != nil {
		return err
	}
	return tx.Commit()
}

func (e *Enforcer) checkStorage(ctx context.Context, tx *sql.Tx, memory, before bool) error {
	if limit := int64(e.spec.DBMaxMB) * MiB; limit > 0 {
		// WAL pages mostly duplicate main-file pages until a checkpoint, so only
		// the logical database size counts; checkpoints bound the WAL itself.
		var size int64
		if err := tx.QueryRowContext(ctx, `SELECT page_count * page_size
			FROM pragma_page_count(), pragma_page_size()`).Scan(&size); err != nil {
			return err
		}
		if size > limit || (before && size == limit) {
			return fmt.Errorf("%w: database", ErrLimit)
		}
	}
	if limit := int64(e.cfg.MemoryMaxMB) * MiB; memory && limit > 0 {
		var used int64
		if err := tx.QueryRowContext(ctx, `SELECT
			(SELECT coalesce(sum(length(CAST(title || content || tags || source_ref AS BLOB))),0) FROM memories) +
			(SELECT coalesce(sum(length(CAST(title || summary || tags || source_ref AS BLOB))),0) FROM episodes) +
			(SELECT coalesce(sum(length(CAST(op_json || reason AS BLOB))),0) FROM memory_proposals) +
			(SELECT coalesce(sum(length(CAST(coalesce(before_json,'') || coalesce(after_json,'') || reason AS BLOB))),0) FROM changes WHERE entity IN ('memory','episode')) +
			(SELECT coalesce(sum(length(CAST(data_json AS BLOB))),0) FROM trash WHERE entity IN ('memory','episode')) +
			(SELECT coalesce(sum(length(embedding)),0) FROM vectors WHERE kind IN ('memory','episode'))`).Scan(&used); err != nil {
			return err
		}
		if used > limit || (before && used == limit) {
			return fmt.Errorf("%w: memory", ErrLimit)
		}
	}
	return nil
}
