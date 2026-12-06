package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type schedEnv struct {
	db    *sql.DB
	owner core.Identity
	clock *time.Time
}

func newSched(t *testing.T, mod func(*scheduler.Config)) (*scheduler.DB, schedEnv) {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	tenant := core.TenantID("shop-fix")
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}
	owner, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, "conv-1", "turn-1")
	if err != nil {
		t.Fatal(err)
	}
	clock := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	cfg := scheduler.Config{DB: db, Tenant: tenant, Timezone: "UTC", Now: func() time.Time { return clock }}
	if mod != nil {
		mod(&cfg)
	}
	s, err := scheduler.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return s, schedEnv{db: db, owner: owner, clock: &clock}
}

func addReminder(t *testing.T, s *scheduler.DB, env schedEnv, tainted bool, in time.Duration) string {
	t.Helper()
	id, err := s.Add(context.Background(), env.owner, scheduler.Job{
		Kind: scheduler.KindReminder, Payload: json.RawMessage(`{}`), NextRun: env.clock.Add(in), Tainted: tainted,
	})
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// Regression (go review #6): a job created from a tainted turn runs untrusted.
func TestScheduler_TaintedJobRunsUntrusted(t *testing.T) {
	s, env := newSched(t, nil)
	var got []core.Trust
	s.Register(scheduler.KindReminder, func(_ context.Context, id core.Identity, _ scheduler.Job) error {
		got = append(got, id.Trust)
		return nil
	})
	addReminder(t, s, env, true, time.Minute)
	addReminder(t, s, env, false, 2*time.Minute)
	*env.clock = env.clock.Add(time.Hour)
	if n, err := s.RunDue(context.Background()); err != nil || n != 2 {
		t.Fatalf("RunDue = (%d, %v)", n, err)
	}
	if len(got) != 2 || got[0] != core.TrustUntrusted || got[1] != core.TrustOwner {
		t.Fatalf("trusts = %v, want [untrusted owner]", got)
	}
}

// Regression (go review #6): trust is rechecked at run time.
func TestScheduler_TrustIsRecheckedAtRunTime(t *testing.T) {
	demoted := false
	s, env := newSched(t, func(c *scheduler.Config) {
		c.CurrentTrust = func(context.Context, core.ProfileID, core.PrincipalID) (core.Trust, error) {
			if demoted {
				return core.TrustCustomer, nil
			}
			return core.TrustOwner, nil
		}
	})
	if _, err := env.db.Exec("INSERT INTO contacts (id, created_at) VALUES ('owner-1', 0)"); err != nil {
		t.Fatal(err)
	}
	var got core.Trust
	s.Register(scheduler.KindReminder, func(_ context.Context, id core.Identity, _ scheduler.Job) error {
		got = id.Trust
		return nil
	})
	addReminder(t, s, env, false, time.Minute)
	demoted = true
	*env.clock = env.clock.Add(time.Hour)
	if n, err := s.RunDue(context.Background()); err != nil || n != 1 {
		t.Fatalf("RunDue = (%d, %v)", n, err)
	}
	if got != core.TrustCustomer {
		t.Fatalf("job ran at trust %v, want the demoted trust %v", got, core.TrustCustomer)
	}
}

// Regression (sfh review #2): an unreadable row is dead-lettered and other jobs run.
func TestScheduler_PoisonRowDoesNotBlockOtherJobs(t *testing.T) {
	s, env := newSched(t, nil)
	ran := 0
	s.Register(scheduler.KindReminder, func(context.Context, core.Identity, scheduler.Job) error { ran++; return nil })
	bad := addReminder(t, s, env, false, time.Minute)
	addReminder(t, s, env, false, 2*time.Minute)
	if _, err := env.db.Exec(`UPDATE jobs SET payload_json = '{"trust": "oops"}' WHERE id = ?`, bad); err != nil {
		t.Fatal(err)
	}
	*env.clock = env.clock.Add(time.Hour)
	if n, err := s.RunDue(context.Background()); err != nil || n != 1 || ran != 1 {
		t.Fatalf("RunDue = (%d, %v), ran=%d; want the healthy job to run", n, err, ran)
	}
	var state string
	if err := env.db.QueryRow("SELECT state FROM jobs WHERE id = ?", bad).Scan(&state); err != nil || state != "dead" {
		t.Fatalf("poison job state = %q, %v; want dead", state, err)
	}
}

// Regression (sfh review #3): a recurring job failing maxAttempts times in a row
// raises the exhausted callback while staying scheduled.
func TestScheduler_CronExhaustionRaisesAlertHook(t *testing.T) {
	var alerts []int
	s, env := newSched(t, func(c *scheduler.Config) {
		c.OnExhausted = func(_ context.Context, _ scheduler.Job, attempts int) { alerts = append(alerts, attempts) }
	})
	s.Register(scheduler.KindConsolidationAll, func(context.Context, core.Identity, scheduler.Job) error {
		return errors.New("secret text: do not store")
	})
	if err := s.Ensure(context.Background(), env.owner, scheduler.KindConsolidationAll, "0 * * * *"); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 6; i++ {
		*env.clock = env.clock.Add(time.Hour)
		if _, err := s.RunDue(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if len(alerts) != 1 || alerts[0] != 5 {
		t.Fatalf("alerts = %v, want exactly one at attempt 5", alerts)
	}
	var msg string
	var state string
	if err := env.db.QueryRow("SELECT state, error FROM jobs WHERE kind = ?", scheduler.KindConsolidationAll).Scan(&state, &msg); err != nil {
		t.Fatal(err)
	}
	if state != "active" || msg == "" || len(msg) > 60 || msg == "secret text: do not store" {
		t.Fatalf("state=%q error=%q; want active and a class-only error", state, msg)
	}
}

// Regression (sfh review #9): a shutdown during a run is not a failed attempt.
func TestScheduler_ShutdownDoesNotCountAsFailedAttempt(t *testing.T) {
	s, env := newSched(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	s.Register(scheduler.KindReminder, func(c context.Context, _ core.Identity, _ scheduler.Job) error {
		cancel()
		<-c.Done()
		return c.Err()
	})
	id := addReminder(t, s, env, false, time.Minute)
	*env.clock = env.clock.Add(time.Hour)
	if _, err := s.RunDue(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("RunDue err = %v, want context.Canceled", err)
	}
	var state string
	var attempts int
	var lease sql.NullInt64
	if err := env.db.QueryRow("SELECT state, attempts, lease_until FROM jobs WHERE id = ?", id).Scan(&state, &attempts, &lease); err != nil {
		t.Fatal(err)
	}
	if state != "active" || attempts != 0 || lease.Valid {
		t.Fatalf("state=%q attempts=%d lease=%v; want active, 0, released", state, attempts, lease)
	}
}

// Regression (sfh review #10): attempts are counted at claim, so a one-shot job
// that keeps crashing mid-run is dead-lettered instead of retried forever.
func TestScheduler_CrashingOneShotIsEventuallyDeadLettered(t *testing.T) {
	s, env := newSched(t, func(c *scheduler.Config) { c.Lease = time.Minute })
	s.Register(scheduler.KindReminder, func(context.Context, core.Identity, scheduler.Job) error {
		panic("simulated crash would not reach finish")
	})
	id := addReminder(t, s, env, false, time.Minute)
	// Simulate crashes: claim without finish by bumping attempts as the claim does.
	if _, err := env.db.Exec("UPDATE jobs SET attempts = 5 WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
	*env.clock = env.clock.Add(time.Hour)
	if n, err := s.RunDue(context.Background()); err != nil || n != 0 {
		t.Fatalf("RunDue = (%d, %v), want 0 runs", n, err)
	}
	var state string
	if err := env.db.QueryRow("SELECT state FROM jobs WHERE id = ?", id).Scan(&state); err != nil || state != "dead" {
		t.Fatalf("state = %q, %v; want dead", state, err)
	}
}
