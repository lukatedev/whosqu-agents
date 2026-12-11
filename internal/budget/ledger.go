// Package budget implements durable reserve-then-settle accounting.
package budget

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var ErrLimit = errors.New("model budget exhausted")

// ErrReservationNotFound reports a finish for a reservation that does not exist.
var ErrReservationNotFound = errors.New("budget reservation not found")

// ErrReservationFinalized reports a finish that conflicts with the state the
// reservation already reached (for example Settle after Release).
var ErrReservationFinalized = errors.New("budget reservation already finalized")

const DefaultOwnerReservePercent = 25

type Amount struct {
	Tokens, MicroUSD int64
}

type Config struct {
	Daily, Monthly      Amount // Zero ceilings are unlimited.
	HostDailyMicroUSD   int64
	OwnerReservePercent int // Zero uses the default.
}

type Ledger struct {
	store ext.Store
	id    core.TenantID
	zone  *time.Location
	cfg   Config
	warn  atomic.Int32
	// notify is called when a reservation leaves the day's spend at or above a
	// threshold. It must be quick and non-blocking.
	notify atomic.Pointer[func(day string, percent int)]
}

func New(store ext.Store, tenant core.Tenant, cfg Config) (*Ledger, error) {
	if store == nil || !core.ValidTenantID(tenant.ID) || !cfg.Daily.valid() || !cfg.Monthly.valid() ||
		cfg.HostDailyMicroUSD < 0 || cfg.OwnerReservePercent < 0 || cfg.OwnerReservePercent > 100 {
		return nil, errors.New("invalid budget configuration")
	}
	zone, err := time.LoadLocation(tenant.Timezone)
	if err != nil {
		return nil, err
	}
	if cfg.OwnerReservePercent == 0 {
		cfg.OwnerReservePercent = DefaultOwnerReservePercent
	}
	l := &Ledger{store: store, id: tenant.ID, zone: zone, cfg: cfg}
	l.SetWarnPercent(80)
	return l, nil
}

func (l *Ledger) SetWarnPercent(percent int) {
	l.warn.Store(int32(min(100, max(0, percent))))
}

func (l *Ledger) WarnPercent() int { return int(l.warn.Load()) }

// SetNotifier registers f for daily-threshold crossings: the warn percent and
// 100. It reports every settlement that finds the day's settled spend at or
// above a threshold, and every reservation the daily limit denies (100), so the
// caller deduplicates per day.
func (l *Ledger) SetNotifier(f func(day string, percent int)) {
	if f == nil {
		l.notify.Store(nil)
		return
	}
	l.notify.Store(&f)
}

func pctOf(value, limit int64) int {
	if limit <= 0 || value <= 0 {
		return 0
	}
	return int(min(value*100/limit, 1000))
}

// notifyDaily reports the thresholds the day's settled spend has reached. Failures to
// measure are ignored: a warning must never fail a reservation.
func (l *Ledger) notifyDaily(ctx context.Context, db *sql.DB, day string) {
	f := l.notify.Load()
	limit := l.cfg.Daily
	if f == nil || limit == (Amount{}) {
		return
	}
	// Settled spend only: open reservations are estimates that may be released
	// unused, and counting them would warn about money never spent. Exhaustion
	// by reservations is reported separately, where Reserve denies.
	var tokens, cost int64
	err := db.QueryRowContext(ctx, `SELECT coalesce(sum(input_tokens + output_tokens + thinking_tokens),0),
			coalesce(sum(cost_micro_usd),0) FROM usage WHERE day = ?`, day).Scan(&tokens, &cost)
	if err != nil {
		return
	}
	pct := max(pctOf(tokens, limit.Tokens), pctOf(cost, limit.MicroUSD))
	if w := l.WarnPercent(); w > 0 && w < 100 && pct >= w {
		(*f)(day, w)
	}
	if pct >= 100 {
		(*f)(day, 100)
	}
}

func (a Amount) valid() bool { return a.Tokens >= 0 && a.MicroUSD >= 0 }

type Reservation struct {
	ledger               *Ledger
	id                   core.Identity
	key, day, hostDay    string
	model, purpose, date string
	estimate             Amount
}

// Key identifies the reservation in logs. It holds no secret or content.
func (r *Reservation) Key() string { return r.key }

type Restriction struct {
	DailyMicroUSD       int64
	OwnerReservePercent int
}

func (l *Ledger) Reserve(ctx context.Context, id core.Identity, model, purpose, priceDate string, estimate Amount, timeout time.Duration, restrictions ...Restriction) (*Reservation, error) {
	if !id.Valid() || id.Tenant != l.id {
		return nil, core.ErrInvalidIdentity
	}
	if !estimate.valid() || model == "" || priceDate == "" {
		return nil, errors.New("invalid model reservation")
	}
	var random [16]byte
	if _, err := rand.Read(random[:]); err != nil {
		return nil, err
	}
	db, release, err := l.store.Tenant(ctx, l.id)
	if err != nil {
		return nil, err
	}
	defer release()
	now := time.Now()
	r := &Reservation{ledger: l, id: id, key: hex.EncodeToString(random[:]), day: now.In(l.zone).Format(time.DateOnly),
		hostDay: now.UTC().Format(time.DateOnly), model: model, purpose: purpose, date: priceDate, estimate: estimate}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	kind := id.ProfileKind
	if id.EffectiveTrust() < core.TrustStaff {
		// An unprivileged identity on a privileged profile draws from the guest pool.
		if kind != core.ProfileCustomer {
			kind = core.ProfilePublic
		}
	}
	// The insert acquires the SQLite write lock before reading either total.
	// Holding the lock through commit makes the limits atomic across Ledger instances.
	_, err = tx.ExecContext(ctx, `INSERT INTO budget_reservations
		(id, profile_id, profile_kind, model, purpose, day, tokens, cost_micro_usd, price_date, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`, r.key, id.Profile, kind, model, purpose, r.day,
		estimate.Tokens, estimate.MicroUSD, priceDate, now.Add(max(time.Minute, timeout)+time.Minute).UnixMilli(), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	daily := l.cfg.Daily
	reserve := l.cfg.OwnerReservePercent
	for _, restriction := range restrictions {
		if restriction.DailyMicroUSD < 0 || restriction.OwnerReservePercent < 0 || restriction.OwnerReservePercent > 100 {
			return nil, errors.New("invalid budget restriction")
		}
		if cap := restriction.DailyMicroUSD; cap > 0 && (daily.MicroUSD == 0 || cap < daily.MicroUSD) {
			daily.MicroUSD = cap
		}
		reserve = max(reserve, restriction.OwnerReservePercent)
	}
	if err := l.check(ctx, tx, r.day, r.day, daily, kind, reserve); err != nil {
		if errors.Is(err, ErrLimit) {
			if f := l.notify.Load(); f != nil {
				(*f)(r.day, 100)
			}
		}
		return nil, err
	}
	if err := l.check(ctx, tx, r.day[:7]+"-01", r.day, l.cfg.Monthly, kind, reserve); err != nil {
		return nil, err
	}
	if err := l.changeHost(ctx, r.hostDay, estimate.MicroUSD, true); err != nil {
		return nil, err
	}
	// Across two SQLite files a crash may retain a host hold. Keeping it in
	// that UTC day's total is fail-closed even if the tenant commit is uncertain.
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return r, nil
}

func (l *Ledger) check(ctx context.Context, tx *sql.Tx, start, end string, limit Amount, kind core.ProfileKind, reserve int) error {
	if limit == (Amount{}) {
		return nil
	}
	var total, guest Amount
	err := tx.QueryRowContext(ctx, `SELECT coalesce(sum(tokens),0), coalesce(sum(cost),0),
		coalesce(sum(CASE WHEN kind NOT IN ('staff','owner') THEN tokens ELSE 0 END),0),
		coalesce(sum(CASE WHEN kind NOT IN ('staff','owner') THEN cost ELSE 0 END),0)
		FROM (
			SELECT input_tokens + output_tokens + thinking_tokens AS tokens, cost_micro_usd AS cost, profile_kind AS kind
			FROM usage WHERE day BETWEEN ? AND ?
			UNION ALL
			SELECT tokens, cost_micro_usd, profile_kind FROM budget_reservations
			WHERE state = 'open' AND day BETWEEN ? AND ?
		)`, start, end, start, end).Scan(&total.Tokens, &total.MicroUSD, &guest.Tokens, &guest.MicroUSD)
	if err != nil {
		return err
	}
	if exceeds(total.Tokens, limit.Tokens, 100) || exceeds(total.MicroUSD, limit.MicroUSD, 100) {
		return ErrLimit
	}
	share := 100 - reserve
	if kind != core.ProfileOwner && kind != core.ProfileStaff &&
		(exceeds(guest.Tokens, limit.Tokens, share) || exceeds(guest.MicroUSD, limit.MicroUSD, share)) {
		return ErrLimit
	}
	return nil
}

func exceeds(value, limit int64, share int) bool {
	p := int64(share)
	return limit > 0 && value > limit/100*p+limit%100*p/100
}

func (l *Ledger) changeHost(ctx context.Context, day string, delta int64, enforce bool) error {
	if delta == 0 {
		return nil
	}
	db := l.store.Engine()
	if db == nil {
		return errors.New("host budget database unavailable")
	}
	if delta < 0 {
		res, err := db.ExecContext(ctx, `UPDATE host_budget_day SET cost_micro_usd = cost_micro_usd + ?
			WHERE day = ? AND cost_micro_usd >= ?`, delta, day, -delta)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n != 1 {
			return errors.New("host budget hold missing")
		}
		return err
	}
	cap := l.cfg.HostDailyMicroUSD
	res, err := db.ExecContext(ctx, `INSERT INTO host_budget_day(day, cost_micro_usd)
		SELECT ?, ? WHERE ? = 0 OR ? <= ?
		ON CONFLICT(day) DO UPDATE SET cost_micro_usd = host_budget_day.cost_micro_usd + excluded.cost_micro_usd
		WHERE host_budget_day.cost_micro_usd <= 9223372036854775807 - excluded.cost_micro_usd
		AND (? = 0 OR host_budget_day.cost_micro_usd <= ? - excluded.cost_micro_usd)`,
		day, delta, capFor(enforce, cap), delta, cap, capFor(enforce, cap), cap)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err == nil && n != 1 {
		return ErrLimit
	}
	return err
}

func capFor(enforce bool, cap int64) int64 {
	if enforce {
		return cap
	}
	return 0
}

func (r *Reservation) Release(ctx context.Context) error {
	return r.finish(ctx, "released", core.Usage{}, 0)
}

// ChargeEstimate conservatively settles a call whose response or usage was lost.
func (r *Reservation) ChargeEstimate(ctx context.Context) error {
	return r.finish(ctx, "settled", core.Usage{InputTokens: int(r.estimate.Tokens)}, r.estimate.MicroUSD)
}

func (r *Reservation) Settle(ctx context.Context, usage core.Usage, cost int64) error {
	if usage.InputTokens < 0 || usage.CachedTokens < 0 || usage.CachedTokens > usage.InputTokens ||
		usage.OutputTokens < 0 || usage.ThinkingTokens < 0 || cost < 0 {
		return errors.New("invalid model usage")
	}
	return r.finish(ctx, "settled", usage, cost)
}

func (r *Reservation) finish(ctx context.Context, state string, usage core.Usage, cost int64) error {
	l := r.ledger
	db, release, err := l.store.Tenant(ctx, r.id.Tenant)
	if err != nil {
		return err
	}
	defer release()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now().UnixMilli()
	result, err := tx.ExecContext(ctx, `UPDATE budget_reservations SET state = ?, settled_at = ? WHERE id = ? AND state = 'open'`, state, now, r.key)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		// Finishing twice into the same state is idempotent; anything else
		// is a lost or conflicting reservation and must not pass silently.
		var current string
		err := tx.QueryRowContext(ctx, `SELECT state FROM budget_reservations WHERE id = ?`, r.key).Scan(&current)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ErrReservationNotFound
		case err != nil:
			return err
		case current == state:
			return nil
		}
		return fmt.Errorf("%w: %s", ErrReservationFinalized, current)
	}
	if state == "settled" {
		_, err = tx.ExecContext(ctx, `INSERT INTO usage (reservation_id, day, profile_id, profile_kind, principal_id,
			conversation_id, model, purpose, input_tokens, cached_tokens, output_tokens, thinking_tokens, cost_micro_usd, price_date, created_at)
			SELECT id, day, profile_id, profile_kind, ?, ?, model, purpose, ?, ?, ?, ?, ?, price_date, ?
			FROM budget_reservations WHERE id = ?`, r.id.Principal, r.id.Conversation, usage.InputTokens,
			usage.CachedTokens, usage.OutputTokens, usage.ThinkingTokens, cost, now, r.key)
		if err != nil {
			return err
		}
	}
	delta := cost - r.estimate.MicroUSD
	if delta > 0 {
		if err := r.correctHostHold(ctx, delta); err != nil {
			return fmt.Errorf("raise host budget charge: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if state == "settled" {
		l.notifyDaily(ctx, db, r.day)
	}
	if delta < 0 {
		return r.correctHostHold(ctx, delta)
	}
	return nil
}

func (r *Reservation) correctHostHold(ctx context.Context, delta int64) error {
	err := r.ledger.changeHost(ctx, r.hostDay, delta, false)
	if err != nil {
		slog.Warn("budget: host hold correction failed", "tenant", r.ledger.id, "reservation", r.key,
			"day", r.hostDay, "delta_micro_usd", delta, "error", err)
	}
	return err
}

// Sweep charges the full estimate for open reservations past their expiry, as
// ChargeEstimate does, so a crash or failed settlement cannot leave a hold
// forever. P8 calls it at startup and on a timer. It returns how many
// reservations were charged and the joined errors of those that failed.
func (l *Ledger) Sweep(ctx context.Context) (int, error) {
	db, release, err := l.store.Tenant(ctx, l.id)
	if err != nil {
		return 0, err
	}
	defer release()
	rows, err := db.QueryContext(ctx, `SELECT id, profile_id, tokens, cost_micro_usd, created_at
		FROM budget_reservations WHERE state = 'open' AND expires_at < ? ORDER BY expires_at LIMIT 500`, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	var expired []*Reservation
	for rows.Next() {
		var profile string
		var created int64
		r := &Reservation{ledger: l}
		if err := rows.Scan(&r.key, &profile, &r.estimate.Tokens, &r.estimate.MicroUSD, &created); err != nil {
			_ = rows.Close()
			return 0, err
		}
		r.id = core.Identity{Tenant: l.id, Profile: core.ProfileID(profile)}
		r.hostDay = time.UnixMilli(created).UTC().Format(time.DateOnly)
		expired = append(expired, r)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return 0, err
	}
	var failures []error
	charged := 0
	for _, r := range expired {
		if err := r.ChargeEstimate(ctx); err != nil {
			failures = append(failures, fmt.Errorf("sweep reservation %s: %w", r.key, err))
			continue
		}
		charged++
		slog.Warn("budget reservation expired and was charged at its estimate", "tenant", string(l.id), "reservation", r.key)
	}
	return charged, errors.Join(failures...)
}
