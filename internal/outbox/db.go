package outbox

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ErrTenantMismatch means a message or progress operation targets another tenant.
var ErrTenantMismatch = errors.New("outbox: tenant mismatch")

// DB is the Outbox and OutboxProgress store of one tenant.
type DB struct {
	db     *sql.DB
	tenant core.TenantID
	now    func() time.Time
}

var (
	_ Outbox             = (*DB)(nil)
	_ ext.OutboxProgress = (*DB)(nil)
)

// New returns the outbox of tenant over db.
func New(db *sql.DB, tenant core.TenantID) (*DB, error) {
	if db == nil || !core.ValidTenantID(tenant) {
		return nil, fmt.Errorf("outbox: database and valid tenant are required: %w", core.ErrInvalidIdentity)
	}
	return &DB{db: db, tenant: tenant, now: time.Now}, nil
}

// Tenant returns the tenant ID that owns this outbox.
func (d *DB) Tenant() core.TenantID { return d.tenant }

// Enqueue implements Outbox.
func (d *DB) Enqueue(ctx context.Context, msg core.OutboundMessage) error {
	return Enqueue(ctx, d.db, d.tenant, msg, d.now().UnixMilli())
}

// Execer is a database or a transaction.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Enqueue queues msg through db (which may be a transaction) for tenant.
// msg.TenantID MUST be valid and match tenant. at is Unix milliseconds.
func Enqueue(ctx context.Context, db Execer, tenant core.TenantID, msg core.OutboundMessage, at int64) error {
	if !core.ValidTenantID(tenant) || msg.TenantID != tenant {
		return ErrTenantMismatch
	}
	if msg.IdempotencyKey == "" || msg.Channel == "" || msg.Account == "" || msg.ChatID == "" {
		return errors.New("outbox: idempotency key, channel, account and chat are required")
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return fmt.Errorf("outbox: encode: %w", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO outbox (idempotency_key, channel, account, chat_id, payload_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (idempotency_key) DO NOTHING`,
		msg.IdempotencyKey, msg.Channel, msg.Account, msg.ChatID, string(payload), at); err != nil {
		return fmt.Errorf("outbox: enqueue: %w", err)
	}
	return nil
}

// Claim implements Outbox.
func (d *DB) Claim(ctx context.Context, limit int, lease time.Duration) ([]Item, error) {
	return d.claim(ctx, limit, lease, "", "")
}

// ClaimMessages claims normal messages, leaving operator alerts to their own sender.
func (d *DB) ClaimMessages(ctx context.Context, limit int, lease time.Duration) ([]Item, error) {
	return d.claim(ctx, limit, lease, "AND idempotency_key NOT GLOB ?4", escapeGLOB(AlertPrefix)+"*")
}

// ClaimAlerts claims only operator alerts.
func (d *DB) ClaimAlerts(ctx context.Context, limit int, lease time.Duration) ([]Item, error) {
	return d.claim(ctx, limit, lease, "AND idempotency_key GLOB ?4", escapeGLOB(AlertPrefix)+"*")
}

func (d *DB) claim(ctx context.Context, limit int, lease time.Duration, filter, pattern string) ([]Item, error) {
	if limit <= 0 {
		return nil, nil
	}
	now := d.now()
	args := []any{now.Add(lease).UnixMilli(), now.UnixMilli(), limit}
	if filter != "" {
		args = append(args, pattern)
	}
	rows, err := d.db.QueryContext(ctx, `UPDATE outbox SET state = 'claimed', attempts = attempts + 1, lease_until = ?1
		WHERE id IN (SELECT id FROM outbox
			WHERE ((state = 'pending' AND next_attempt_at <= ?2) OR (state = 'claimed' AND lease_until <= ?2)) `+filter+`
			ORDER BY created_at, id LIMIT ?3)
		RETURNING id, payload_json, attempts`,
		args...)
	if err != nil {
		return nil, fmt.Errorf("outbox: claim: %w", err)
	}
	defer rows.Close()
	var got []Item
	for rows.Next() {
		var it Item
		var payload string
		if err := rows.Scan(&it.ID, &payload, &it.Attempts); err != nil {
			return nil, fmt.Errorf("outbox: claim: %w", err)
		}
		if err := json.Unmarshal([]byte(payload), &it.Message); err != nil {
			return nil, fmt.Errorf("outbox: item %d: %w", it.ID, err)
		}
		if it.Message.TenantID != d.tenant {
			return nil, fmt.Errorf("outbox: item %d: %w", it.ID, ErrTenantMismatch)
		}
		got = append(got, it)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("outbox: claim: %w", err)
	}
	slices.SortFunc(got, func(a, b Item) int { return cmp.Compare(a.ID, b.ID) })
	return got, nil
}

// Sent implements Outbox and clears durable piece progress for the completed item.
func (d *DB) Sent(ctx context.Context, id int64, platformID string) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: sent: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE outbox SET state = 'sent', platform_id = ?, sent_at = ?, lease_until = NULL, error = NULL, dead_at = NULL
		WHERE id = ?`, platformID, d.now().UnixMilli(), id); err != nil {
		return fmt.Errorf("outbox: sent: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM outbox_progress WHERE outbox_id = ?`, id); err != nil {
		return fmt.Errorf("outbox: clear progress: %w", err)
	}
	return tx.Commit()
}

// Fail implements Outbox. A zero retryAt marks the item dead and removes its
// outbox_progress rows so dead items never accumulate stale state (finding 2.9).
// A non-zero retryAt preserves outbox_progress so the next attempt resumes from
// the first unsent piece (finding 2.3).
func (d *DB) Fail(ctx context.Context, id int64, reason string, retryAt time.Time) error {
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("outbox: fail: %w", err)
	}
	defer tx.Rollback()
	state, next := "dead", int64(0)
	var deadAt any = d.now().UnixMilli()
	if !retryAt.IsZero() {
		state, next, deadAt = "pending", retryAt.UnixMilli(), nil
	}
	if _, err := tx.ExecContext(ctx, "UPDATE outbox SET state = ?, next_attempt_at = ?, lease_until = NULL, error = ?, dead_at = ? WHERE id = ?",
		state, next, reason, deadAt, id); err != nil {
		return fmt.Errorf("outbox: fail: %w", err)
	}
	if state == "dead" {
		if _, err := tx.ExecContext(ctx, `DELETE FROM outbox_progress WHERE outbox_id = ?`, id); err != nil {
			return fmt.Errorf("outbox: clear dead progress: %w", err)
		}
	}
	return tx.Commit()
}

// Recover makes every claimed regular item pending again after a restart.
func (d *DB) Recover(ctx context.Context) error {
	return d.exec(ctx, "UPDATE outbox SET state = 'pending', lease_until = NULL WHERE state = 'claimed' AND idempotency_key NOT GLOB ?", escapeGLOB(AlertPrefix)+"*")
}

// RecoverAlerts releases claims left by a previous engine run.
func (d *DB) RecoverAlerts(ctx context.Context) error {
	return d.exec(ctx, "UPDATE outbox SET state = 'pending', lease_until = NULL WHERE state = 'claimed' AND idempotency_key GLOB ?", escapeGLOB(AlertPrefix)+"*")
}

// Pending reports whether any regular message is still to be sent.
func (d *DB) Pending(ctx context.Context) (bool, error) {
	var ok bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM outbox WHERE state IN ('pending', 'claimed') AND idempotency_key NOT GLOB ?)", escapeGLOB(AlertPrefix)+"*").Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("outbox: pending: %w", err)
	}
	return ok, nil
}

func (d *DB) exec(ctx context.Context, q string, args ...any) error {
	if _, err := d.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("outbox: update: %w", err)
	}
	return nil
}

// FindAskPoll resolves a delivered operator question poll by its platform message id.
func (d *DB) FindAskPoll(ctx context.Context, platformID string) (string, *core.Poll, error) {
	var key, payload string
	err := d.db.QueryRowContext(ctx, `SELECT idempotency_key, payload_json FROM outbox
		WHERE platform_id = ? AND state = 'sent' AND idempotency_key GLOB ?`, platformID, escapeGLOB(AlertPrefix+"ask:")+"*").Scan(&key, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var msg core.OutboundMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		return "", nil, err
	}
	if msg.TenantID != d.tenant {
		return "", nil, ErrTenantMismatch
	}
	return key, msg.Poll, nil
}

// FindPoll resolves a delivered message to its poll in the same channel and chat.
func (d *DB) FindPoll(ctx context.Context, channel, account, chat, platformID string) (string, *core.Poll, error) {
	var key, payload string
	err := d.db.QueryRowContext(ctx, `SELECT idempotency_key, payload_json FROM outbox
		WHERE channel = ? AND account = ? AND chat_id = ? AND platform_id = ? AND state = 'sent'`,
		channel, account, chat, platformID).Scan(&key, &payload)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	var msg core.OutboundMessage
	if err := json.Unmarshal([]byte(payload), &msg); err != nil {
		return "", nil, err
	}
	if msg.TenantID != d.tenant {
		return "", nil, ErrTenantMismatch
	}
	return key, msg.Poll, nil
}
