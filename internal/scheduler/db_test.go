package scheduler_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// TestScheduler_CronReschedulesPastMaxAttempts verifies Finding 3.4:
// Recurring (cron) jobs MUST NEVER go permanently 'dead' after 5 consecutive failed runs;
// they MUST stay state='active', record the failure error, reschedule to their next cron slot,
// and recover cleanly (resetting attempts=0, error=NULL) when a later run succeeds.
func TestScheduler_CronReschedulesPastMaxAttempts(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("shop-sched")
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}
	ownerID, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	sched, err := scheduler.New(scheduler.Config{
		DB:       db,
		Tenant:   tenant,
		Timezone: "UTC",
		Now:      func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}

	var shouldFail atomic.Bool
	shouldFail.Store(true)
	var runs atomic.Int32
	sched.Register(scheduler.KindConsolidationAll, func(runCtx context.Context, id core.Identity, _ scheduler.Job) error {
		if !scheduler.IsRunning(runCtx) {
			return errors.New("expected IsRunning(ctx) == true")
		}
		if id.Origin != core.OriginJob || id.Principal == "" {
			return errors.New("job identity missing OriginJob or non-empty Principal")
		}
		runs.Add(1)
		if shouldFail.Load() {
			return errors.New("daily token cap reached")
		}
		return nil
	})

	if err := sched.Ensure(ctx, ownerID, scheduler.KindConsolidationAll, "0 * * * *"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}

	// Fail 8 consecutive hourly runs (well past maxAttempts = 5).
	for i := 1; i <= 8; i++ {
		clock = clock.Add(time.Hour)
		ran, err := sched.RunDue(ctx)
		if err != nil {
			t.Fatalf("RunDue #%d: %v", i, err)
		}
		if ran != 1 {
			t.Fatalf("Finding 3.4 violation: RunDue #%d ran=%d, want 1 (cron job died prematurely)", i, ran)
		}

		var state string
		var attempts int
		var nextRun int64
		var errText string
		if err := db.QueryRowContext(ctx,
			"SELECT state, attempts, next_run_at, COALESCE(error, '') FROM jobs WHERE kind = ?",
			scheduler.KindConsolidationAll).Scan(&state, &attempts, &nextRun, &errText); err != nil {
			t.Fatal(err)
		}
		if state != "active" {
			t.Fatalf("Finding 3.4 violation: after %d failures, cron job state=%q, want active", i, state)
		}
		if attempts != i {
			t.Fatalf("attempts = %d, want %d", attempts, i)
		}
		if nextRun <= clock.UnixMilli() {
			t.Fatalf("cron job did not reschedule into future: next_run_at=%d <= now=%d", nextRun, clock.UnixMilli())
		}
		if errText == "" {
			t.Fatalf("expected error message recorded on failure #%d", i)
		}
	}

	// Now let the next run succeed -> attempts resets to 0, error clears, stays active.
	shouldFail.Store(false)
	clock = clock.Add(time.Hour)
	ran, err := sched.RunDue(ctx)
	if err != nil || ran != 1 {
		t.Fatalf("recovery RunDue = (%d, %v), want (1, nil)", ran, err)
	}
	var state string
	var attempts int
	var errCol *string
	if err := db.QueryRowContext(ctx,
		"SELECT state, attempts, error FROM jobs WHERE kind = ?",
		scheduler.KindConsolidationAll).Scan(&state, &attempts, &errCol); err != nil {
		t.Fatal(err)
	}
	if state != "active" || attempts != 0 || errCol != nil {
		t.Fatalf("after recovery: state=%q attempts=%d error=%v, want active/0/nil", state, attempts, errCol)
	}
}

func TestScheduler_OneShotDiesAtMaxAttemptsAndBlocksRecursiveAdd(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("shop-oneshot")
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}
	ownerID, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}

	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	sched, err := scheduler.New(scheduler.Config{
		DB:       db,
		Tenant:   tenant,
		Timezone: "UTC",
		Now:      func() time.Time { return clock },
	})
	if err != nil {
		t.Fatal(err)
	}

	var recursiveErr error
	sched.Register(scheduler.KindReminder, func(runCtx context.Context, id core.Identity, _ scheduler.Job) error {
		// Attempt to schedule recursively inside a running job -> must fail with ErrRecursive.
		_, recursiveErr = sched.Add(runCtx, id, scheduler.Job{
			Kind:    scheduler.KindReminder,
			Payload: json.RawMessage(`{}`),
			NextRun: clock.Add(time.Hour),
		})
		return errors.New("permanent failure")
	})

	jobID, err := sched.Add(ctx, ownerID, scheduler.Job{
		Kind:    scheduler.KindReminder,
		Payload: json.RawMessage(`{"msg":"call client"}`),
		NextRun: clock.Add(time.Minute),
	})
	if err != nil {
		t.Fatal(err)
	}

	for i := 1; i <= 5; i++ {
		clock = clock.Add(2 * time.Hour)
		ran, err := sched.RunDue(ctx)
		if err != nil || ran != 1 {
			t.Fatalf("one-shot run #%d = (%d, %v), want (1, nil)", i, ran, err)
		}
	}
	if !errors.Is(recursiveErr, scheduler.ErrRecursive) {
		t.Fatalf("recursive Add err = %v, want ErrRecursive", recursiveErr)
	}

	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM jobs WHERE id = ?", jobID).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "dead" {
		t.Fatalf("one-shot job after 5 failures state = %q, want dead", state)
	}
}
