package engine

import (
	"context"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/scheduler"
)

// pump sleeps until a producer signals work or a durable deadline expires.
// Tick is the retry delay for failed storage operations.
func (rt *runtime) pump(signal <-chan struct{}, run func(context.Context) (time.Time, error)) {
	ctx := rt.pumpCtx
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	defer timer.Stop()
	for {
		rt.workGate.RLock()
		if ctx.Err() != nil {
			rt.workGate.RUnlock()
			return
		}
		next, err := run(ctx)
		rt.workGate.RUnlock()
		if err != nil && ctx.Err() == nil {
			rt.log.Warn("tenant work failed", "error", rt.e.redact(err))
			next = time.Now().Add(rt.e.opts.Tick)
		}
		var deadline <-chan time.Time
		if !next.IsZero() {
			timer.Reset(max(time.Until(next), time.Millisecond))
			deadline = timer.C
		}
		select {
		case <-ctx.Done():
			return
		case <-signal:
		case <-deadline:
		}
		timer.Stop()
	}
}

func (rt *runtime) scheduleLoop() {
	rt.pump(rt.scheduler.Wakeups(), func(ctx context.Context) (time.Time, error) {
		paused, err := rt.pauseStatus(ctx)
		if err != nil || paused.Effective() {
			return time.Time{}, err
		}
		next, err := scheduler.NextRun(ctx, rt.db)
		if err != nil || next.IsZero() || next.After(rt.now()) {
			return next, err
		}
		if _, err := rt.scheduler.RunDue(ctx); err != nil {
			return time.Time{}, err
		}
		return scheduler.NextRun(ctx, rt.db)
	})
}
