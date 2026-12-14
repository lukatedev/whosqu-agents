package scheduler

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	mrand "math/rand/v2"
	"slices"
	"strings"
	"sync"
	"time"
	_ "time/tzdata"

	"github.com/robfig/cron/v3"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	maxJobs     = 100 // active jobs of one kind per profile
	maxAttempts = 5
	minInterval = 5 * time.Minute // minimum interval between runs of a recurring job
	maxPayload  = 16 << 10
)

// Querier is satisfied by *sql.DB and *sql.Tx for transactional quota checks.
type Querier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Config configures the scheduler of one tenant.
type Config struct {
	DB       *sql.DB
	Tenant   core.TenantID
	Timezone string        // IANA name of the tenant
	Jitter   time.Duration // random delay added to recurring and idle runs
	Paused   func(ctx context.Context) bool
	Limit    func(ctx context.Context, q Querier, id core.Identity, kind string) error
	Lease    time.Duration // default 10 minutes
	Poll     time.Duration // default 15 seconds
	Now      func() time.Time

	// CurrentTrust optionally re-resolves, at run time, the trust of the
	// principal that created a job (for example after a demotion or removal).
	// The job runs at min(stored trust, current trust); an error fails the run.
	// It is only consulted for jobs created by a contact principal.
	CurrentTrust func(ctx context.Context, profile core.ProfileID, principal core.PrincipalID) (core.Trust, error)
	// OnExhausted is called after a terminal failure or each maxAttempts
	// consecutive recurring failures. Ordinary recurring failures keep the job
	// scheduled. The caller can alert the operator through a durable outbox.
	OnExhausted func(ctx context.Context, job Job, attempts int)
}

// DB is the Scheduler of one tenant over its jobs table.
type DB struct {
	cfg      Config
	mu       sync.RWMutex
	handlers map[string]Handler
	wake     chan struct{}
}

var _ Scheduler = (*DB)(nil)

// New returns the scheduler of a tenant.
func New(c Config) (*DB, error) {
	if c.DB == nil || !core.ValidTenantID(c.Tenant) {
		return nil, errors.New("scheduler: database and valid tenant are required")
	}
	if c.Timezone == "" {
		return nil, errors.New("scheduler: a valid time zone is required")
	}
	if _, err := time.LoadLocation(c.Timezone); err != nil {
		return nil, errors.New("scheduler: a valid time zone is required")
	}
	if c.Lease <= 0 {
		c.Lease = 10 * time.Minute
	}
	if c.Poll <= 0 {
		c.Poll = 15 * time.Second
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	return &DB{cfg: c, handlers: map[string]Handler{}, wake: make(chan struct{}, 1)}, nil
}

// Wake prompts the runner to recompute its next deadline, including on unpause.
func (s *DB) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Wakeups signals that a previously computed deadline may have changed.
func (s *DB) Wakeups() <-chan struct{} { return s.wake }

// NextRun returns the earliest eligible job deadline, including abandoned leases.
func NextRun(ctx context.Context, db *sql.DB) (time.Time, error) {
	var at sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT MIN(MAX(next_run_at, COALESCE(lease_until + 1, 0)))
		FROM jobs WHERE state = 'active'`).Scan(&at)
	if err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

// Register sets the handler of a kind. Only registered kinds may be scheduled.
func (s *DB) Register(kind string, h Handler) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.handlers[kind] = h
}

func (s *DB) handler(kind string) Handler {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.handlers[kind]
}

type runningKey struct{}

// IsRunning reports whether ctx belongs to a running scheduled job.
func IsRunning(ctx context.Context) bool {
	return ctx.Value(runningKey{}) != nil
}

// payload is stored in jobs.payload_json so the job restores its profile kind,
// clamped trust, conversation, and caller data.
type payload struct {
	Trust        core.Trust          `json:"trust"`
	ProfileKind  core.ProfileKind    `json:"profile_kind,omitempty"`
	Conversation core.ConversationID `json:"conversation,omitempty"`
	Tainted      bool                `json:"tainted,omitempty"`
	Data         json.RawMessage     `json:"data,omitempty"`
}

func schedule(spec, zone string) (cron.Schedule, error) {
	if strings.Contains(spec, "TZ=") || strings.HasPrefix(strings.TrimSpace(spec), "@every") {
		return nil, fmt.Errorf("%w: use a five field expression; the time zone is a separate field", ErrInvalid)
	}
	if _, err := time.LoadLocation(zone); err != nil {
		return nil, fmt.Errorf("%w: unknown time zone", ErrInvalid)
	}
	sch, err := cron.ParseStandard("CRON_TZ=" + zone + " " + spec)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalid, err)
	}
	return sch, nil
}

func (s *DB) jitter() time.Duration {
	if s.cfg.Jitter <= 0 {
		return 0
	}
	return mrand.N(s.cfg.Jitter)
}

func (s *DB) check(ctx context.Context, id core.Identity) error {
	if ctx.Value(runningKey{}) != nil {
		return ErrRecursive
	}
	if !id.Valid() || id.Tenant != s.cfg.Tenant || id.Profile == "" {
		return fmt.Errorf("%w: identity", ErrInvalid)
	}
	return nil
}

// Add implements Scheduler.
func (s *DB) Add(ctx context.Context, id core.Identity, job Job) (string, error) {
	if err := s.check(ctx, id); err != nil {
		return "", err
	}
	if s.handler(job.Kind) == nil || len(job.Payload) > maxPayload || (len(job.Payload) > 0 && !json.Valid(job.Payload)) {
		return "", fmt.Errorf("%w: unknown kind or bad payload", ErrInvalid)
	}
	if job.Timezone == "" {
		job.Timezone = s.cfg.Timezone
	}
	now := s.cfg.Now()
	if job.Cron != "" {
		sch, err := schedule(job.Cron, job.Timezone)
		if err != nil {
			return "", err
		}
		next := sch.Next(now)
		if next.IsZero() {
			return "", fmt.Errorf("%w: the expression never runs", ErrInvalid)
		}
		for t, i := next, 0; i < 24; i++ {
			n := sch.Next(t)
			if n.Sub(t) < minInterval {
				return "", fmt.Errorf("%w: runs more often than every %s", ErrInvalid, minInterval)
			}
			t = n
		}
		job.NextRun = next.Add(s.jitter())
	} else if _, err := time.LoadLocation(job.Timezone); err != nil || !job.NextRun.After(now) {
		return "", fmt.Errorf("%w: a one-shot job needs a future time and a valid time zone", ErrInvalid)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("scheduler: add: %w", err)
	}
	defer tx.Rollback()
	if s.cfg.Limit != nil {
		if err := s.cfg.Limit(ctx, tx, id, job.Kind); err != nil {
			_ = tx.Rollback()
			return "", err
		}
	}
	var n int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM jobs WHERE profile_id = ? AND kind = ? AND state IN ('active', 'paused')",
		string(id.Profile), job.Kind).Scan(&n); err != nil {
		return "", fmt.Errorf("scheduler: add: %w", err)
	}
	if n >= maxJobs {
		return "", fmt.Errorf("%w: too many jobs", ErrInvalid)
	}
	jobID := "job_" + strings.ToLower(rand.Text())
	if err := s.insert(ctx, tx, jobID, id, job); err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("scheduler: add: %w", err)
	}
	s.Wake()
	return jobID, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func (s *DB) insert(ctx context.Context, x execer, jobID string, id core.Identity, job Job) error {
	b, err := json.Marshal(payload{
		Trust:        id.EffectiveTrust(),
		ProfileKind:  id.ProfileKind,
		Conversation: id.Conversation,
		Tainted:      job.Tainted,
		Data:         job.Payload,
	})
	if err != nil {
		return fmt.Errorf("scheduler: add: %w", err)
	}
	_, err = x.ExecContext(ctx, `INSERT INTO jobs (id, kind, profile_id, contact_id, payload_json, cron, timezone, next_run_at, created_at)
		VALUES (?, ?, ?, (SELECT id FROM contacts WHERE id = ?), ?, ?, ?, ?, ?)
		ON CONFLICT (id) DO UPDATE SET contact_id = excluded.contact_id, payload_json = excluded.payload_json, cron = excluded.cron,
			timezone = excluded.timezone, next_run_at = excluded.next_run_at, state = 'active', attempts = 0, error = NULL`,
		jobID, job.Kind, string(id.Profile), string(id.Principal), string(b), job.Cron, job.Timezone,
		job.NextRun.UnixMilli(), s.cfg.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("scheduler: add: %w", err)
	}
	return nil
}

// Touch schedules or reschedules an idle-triggered one-shot job for id.Conversation.
func (s *DB) Touch(ctx context.Context, id core.Identity, kind string, delay time.Duration) error {
	if err := s.check(ctx, id); err != nil {
		return err
	}
	if s.handler(kind) == nil || id.Conversation == "" || delay <= 0 {
		return fmt.Errorf("%w: idle trigger", ErrInvalid)
	}
	err := s.insert(ctx, s.cfg.DB, "idle:"+kind+":"+string(id.Conversation), id,
		Job{Kind: kind, Timezone: s.cfg.Timezone, NextRun: s.cfg.Now().Add(delay + s.jitter())})
	if err == nil {
		s.Wake()
	}
	return err
}

// Ensure keeps one recurring engine job identified by kind and profile.
func (s *DB) Ensure(ctx context.Context, id core.Identity, kind, spec string) error {
	if err := s.check(ctx, id); err != nil {
		return err
	}
	sch, err := schedule(spec, s.cfg.Timezone)
	if err != nil {
		return err
	}
	if s.handler(kind) == nil {
		return fmt.Errorf("%w: unknown kind", ErrInvalid)
	}
	jobID := "system:" + kind + ":" + string(id.Profile)
	var old string
	err = s.cfg.DB.QueryRowContext(ctx, "SELECT cron FROM jobs WHERE id = ? AND state = 'active' AND timezone = ?", jobID, s.cfg.Timezone).Scan(&old)
	if err == nil && old == spec {
		return nil
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("scheduler: ensure: %w", err)
	}
	return s.insert(ctx, s.cfg.DB, jobID, id, Job{Kind: kind, Cron: spec, Timezone: s.cfg.Timezone, NextRun: sch.Next(s.cfg.Now()).Add(s.jitter())})
}

// EnsureNamed keeps one recurring engine job identified by kind and name.
func (s *DB) EnsureNamed(ctx context.Context, id core.Identity, kind, name, spec, zone string, data json.RawMessage) error {
	if err := s.check(ctx, id); err != nil {
		return err
	}
	if zone == "" {
		zone = s.cfg.Timezone
	}
	sch, err := schedule(spec, zone)
	if err != nil {
		return err
	}
	if s.handler(kind) == nil || len(data) > maxPayload || !json.Valid(data) {
		return fmt.Errorf("%w: unknown kind or bad payload", ErrInvalid)
	}
	now := s.cfg.Now()
	for t, i := sch.Next(now), 0; i < 24; i++ {
		n := sch.Next(t)
		if n.Sub(t) < minInterval {
			return fmt.Errorf("%w: runs more often than every %s", ErrInvalid, minInterval)
		}
		t = n
	}
	jobID := "system:" + kind + ":" + name
	var oldCron, oldZone, oldPayload string
	err = s.cfg.DB.QueryRowContext(ctx, "SELECT cron, timezone, payload_json FROM jobs WHERE id = ? AND state = 'active'", jobID).
		Scan(&oldCron, &oldZone, &oldPayload)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("scheduler: ensure: %w", err)
	}
	if err == nil && oldCron == spec && oldZone == zone {
		var p payload
		if json.Unmarshal([]byte(oldPayload), &p) == nil && string(p.Data) == string(data) {
			return nil
		}
	}
	job := Job{Kind: kind, Profile: id.Profile, Cron: spec, Timezone: zone, Payload: data, NextRun: sch.Next(now).Add(s.jitter())}
	if s.cfg.Limit == nil || !errors.Is(err, sql.ErrNoRows) {
		return s.insert(ctx, s.cfg.DB, jobID, id, job)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("scheduler: ensure: %w", err)
	}
	defer tx.Rollback()
	if err := s.cfg.Limit(ctx, tx, id, kind); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := s.insert(ctx, tx, jobID, id, job); err != nil {
		return err
	}
	return tx.Commit()
}

// PruneNamed deletes named system jobs of kind not present in keep.
func (s *DB) PruneNamed(ctx context.Context, kind string, keep []string) error {
	rows, err := s.cfg.DB.QueryContext(ctx, "SELECT id FROM jobs WHERE kind = ? AND id LIKE 'system:%'", kind)
	if err != nil {
		return fmt.Errorf("scheduler: prune: %w", err)
	}
	var stale []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return fmt.Errorf("scheduler: prune: %w", err)
		}
		if !slices.Contains(keep, strings.TrimPrefix(id, "system:"+kind+":")) {
			stale = append(stale, id)
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return fmt.Errorf("scheduler: prune: %w", err)
	}
	for _, id := range stale {
		if _, err := s.cfg.DB.ExecContext(ctx, "DELETE FROM jobs WHERE id = ?", id); err != nil {
			return fmt.Errorf("scheduler: prune: %w", err)
		}
	}
	return nil
}

const visible = `profile_id = ? AND (? OR contact_id = ?)`

func visibleArgs(id core.Identity) []any {
	return []any{string(id.Profile), id.EffectiveTrust() >= core.TrustOwner, string(id.Principal)}
}

// List implements Scheduler.
func (s *DB) List(ctx context.Context, id core.Identity) ([]Job, error) {
	if !id.Valid() || id.Tenant != s.cfg.Tenant {
		return nil, fmt.Errorf("%w: identity", ErrInvalid)
	}
	rows, err := s.cfg.DB.QueryContext(ctx, `SELECT id, kind, profile_id, payload_json, cron, timezone, next_run_at FROM jobs
		WHERE state IN ('active', 'paused') AND `+visible+` ORDER BY next_run_at, id`, visibleArgs(id)...)
	if err != nil {
		return nil, fmt.Errorf("scheduler: list: %w", err)
	}
	defer rows.Close()
	var out []Job
	for rows.Next() {
		j, _, err := scan(rows)
		if errors.Is(err, errBadPayload) {
			slog.Error("scheduler: skipping job with unreadable payload", "job", j.ID)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("scheduler: list: %w", err)
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// errBadPayload marks a job row whose payload cannot be decoded.
var errBadPayload = errors.New("scheduler: unreadable job payload")

type scanner interface{ Scan(...any) error }

func scan(r scanner, extra ...any) (Job, payload, error) {
	var j Job
	var p payload
	var raw string
	var next int64
	if err := r.Scan(append([]any{&j.ID, &j.Kind, &j.Profile, &raw, &j.Cron, &j.Timezone, &next}, extra...)...); err != nil {
		return j, p, err
	}
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		return j, p, fmt.Errorf("%w: %v", errBadPayload, err)
	}
	j.Payload, j.NextRun = p.Data, time.UnixMilli(next)
	return j, p, nil
}

// Cancel implements Scheduler.
func (s *DB) Cancel(ctx context.Context, id core.Identity, jobID string) error {
	if !id.Valid() || id.Tenant != s.cfg.Tenant {
		return fmt.Errorf("%w: identity", ErrInvalid)
	}
	res, err := s.cfg.DB.ExecContext(ctx, "DELETE FROM jobs WHERE id = ? AND "+visible, append([]any{jobID}, visibleArgs(id)...)...)
	if err != nil {
		return fmt.Errorf("scheduler: cancel: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return ErrNotFound
	}
	s.Wake()
	return nil
}

func (s *DB) claim(ctx context.Context) (Job, payload, core.PrincipalID, int, bool, error) {
	var j Job
	var p payload
	var contact core.PrincipalID
	var attempts int
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return j, p, contact, 0, false, err
	}
	defer tx.Rollback()
	now := s.cfg.Now()
	var dead bool
	for range 100 {
		j, p, contact, attempts, dead, err = s.claimOne(ctx, tx, now)
		if err != nil || !dead {
			break
		}
	}
	if errors.Is(err, sql.ErrNoRows) || (err == nil && dead) {
		return j, p, contact, 0, false, tx.Commit()
	}
	if err != nil {
		return j, p, contact, 0, false, err
	}
	return j, p, contact, attempts, true, tx.Commit()
}

// claimOne leases the next due job inside tx. dead reports that the row was
// unreadable or exhausted and was dead-lettered, so the caller should look at
// the next one instead of stalling every later job behind it.
func (s *DB) claimOne(ctx context.Context, tx *sql.Tx, now time.Time) (j Job, p payload, contact core.PrincipalID, attempts int, dead bool, err error) {
	j, p, err = scan(tx.QueryRowContext(ctx, `SELECT id, kind, profile_id, payload_json, cron, timezone, next_run_at,
		IFNULL(contact_id, ''), attempts FROM jobs
		WHERE state = 'active' AND next_run_at <= ? AND (lease_until IS NULL OR lease_until < ?) ORDER BY next_run_at, id LIMIT 1`,
		now.UnixMilli(), now.UnixMilli()), &contact, &attempts)
	if errors.Is(err, errBadPayload) {
		slog.Error("scheduler: dead-lettering job with unreadable payload", "job", j.ID, "kind", j.Kind)
		return j, p, contact, 0, true, s.deadLetter(ctx, tx, j.ID, "unreadable payload")
	}
	if err != nil {
		return j, p, contact, 0, false, err
	}
	if _, ok := knownKinds[p.ProfileKind]; !ok {
		slog.Error("scheduler: dead-lettering job with unknown profile kind", "job", j.ID, "kind", j.Kind)
		return j, p, contact, 0, true, s.deadLetter(ctx, tx, j.ID, "unknown profile kind")
	}
	if j.Cron == "" && attempts >= maxAttempts {
		// A one-shot that was claimed maxAttempts times without finishing keeps
		// crashing the engine: stop retrying it.
		slog.Error("scheduler: dead-lettering one-shot job that exceeded its attempts", "job", j.ID, "kind", j.Kind)
		return j, p, contact, 0, true, s.deadLetter(ctx, tx, j.ID, "max attempts exceeded")
	}
	// The attempt is counted at claim, so a run that never reaches finish (crash)
	// still counts.
	attempts++
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET lease_until = ?, attempts = ? WHERE id = ?", now.Add(s.cfg.Lease).UnixMilli(), attempts, j.ID); err != nil {
		return j, p, contact, 0, false, err
	}
	return j, p, contact, attempts, false, nil
}

func (s *DB) deadLetter(ctx context.Context, tx *sql.Tx, id, reason string) error {
	_, err := tx.ExecContext(ctx, "UPDATE jobs SET state = 'dead', lease_until = NULL, error = ? WHERE id = ?", reason, id)
	return err
}

// knownKinds lists the profile kinds a stored job may carry (including the
// zero kind of engine jobs).
var knownKinds = map[core.ProfileKind]struct{}{
	"": {}, core.ProfileOwner: {}, core.ProfileStaff: {}, core.ProfileCustomer: {}, core.ProfilePublic: {},
}

// RunDue runs all due jobs one at a time and returns how many ran.
func (s *DB) RunDue(ctx context.Context) (int, error) {
	ran := 0
	for ctx.Err() == nil && (s.cfg.Paused == nil || !s.cfg.Paused(ctx)) && ran < 1000 {
		j, p, contact, attempts, ok, err := s.claim(ctx)
		if err != nil {
			return ran, fmt.Errorf("scheduler: claim: %w", err)
		}
		if !ok {
			return ran, nil
		}
		ran++
		principal := contact
		if principal == "" {
			principal = core.PrincipalID("job:" + j.ID)
		}
		clampedTrust := min(p.Trust, core.ProfileMaxTrust(p.ProfileKind))
		if p.Tainted {
			// Created from a tainted turn: the stored prompt may be injected, so it
			// runs fully untrusted (every external or sensitive call needs approval).
			clampedTrust = core.TrustUntrusted
		}
		var runErr error
		if contact != "" && s.cfg.CurrentTrust != nil {
			cur, terr := s.cfg.CurrentTrust(ctx, j.Profile, contact)
			if terr != nil {
				runErr = fmt.Errorf("scheduler: trust check: %w", terr)
			} else {
				clampedTrust = min(clampedTrust, cur)
			}
		}
		if runErr == nil {
			runErr = s.run(ctx, core.Identity{
				Tenant:       s.cfg.Tenant,
				Profile:      j.Profile,
				ProfileKind:  p.ProfileKind,
				Principal:    principal,
				Trust:        clampedTrust,
				Origin:       core.OriginJob,
				Conversation: p.Conversation,
				Turn:         core.TurnID("job_" + rand.Text()),
			}, j)
		}
		if runErr != nil && ctx.Err() != nil {
			// Shutdown, not a failed run: give the attempt back and release the lease.
			if _, err := s.cfg.DB.ExecContext(context.WithoutCancel(ctx), "UPDATE jobs SET lease_until = NULL, attempts = MAX(attempts - 1, 0) WHERE id = ?", j.ID); err != nil {
				return ran, fmt.Errorf("scheduler: release: %w", err)
			}
			return ran, ctx.Err()
		}
		if runErr != nil {
			slog.Error("scheduler: job failed", "job", j.ID, "kind", j.Kind, "attempts", attempts, "class", errClass(runErr))
		}
		if err := s.finish(context.WithoutCancel(ctx), j, attempts, runErr); err != nil {
			return ran, fmt.Errorf("scheduler: finish: %w", err)
		}
	}
	return ran, ctx.Err()
}

func (s *DB) run(ctx context.Context, id core.Identity, j Job) (err error) {
	h := s.handler(j.Kind)
	if h == nil {
		return fmt.Errorf("%w: no handler for this kind", ErrPermanent)
	}
	// The handler must stop before the lease expires, or a second poller could
	// claim the same job while it is still running.
	ctx, cancel := context.WithTimeout(context.WithValue(ctx, runningKey{}, true), s.cfg.Lease-min(s.cfg.Lease/10, 30*time.Second))
	defer cancel()
	defer func() {
		if p := recover(); p != nil {
			slog.Error("scheduler: job panicked", "job", j.ID, "kind", j.Kind, "panic_type", fmt.Sprintf("%T", p))
			err = errJobPanicked
		}
	}()
	return h(ctx, id, j)
}

// finish transitions a job after a run.
//
// Finding 3.4 fix: recurring (cron) jobs are ALWAYS rescheduled to their next
// cron slot even past maxAttempts consecutive failures; only one-shot jobs
// transition to state='dead' when attempts >= maxAttempts.
func (s *DB) finish(ctx context.Context, j Job, attempts int, runErr error) error {
	now := s.cfg.Now()
	state, next, message := "active", j.NextRun, any(nil)
	if runErr != nil {
		// attempts was already incremented at claim. Only a class is stored: the
		// error text can carry message content.
		message = "job failed: " + errClass(runErr)
	} else {
		attempts = 0
	}
	switch {
	case errors.Is(runErr, ErrPermanent):
		state = "dead"
	case j.Cron != "":
		sch, err := schedule(j.Cron, j.Timezone)
		if err != nil {
			state, message = "dead", err.Error()
		} else {
			// Recurring cron jobs stay active across transient failures and
			// advance to the next slot from now (missed runs collapse to one).
			next = sch.Next(now).Add(s.jitter())
		}
	case runErr == nil:
		state = "done"
	case attempts >= maxAttempts:
		state = "dead"
	default:
		shift := min(attempts, 10)
		next = now.Add(time.Minute << shift)
	}
	tx, err := s.cfg.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// A job touched while it ran keeps its new time.
	if _, err := tx.ExecContext(ctx, `UPDATE jobs SET state = ?, next_run_at = ?, attempts = ?, error = ?
		WHERE id = ? AND next_run_at = ?`, state, next.UnixMilli(), attempts, message, j.ID, j.NextRun.UnixMilli()); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, "UPDATE jobs SET lease_until = NULL, last_run_at = ? WHERE id = ?", now.UnixMilli(), j.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if runErr != nil && s.cfg.OnExhausted != nil && (state == "dead" || (j.Cron != "" && attempts >= maxAttempts && attempts%maxAttempts == 0)) {
		s.cfg.OnExhausted(ctx, j, attempts)
	}
	return nil
}

// ErrPermanent marks a job error that cannot succeed if retried.
var ErrPermanent = errors.New("scheduler: permanent job failure")

var errJobPanicked = errors.New("job panicked")

// errClass returns a short content-free class for a handler error.
func errClass(err error) string {
	switch {
	case errors.Is(err, ErrPermanent):
		return "permanent"
	case errors.Is(err, errJobPanicked):
		return "panic"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fmt.Sprintf("error:%T", err)
	}
}

// Run polls for due jobs until ctx ends. onError receives scheduler-level errors.
func (s *DB) Run(ctx context.Context, onError func(error)) {
	t := time.NewTicker(s.cfg.Poll)
	defer t.Stop()
	for {
		if _, err := s.RunDue(ctx); err != nil && ctx.Err() == nil {
			if onError != nil {
				onError(err)
			} else {
				slog.Error("scheduler: run due failed", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
