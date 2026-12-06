package outbox

import (
	"context"
	"strings"
	"time"
)

// AlertPrefix reserves outbox keys for the operator alert sender.
const AlertPrefix = "owner-alert:"

// escapeGLOB escapes SQLite GLOB metacharacters (*, ?, [) so a caller-provided
// prefix matches only literal characters before the trailing wildcard '*'.
func escapeGLOB(prefix string) string {
	var b strings.Builder
	b.Grow(len(prefix))
	for i := 0; i < len(prefix); i++ {
		switch prefix[i] {
		case '*':
			b.WriteString("[*]")
		case '?':
			b.WriteString("[?]")
		case '[':
			b.WriteString("[[]")
		default:
			b.WriteByte(prefix[i])
		}
	}
	return b.String()
}

// HasAlert reports whether an alert with the given literal prefix still needs
// delivery or has been sent since cutoff.
func (d *DB) HasAlert(ctx context.Context, prefix string, cutoff time.Time) (bool, error) {
	var found bool
	err := d.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM outbox
		WHERE idempotency_key GLOB ? AND (state IN ('pending', 'claimed') OR sent_at >= ?))`,
		escapeGLOB(prefix)+"*", cutoff.UnixMilli()).Scan(&found)
	return found, err
}

// OldestPending returns the enqueue time of the oldest unfinished regular message.
func (d *DB) OldestPending(ctx context.Context) (time.Time, error) {
	var at int64
	err := d.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(created_at), 0) FROM outbox
		WHERE state IN ('pending', 'claimed') AND idempotency_key NOT GLOB ?`, escapeGLOB(AlertPrefix)+"*").Scan(&at)
	if at == 0 {
		return time.Time{}, err
	}
	return time.UnixMilli(at), err
}

// AlertExists reports whether the exact episode was already recorded.
func (d *DB) AlertExists(ctx context.Context, key string) (bool, error) {
	var found bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM outbox WHERE idempotency_key = ?)", key).Scan(&found)
	return found, err
}

// AlertSent reports whether this exact alert was acknowledged by the adapter.
func (d *DB) AlertSent(ctx context.Context, key string) (bool, error) {
	var sent bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM outbox WHERE idempotency_key = ? AND state = 'sent')", key).Scan(&sent)
	return sent, err
}

// AlertCleared records why a queued alert reached a terminal state.
const AlertCleared = "owner alert condition cleared"

// CancelPendingAlerts retires unsent alerts matching the literal prefix.
func (d *DB) CancelPendingAlerts(ctx context.Context, prefix string) error {
	return d.exec(ctx, `UPDATE outbox SET state = 'dead', dead_at = ?, error = ?, lease_until = NULL, next_attempt_at = 0
		WHERE idempotency_key GLOB ? AND state = 'pending'`, d.now().UnixMilli(), AlertCleared, escapeGLOB(prefix)+"*")
}

// ReviveClearedAlert makes a cancelled episode eligible for delivery again.
func (d *DB) ReviveClearedAlert(ctx context.Context, key string) error {
	return d.exec(ctx, `UPDATE outbox SET state = 'pending', dead_at = NULL, error = NULL, attempts = 0, next_attempt_at = 0
		WHERE idempotency_key = ? AND state = 'dead' AND error = ?`, key, AlertCleared)
}
