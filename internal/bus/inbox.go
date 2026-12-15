package bus

import (
	"cmp"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrNotFound means the inbox has no such item.
var ErrNotFound = errors.New("bus: unknown inbox item")

// ErrNotClaimed means the item is unknown or not currently claimed.
var ErrNotClaimed = errors.New("bus: item is not claimed")

// MaxClaimAttempts caps how many times an item is claimed. An item that keeps
// crashing the engine is dead-lettered at the next claim or recovery instead of
// being replayed forever after each restart.
const MaxClaimAttempts = 10

const errMaxAttempts = "max claim attempts exceeded"

// DB is the Inbox of one tenant, stored in its inbox table.
type DB struct {
	db  *sql.DB
	now func() time.Time

	pruneMu   sync.Mutex
	lastPrune time.Time
}

// pruneEvery bounds how often the dedup retention delete runs.
const pruneEvery = time.Minute

// dedupKind reports whether the cross-channel dedup applies to a channel: only
// the WhatsApp channels can carry the same message under different ids.
func dedupKind(channel string) bool { return channel == "wa-bridge" || channel == "cloudapi" }

// shouldPrune reports whether the retention delete is due, and marks it done.
func (d *DB) shouldPrune(now time.Time) bool {
	d.pruneMu.Lock()
	defer d.pruneMu.Unlock()
	if !d.lastPrune.IsZero() && now.Sub(d.lastPrune) < pruneEvery {
		return false
	}
	d.lastPrune = now
	return true
}

var _ Inbox = (*DB)(nil)

// New returns the inbox of the tenant that owns db.
func New(db *sql.DB) *DB { return &DB{db: db, now: time.Now} }

// Put implements Inbox. A message without channel, account, or platform id
// cannot be deduplicated and is refused.
func (d *DB) Put(ctx context.Context, msg core.InboundMessage) (bool, error) {
	if msg.Channel == "" || msg.Account == "" || msg.PlatformID == "" {
		return false, errors.New("bus: channel, account and platform id are required")
	}
	payload, err := json.Marshal(msg)
	if err != nil {
		return false, fmt.Errorf("bus: encode: %w", err)
	}
	now := d.now()
	chat, hash := dedupChatID(msg), contentHash(msg)
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("bus: put: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	crossDedup := msg.PlatformID != "" && dedupKind(msg.Channel)
	var seen bool
	// Same external id in the same normalized chat, through any channel.
	if crossDedup {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM inbound_dedup
			WHERE normalized_chat_id = ? AND external_message_id = ? AND channel IN ('wa-bridge', 'cloudapi'))`, chat, msg.PlatformID).Scan(&seen); err != nil {
			return false, fmt.Errorf("bus: put: %w", err)
		}
	}
	// Same content in the same chat within the window via another channel.
	if crossDedup && !seen && hash != "" {
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM inbound_dedup
			WHERE normalized_chat_id = ? AND content_hash = ? AND seen_at >= ? AND channel <> ?
				AND channel IN ('wa-bridge', 'cloudapi'))`,
			chat, hash, now.Add(-ContentDedupWindow).UnixMilli(), msg.Channel).Scan(&seen); err != nil {
			return false, fmt.Errorf("bus: put: %w", err)
		}
	}
	if seen {
		return true, nil
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO inbox (id, channel, account, platform_id, payload_json, received_at)
		VALUES (?, ?, ?, ?, ?, ?) ON CONFLICT (channel, account, platform_id) DO NOTHING`,
		rand.Text(), msg.Channel, msg.Account, msg.PlatformID, string(payload), now.UnixMilli())
	if err != nil {
		return false, fmt.Errorf("bus: put: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return n == 0, err
	}
	if crossDedup {
		if _, err := tx.ExecContext(ctx, `INSERT INTO inbound_dedup (normalized_chat_id, external_message_id, channel, content_hash, seen_at)
			VALUES (?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, chat, msg.PlatformID, msg.Channel, hash, now.UnixMilli()); err != nil {
			return false, fmt.Errorf("bus: put: %w", err)
		}
		if d.shouldPrune(now) {
			if _, err := tx.ExecContext(ctx, "DELETE FROM inbound_dedup WHERE seen_at < ?", now.Add(-dedupRetention).UnixMilli()); err != nil {
				return false, fmt.Errorf("bus: put: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return false, fmt.Errorf("bus: put: %w", err)
	}
	return false, nil
}

// Claim implements Inbox. One statement selects and leases, so concurrent
// callers never receive the same item.
func (d *DB) Claim(ctx context.Context, limit int, lease time.Duration) ([]Item, error) {
	if limit <= 0 {
		return nil, nil
	}
	for {
		items, discarded, err := d.claim(ctx, limit, lease)
		if err != nil || len(items) > 0 || !discarded {
			return items, err
		}
	}
}

func (d *DB) claim(ctx context.Context, limit int, lease time.Duration) ([]Item, bool, error) {
	now := d.now()
	if err := d.deadLetterExhausted(ctx, "state IN ('pending', 'claimed') AND attempts >= ?"); err != nil {
		return nil, false, err
	}
	rows, err := d.db.QueryContext(ctx, `UPDATE inbox SET state = 'claimed', attempts = attempts + 1, lease_until = ?1
		WHERE id IN (SELECT i.id FROM inbox i
			WHERE ((i.state = 'pending' AND i.next_attempt_at <= ?2) OR (i.state = 'claimed' AND i.lease_until <= ?2))
			AND NOT EXISTS (`+earlierRetry+`)
			ORDER BY i.received_at, i.rowid LIMIT ?3)
		RETURNING rowid, id, payload_json, attempts, received_at`,
		now.Add(lease).UnixMilli(), now.UnixMilli(), limit)
	if err != nil {
		return nil, false, fmt.Errorf("bus: claim: %w", err)
	}
	defer rows.Close()
	type ordered struct {
		rowid, at int64
		item      Item
	}
	var got []ordered
	var poison []string
	for rows.Next() {
		var o ordered
		var payload string
		if err := rows.Scan(&o.rowid, &o.item.ID, &payload, &o.item.Attempts, &o.at); err != nil {
			return nil, false, fmt.Errorf("bus: claim: %w", err)
		}
		o.item.ReceivedAt = time.UnixMilli(o.at)
		if err := json.Unmarshal([]byte(payload), &o.item.Message); err != nil {
			poison = append(poison, o.item.ID)
			continue
		}
		got = append(got, o)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, false, fmt.Errorf("bus: claim: %w", err)
	}
	// A corrupt row must not stall the queue: dead-letter it and go on.
	for _, id := range poison {
		slog.Error("bus: dead-lettering unreadable inbox item", "id", id)
		if err := d.exec(ctx, "UPDATE inbox SET state = 'dead', lease_until = NULL, error = ? WHERE id = ?", "unreadable payload", id); err != nil {
			return nil, false, err
		}
	}
	// RETURNING has no defined order.
	slices.SortFunc(got, func(a, b ordered) int {
		if c := cmp.Compare(a.at, b.at); c != 0 {
			return c
		}
		return cmp.Compare(a.rowid, b.rowid)
	})
	out := make([]Item, len(got))
	for i, o := range got {
		out[i] = o.item
	}
	return out, len(poison) > 0, nil
}

// earlierRetry matches an item p of the same chat as i that arrived before it
// and waits for a retry so i cannot overtake it.
const earlierRetry = `SELECT 1 FROM inbox p WHERE p.state = 'pending' AND p.next_attempt_at > ?2
	AND p.channel = i.channel AND p.account = i.account
	AND json_extract(p.payload_json, '$.ChatID') = json_extract(i.payload_json, '$.ChatID')
	AND (p.received_at < i.received_at OR (p.received_at = i.received_at AND p.rowid < i.rowid))`

// NextWake is the next retry or lease expiry. Newly queued items wake the
// runtime directly. In-flight actor completions wake it when space frees up.
func (d *DB) NextWake(ctx context.Context, dispatchStarted time.Time) (time.Time, error) {
	var at sql.NullInt64
	err := d.db.QueryRowContext(ctx, `SELECT MIN(at) FROM (
		SELECT MIN(next_attempt_at) AS at FROM inbox WHERE state = 'pending' AND next_attempt_at > ?
		UNION ALL SELECT MIN(lease_until) FROM inbox WHERE state = 'claimed')`, dispatchStarted.UnixMilli()).Scan(&at)
	if err != nil || !at.Valid {
		return time.Time{}, err
	}
	return time.UnixMilli(at.Int64), nil
}

// Blocked reports whether an earlier item of the same chat waits for a retry.
func (d *DB) Blocked(ctx context.Context, id string) (bool, error) {
	var blocked bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS ("+strings.ReplaceAll(earlierRetry, "FROM inbox p", "FROM inbox p, inbox i")+" AND i.id = ?1)", id, d.now().UnixMilli()).Scan(&blocked)
	if err != nil {
		return false, fmt.Errorf("bus: blocked: %w", err)
	}
	return blocked, nil
}

// Get returns a stored item in any state.
func (d *DB) Get(ctx context.Context, id string) (Item, error) {
	it := Item{ID: id}
	var payload string
	var at int64
	err := d.db.QueryRowContext(ctx, "SELECT payload_json, attempts, received_at FROM inbox WHERE id = ?", id).Scan(&payload, &it.Attempts, &at)
	if errors.Is(err, sql.ErrNoRows) {
		return Item{}, ErrNotFound
	}
	if err == nil {
		it.ReceivedAt = time.UnixMilli(at)
		err = json.Unmarshal([]byte(payload), &it.Message)
	}
	if err != nil {
		return Item{}, fmt.Errorf("bus: get: %w", err)
	}
	return it, nil
}

// Done implements Inbox.
func (d *DB) Done(ctx context.Context, id string) error {
	return d.execOne(ctx, ErrNotClaimed, "UPDATE inbox SET state = 'done', lease_until = NULL, error = NULL WHERE id = ? AND state = 'claimed'", id)
}

// Redact removes PII content (Text, SenderName, Attachments, Vote) from a
// stored inbox payload while keeping routing identifiers (channel, account,
// chat, sender id, platform id) for deduplication and erasure.
func (d *DB) Redact(ctx context.Context, id string) error {
	return d.execOne(ctx, ErrNotFound, `UPDATE inbox
		SET payload_json = json_set(json_remove(payload_json, '$.Attachments', '$.Vote'), '$.Text', '', '$.SenderName', '')
		WHERE id = ?`, id)
}

// Fail implements Inbox.
func (d *DB) Fail(ctx context.Context, id, reason string, retryAt time.Time) error {
	state, next := "dead", int64(0)
	if !retryAt.IsZero() {
		state, next = "pending", retryAt.UnixMilli()
	}
	return d.execOne(ctx, ErrNotClaimed, "UPDATE inbox SET state = ?, next_attempt_at = ?, lease_until = NULL, error = ? WHERE id = ? AND state = 'claimed'",
		state, next, reason, id)
}

// Release returns a claimed item that was not processed; the claim does not
// count as an attempt.
func (d *DB) Release(ctx context.Context, id string) error {
	return d.exec(ctx, `UPDATE inbox SET state = 'pending', attempts = MAX(attempts - 1, 0), lease_until = NULL
		WHERE id = ? AND state = 'claimed'`, id)
}

// waitingForPerson marks an item held back by Defer.
const waitingForPerson = "waiting for a person"

// Defer returns a claimed item to the queue until a later time; the claim does
// not count as an attempt. Wake ends the wait early.
func (d *DB) Defer(ctx context.Context, id string, until time.Time) error {
	return d.execOne(ctx, ErrNotClaimed, `UPDATE inbox SET state = 'pending', attempts = MAX(attempts - 1, 0), lease_until = NULL,
		next_attempt_at = ?, error = ? WHERE id = ? AND state = 'claimed'`, until.UnixMilli(), waitingForPerson, id)
}

// Wake makes the deferred items of one chat ready now.
func (d *DB) Wake(ctx context.Context, channel, account, chat string) error {
	return d.exec(ctx, `UPDATE inbox SET next_attempt_at = 0, error = NULL WHERE state = 'pending' AND error = ?
		AND channel = ? AND account = ? AND json_extract(payload_json, '$.ChatID') = ?`, waitingForPerson, channel, account, chat)
}

// Read is a direct message a person read.
type Read struct {
	Message    core.InboundMessage
	ReceivedAt time.Time
}

// FindRead returns, for each direct chat, the newest stored message among the
// given platform message ids that arrived since a time.
func (d *DB) FindRead(ctx context.Context, channel, account string, ids []string, since time.Time) ([]Read, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// The bridge stores "chat|id"; the chat part can be a phone number or a LID.
	rows, err := d.db.QueryContext(ctx, `SELECT payload_json, MAX(received_at) FROM inbox
		WHERE channel = ? AND account = ? AND received_at >= ?
			AND substr(platform_id, instr(platform_id, '|') + 1) IN (SELECT value FROM json_each(?))
			AND COALESCE(json_extract(payload_json, '$.GroupID'), '') = ''
		GROUP BY json_extract(payload_json, '$.ChatID')`, channel, account, since.UnixMilli(), string(encoded))
	if err != nil {
		return nil, fmt.Errorf("bus: find read: %w", err)
	}
	defer rows.Close()
	var out []Read
	for rows.Next() {
		var payload string
		var at int64
		if err := rows.Scan(&payload, &at); err != nil {
			return nil, fmt.Errorf("bus: find read: %w", err)
		}
		r := Read{ReceivedAt: time.UnixMilli(at)}
		if err := json.Unmarshal([]byte(payload), &r.Message); err != nil {
			return nil, fmt.Errorf("bus: find read: %w", err)
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Received returns the arrival times of the items, oldest first.
func (d *DB) Received(ctx context.Context, ids []string) ([]time.Time, error) {
	encoded, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	rows, err := d.db.QueryContext(ctx, "SELECT received_at FROM inbox WHERE id IN (SELECT value FROM json_each(?)) ORDER BY received_at", string(encoded))
	if err != nil {
		return nil, fmt.Errorf("bus: received: %w", err)
	}
	defer rows.Close()
	var out []time.Time
	for rows.Next() {
		var at int64
		if err := rows.Scan(&at); err != nil {
			return nil, fmt.Errorf("bus: received: %w", err)
		}
		out = append(out, time.UnixMilli(at))
	}
	return out, rows.Err()
}

// ReleaseBatch returns deferred claims in one write without charging attempts.
func (d *DB) ReleaseBatch(ctx context.Context, ids []string) error {
	switch len(ids) {
	case 0:
		return nil
	case 1:
		return d.Release(ctx, ids[0])
	}
	encoded, err := json.Marshal(ids)
	if err != nil {
		return err
	}
	return d.exec(ctx, `UPDATE inbox SET state = 'pending', attempts = MAX(attempts - 1, 0), lease_until = NULL
		WHERE state = 'claimed' AND id IN (SELECT value FROM json_each(?))`, string(encoded))
}

// Recover makes every claimed item pending again after a restart.
func (d *DB) Recover(ctx context.Context) error {
	if err := d.deadLetterExhausted(ctx, "state = 'claimed' AND attempts >= ?"); err != nil {
		return err
	}
	return d.exec(ctx, "UPDATE inbox SET state = 'pending', lease_until = NULL WHERE state = 'claimed'")
}

// Pending reports whether any item is still to be processed.
func (d *DB) Pending(ctx context.Context) (bool, error) {
	var ok bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM inbox WHERE state IN ('pending', 'claimed'))").Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("bus: pending: %w", err)
	}
	return ok, nil
}

func (d *DB) deadLetterExhausted(ctx context.Context, where string) error {
	res, err := d.db.ExecContext(ctx, "UPDATE inbox SET state = 'dead', lease_until = NULL, error = ? WHERE "+where, errMaxAttempts, MaxClaimAttempts)
	if err != nil {
		return fmt.Errorf("bus: dead-letter: %w", err)
	}
	if n, _ := res.RowsAffected(); n > 0 {
		slog.Error("bus: dead-lettered inbox items that exceeded the claim attempt cap", "count", n)
	}
	return nil
}

// execOne runs an update that must affect exactly one row, else it returns miss.
func (d *DB) execOne(ctx context.Context, miss error, q string, args ...any) error {
	res, err := d.db.ExecContext(ctx, q, args...)
	if err != nil {
		return fmt.Errorf("bus: update: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return miss
	}
	return nil
}

func (d *DB) exec(ctx context.Context, q string, args ...any) error {
	if _, err := d.db.ExecContext(ctx, q, args...); err != nil {
		return fmt.Errorf("bus: update: %w", err)
	}
	return nil
}

// OldestPending returns the arrival time of the oldest unfinished item.
func (d *DB) OldestPending(ctx context.Context) (time.Time, error) {
	var at int64
	err := d.db.QueryRowContext(ctx, `SELECT COALESCE(MIN(received_at), 0) FROM inbox
		WHERE state IN ('pending', 'claimed')`).Scan(&at)
	if at == 0 {
		return time.Time{}, err
	}
	return time.UnixMilli(at), err
}
