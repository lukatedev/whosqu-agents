package audit

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
)

// The chain is an unkeyed SHA-256 chain: it detects modification and deletion in the middle of
// the table, but not truncation of the tail nor a full rewrite by someone who can write the
// database file. Detecting those needs a keyed MAC or an externally stored head checkpoint;
// that is deferred (tracked as a follow-up) because it needs a per-tenant key from secrets.

// ErrChainBroken means the hash chain of an audit table does not verify.
var ErrChainBroken = errors.New("audit: hash chain broken")

// table describes one hash-chained audit table. Hashes cover prev_hash and the quoted SQL
// literal of every listed column, so NULL, ” and numbers are all distinguished.
type table struct {
	name string
	cols []string
}

var (
	agentTable = table{"audit_log", []string{"at", "profile_id", "principal_id", "principal_hmac", "turn_id",
		"stage", "model", "tool", "decision", "reason", "input_tokens", "output_tokens", "error"}}
	adminTable = table{"admin_audit", []string{"at", "token_id", "role", "action", "target_redacted", "decision"}}
)

func (t table) quoted() string {
	q := make([]string, len(t.cols))
	for i, c := range t.cols {
		q[i] = "quote(" + c + ")"
	}
	return strings.Join(q, ", ")
}

func hashRow(prev string, fields []string) string {
	h := sha256.New()
	h.Write([]byte(prev))
	for _, f := range fields {
		h.Write([]byte{0x1f})
		h.Write([]byte(f))
	}
	return hex.EncodeToString(h.Sum(nil))
}

// execer is satisfied by *sql.Tx and *sql.DB.
type execer interface {
	QueryRowContext(ctx context.Context, q string, args ...any) *sql.Row
	ExecContext(ctx context.Context, q string, args ...any) (sql.Result, error)
}

// appendRow inserts a row and links it to the chain. It must run inside a write transaction
// so concurrent writers cannot fork the chain.
func (t table) appendRow(ctx context.Context, x execer, values []any) error {
	var prev string
	err := x.QueryRowContext(ctx, "SELECT row_hash FROM "+t.name+" ORDER BY id DESC LIMIT 1").Scan(&prev)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	ph := strings.TrimSuffix(strings.Repeat("?, ", len(t.cols)), ", ")
	res, err := x.ExecContext(ctx, "INSERT INTO "+t.name+" ("+strings.Join(t.cols, ", ")+", prev_hash, row_hash) VALUES ("+ph+", ?, '')",
		append(append([]any{}, values...), prev)...)
	if err != nil {
		return err
	}
	id, err := res.LastInsertId()
	if err != nil {
		return err
	}
	fields, err := t.quotedFields(ctx, x, id)
	if err != nil {
		return err
	}
	_, err = x.ExecContext(ctx, "UPDATE "+t.name+" SET row_hash = ? WHERE id = ?", hashRow(prev, fields), id)
	return err
}

func (t table) quotedFields(ctx context.Context, x execer, id int64) ([]string, error) {
	fields := make([]string, len(t.cols))
	dest := make([]any, len(fields))
	for i := range fields {
		dest[i] = &fields[i]
	}
	if err := x.QueryRowContext(ctx, "SELECT "+t.quoted()+" FROM "+t.name+" WHERE id = ?", id).Scan(dest...); err != nil {
		return nil, err
	}
	return fields, nil
}

// verify walks the table in id order. The first remaining row anchors the chain (older rows
// may have been purged by retention); every later row must link to its predecessor and
// match its recomputed hash.
func (t table) verify(ctx context.Context, db *sql.DB) (int64, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, prev_hash, row_hash, "+t.quoted()+" FROM "+t.name+" ORDER BY id")
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var n int64
	var prevRow string
	for rows.Next() {
		var id int64
		var prev, row string
		fields := make([]string, len(t.cols))
		dest := []any{&id, &prev, &row}
		for i := range fields {
			dest = append(dest, &fields[i])
		}
		if err := rows.Scan(dest...); err != nil {
			return n, err
		}
		if n > 0 && prev != prevRow {
			return n, fmt.Errorf("%w: %s row %d does not link to its predecessor", ErrChainBroken, t.name, id)
		}
		if hashRow(prev, fields) != row {
			return n, fmt.Errorf("%w: %s row %d was modified", ErrChainBroken, t.name, id)
		}
		prevRow = row
		n++
	}
	return n, rows.Err()
}

// purge deletes the oldest rows whose timestamp is before cutoff. Only a prefix of the table
// is removed, so the remaining chain stays verifiable.
func (t table) purge(ctx context.Context, db *sql.DB, cutoffMillis int64) (int64, error) {
	res, err := db.ExecContext(ctx, "DELETE FROM "+t.name+" WHERE at < ?1 AND id < COALESCE((SELECT MIN(id) FROM "+t.name+" WHERE at >= ?1), 9223372036854775807)", cutoffMillis)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// rechain recomputes prev_hash and row_hash of every row in id order. The migrator uses it
// for rows that predate hash chaining.
func (t table) rechain(ctx context.Context, db *sql.DB) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := t.rechainTx(ctx, tx); err != nil {
		return err
	}
	return tx.Commit()
}

// rechainTx does the work of rechain inside a caller-owned transaction.
func (t table) rechainTx(ctx context.Context, tx *sql.Tx) error {
	rows, err := tx.QueryContext(ctx, "SELECT id, "+t.quoted()+" FROM "+t.name+" ORDER BY id")
	if err != nil {
		return err
	}
	type item struct {
		id     int64
		fields []string
	}
	var items []item
	for rows.Next() {
		it := item{fields: make([]string, len(t.cols))}
		dest := []any{&it.id}
		for i := range it.fields {
			dest = append(dest, &it.fields[i])
		}
		if err := rows.Scan(dest...); err != nil {
			rows.Close()
			return err
		}
		items = append(items, it)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	prev := ""
	for _, it := range items {
		h := hashRow(prev, it.fields)
		if _, err := tx.ExecContext(ctx, "UPDATE "+t.name+" SET prev_hash = ?, row_hash = ? WHERE id = ?", prev, h, it.id); err != nil {
			return err
		}
		prev = h
	}
	return nil
}

// RechainAgentLog re-links every audit_log row of an agent database.
func RechainAgentLog(ctx context.Context, db *sql.DB) error { return agentTable.rechain(ctx, db) }

// RechainAgentLogTx is RechainAgentLog inside a caller-owned transaction, so a migration can
// copy and re-link atomically.
func RechainAgentLogTx(ctx context.Context, tx *sql.Tx) error { return agentTable.rechainTx(ctx, tx) }

// RechainAdminLogTx is RechainAdminLog inside a caller-owned transaction.
func RechainAdminLogTx(ctx context.Context, tx *sql.Tx) error { return adminTable.rechainTx(ctx, tx) }

// RechainAdminLog re-links every admin_audit row of an engine database.
func RechainAdminLog(ctx context.Context, db *sql.DB) error { return adminTable.rechain(ctx, db) }
