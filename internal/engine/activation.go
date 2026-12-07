package engine

import (
	"context"
	"database/sql"
	"errors"
	"io/fs"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// armSlot sets one timer for an active slot's idle check or a cold slot's
// next persisted deadline. The caller holds s.mu.
func (e *Engine) armSlot(s *slot, at time.Time) {
	if s.timer != nil {
		s.timer.Stop()
		s.timer = nil
	}
	if at.IsZero() || s.retiring || e.base.Err() != nil {
		return
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(at), func() {
		s.mu.Lock()
		if s.timer != timer || s.retiring || e.base.Err() != nil {
			s.mu.Unlock()
			return
		}
		s.timer = nil
		if s.rt != nil {
			e.evictIdle(s)
			return
		}
		s.mu.Unlock()
		if _, release, err := e.acquireSlot(e.base, s); err == nil {
			release()
		} else {
			e.retryDiscovery(s, err)
		}
	})
	s.timer = timer
}

func (e *Engine) retryDiscovery(s *slot, err error) {
	if e.base.Err() != nil || errors.Is(err, ErrLifecycleBusy) {
		return
	}
	e.opts.Log.Error("tenant work recovery failed", "tenant", string(s.tCfg.Tenant.ID), "error", e.redact(err))
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.rt == nil && s.timer == nil {
		e.armSlot(s, time.Now().Add(time.Minute))
	}
}

// discoverWork reads only existing databases after readiness. Fresh tenants
// with no configured jobs have no durable work to recover.
func (e *Engine) discoverWork(ctx context.Context, s *slot) {
	s.mu.Lock()
	if s.rt != nil && !s.retiring {
		s.rt.start()
		if s.refs == 0 && s.timer == nil {
			e.armSlot(s, s.used.Add(e.opts.AgentIdle))
		}
	}
	if s.retiring || s.rt != nil || s.evicting != nil || s.timer != nil {
		s.mu.Unlock()
		return
	}
	err := e.discoverWorkLocked(ctx, s)
	s.mu.Unlock()
	if err != nil {
		e.retryDiscovery(s, err)
	}
}

func (e *Engine) discoverWorkLocked(ctx context.Context, s *slot) error {
	if len(s.rtCfg.Jobs) > 0 {
		// Configured jobs must run even if this tenant has never received a message.
		e.armSlot(s, time.Now())
		return nil
	}
	id := s.tCfg.Tenant.ID
	root, err := e.opts.Home.OpenTenantRoot(id)
	if err != nil {
		return err
	}
	_, err = root.Lstat("agent.db")
	root.Close()
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	db, release, err := e.store.Tenant(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	s.hasDB = true
	paused, err := e.pauseState(ctx, db, s.rtCfg.Paused)
	if err != nil {
		return err
	}
	pending, err := pendingWork(ctx, db, paused.Effective())
	if err != nil {
		return err
	}
	if pending {
		e.armSlot(s, time.Now())
		return nil
	}
	// Existing tenants still receive retention/backfill without having to
	// reconstruct a runtime just to discover there is no queued work.
	if s.nextAudit.IsZero() {
		s.nextAudit = time.Now().Add(time.Hour)
	}
	if s.nextBackfill.IsZero() && s.rtCfg.Embeddings.Model != "" {
		s.nextBackfill = time.Now().Add(backfillInterval(s.rtCfg))
	}
	when, err := coldDeadline(ctx, db, paused.Effective(), s.nextAudit, s.nextBackfill)
	if err == nil {
		e.armSlot(s, when)
	}
	return err
}

func pendingWork(ctx context.Context, db *sql.DB, paused bool) (bool, error) {
	var pending bool
	err := db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM inbox WHERE NOT ?1 AND state IN ('pending', 'claimed')) OR
		EXISTS (SELECT 1 FROM outbox WHERE state IN ('pending', 'claimed') AND (NOT ?1 OR idempotency_key GLOB ?2)) OR
		EXISTS (SELECT 1 FROM turns t WHERE NOT ?1 AND t.state = 'waiting_approval' AND COALESCE(
			(SELECT state FROM approvals WHERE turn_id = t.id ORDER BY created_at DESC LIMIT 1), '') != 'pending')`,
		paused, outbox.AlertPrefix+"*").Scan(&pending)
	return pending, err
}

func coldDeadline(ctx context.Context, db *sql.DB, paused bool, auditAt, backfillAt time.Time) (time.Time, error) {
	next := firstDeadline(auditAt, backfillAt)
	if !paused {
		due, err := scheduler.NextRun(ctx, db)
		if err != nil {
			return time.Time{}, err
		}
		next = firstDeadline(next, due)
	}
	var expires sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT MIN(expires_at) FROM budget_reservations WHERE state = 'open'`).Scan(&expires); err != nil {
		return time.Time{}, err
	}
	if expires.Valid {
		next = firstDeadline(next, time.UnixMilli(expires.Int64+1))
	}
	return next, nil
}

func firstDeadline(a, b time.Time) time.Time {
	if a.IsZero() || (!b.IsZero() && b.Before(a)) {
		return b
	}
	return a
}

// evictIdle starts with s.mu held. Taking work exclusively keeps eviction
// from cancelling a channel delivery, a scheduled job, or a maintenance write.
func (e *Engine) evictIdle(s *slot) {
	rt := s.rt
	if s.refs != 0 {
		s.mu.Unlock()
		return // the final release arms a new timer
	}
	if until := s.used.Add(e.opts.AgentIdle); time.Now().Before(until) {
		e.armSlot(s, until)
		s.mu.Unlock()
		return
	}
	retry := func() {
		e.armSlot(s, time.Now().Add(min(e.opts.AgentIdle, time.Minute)))
		s.mu.Unlock()
	}
	if !rt.workGate.TryLock() {
		retry()
		return
	}
	rt.mu.Lock()
	busy := len(rt.inflight) != 0
	rt.mu.Unlock()
	if busy {
		rt.workGate.Unlock()
		retry()
		return
	}
	if gw, ok := rt.gateway.(*gateway.Service); ok {
		if until := gw.GroundingCooldownUntil(); until.After(time.Now()) {
			rt.workGate.Unlock()
			e.armSlot(s, until)
			s.mu.Unlock()
			return
		}
	}
	ps, err := rt.pauseStatus(e.base)
	if err == nil {
		busy, err = pendingWork(e.base, rt.db, ps.Effective())
	}
	var next time.Time
	if err == nil && !busy {
		next, err = coldDeadline(e.base, rt.db, ps.Effective(), rt.nextAudit, rt.nextBackfill)
	}
	if err != nil || busy || (!next.IsZero() && !next.After(time.Now())) {
		rt.workGate.Unlock()
		retry()
		return
	}
	s.nextAudit, s.nextBackfill = rt.nextAudit, rt.nextBackfill
	if s.limiter != nil && s.limiter.FullyRefilled(time.Now()) {
		s.limiter = nil
	}
	s.evicting = make(chan struct{})
	s.rt = nil
	rt.pumpCancel()
	rt.workGate.Unlock()
	s.mu.Unlock()

	rt.close(e.opts.Grace)

	s.mu.Lock()
	if s.wakeAfter {
		next = time.Now()
		s.wakeAfter = false
	}
	e.armSlot(s, next)
	close(s.evicting)
	s.evicting = nil
	s.mu.Unlock()
}

// NotifyTenantWork wakes the runtime after work committed outside its pumps
// (for example, an admin approval decision or handoff reply).
func (e *Engine) NotifyTenantWork(id core.TenantID) {
	if s := e.agent(id); s != nil {
		e.notifySlot(s, false)
	}
}

func (e *Engine) notifySlot(s *slot, existingOnly bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.retiring || !e.isRunning() {
		return
	}
	switch {
	case s.rt != nil:
		wake(s.rt.wakeIn)
		wake(s.rt.wakeOut)
		s.rt.scheduler.Wake()
	case s.evicting != nil:
		s.wakeAfter = true
	case !existingOnly || s.hasDB:
		e.armSlot(s, time.Now())
	}
}
