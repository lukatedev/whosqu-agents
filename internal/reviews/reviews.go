// Package reviews stores post-sale review requests and the customers' answers
// (rating 1 to 5 and an optional comment). One review exists per delivered order
// or finished appointment. Rows hold the contact id and conversation id as plain
// columns, so subject export and erasure handle them in one place.
package reviews

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// States of a review.
const (
	StatePending   = "pending"
	StateRequested = "requested"
	StateAnswered  = "answered"
	StateSkipped   = "skipped"
)

// MaxCommentBytes bounds the stored comment.
const MaxCommentBytes = 500

// AnswerWindow is how long after the request a reply counts as the answer.
const AnswerWindow = 7 * 24 * time.Hour

// Review is one review request and, once answered, its rating and comment.
type Review struct {
	ID           string
	Ref          string // order:<id> or appointment:<id>
	Contact      string
	Conversation string
	State        string
	Rating       int // 0 when the customer only wrote a comment
	Comment      string
	SkipReason   string
	CreatedAt    time.Time
	RequestedAt  time.Time
	AnsweredAt   time.Time
}

// Due is a delivered order or finished appointment that may need a request.
type Due struct {
	Ref          string
	Contact      string
	Conversation string
}

// Store reads and writes the reviews of one agent database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Store over the agent database.
func New(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// SetClock replaces the clock (tests).
func (s *Store) SetClock(now func() time.Time) { s.now = now }

// Due lists orders delivered, and appointments done, at or before cutoff that
// have no review beyond the pending state, oldest first.
func (s *Store) Due(ctx context.Context, cutoff time.Time, limit int) ([]Due, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT ref, contact_id, conversation_id FROM (
		SELECT 'order:' || o.id AS ref, o.contact_id, o.conversation_id, o.updated_at AS at FROM orders o WHERE o.status = 'delivered'
		UNION ALL
		SELECT 'appointment:' || a.id, a.contact_id, a.conversation_id, a.updated_at FROM appointments a WHERE a.status = 'done'
	) d WHERE d.at <= ?
	AND NOT EXISTS (SELECT 1 FROM reviews r WHERE r.ref = d.ref AND r.state <> 'pending')
	ORDER BY d.at, d.ref LIMIT ?`, cutoff.UnixMilli(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Due
	for rows.Next() {
		var d Due
		if err := rows.Scan(&d.Ref, &d.Contact, &d.Conversation); err != nil {
			return nil, err
		}
		out = append(out, d)
	}
	return out, rows.Err()
}

// Begin records the intent to ask for a review of d.Ref. It is idempotent: the
// unique ref gives one review per order or appointment.
func (s *Store) Begin(ctx context.Context, d Due) (Review, error) {
	id := "rev_" + strings.ToLower(rand.Text()[:20])
	if _, err := s.db.ExecContext(ctx, `INSERT INTO reviews (id, ref, contact_id, conversation_id, created_at)
		VALUES (?, ?, ?, ?, ?) ON CONFLICT (ref) DO NOTHING`, id, d.Ref, d.Contact, d.Conversation, s.now().UnixMilli()); err != nil {
		return Review{}, err
	}
	return s.ByRef(ctx, d.Ref)
}

const cols = `id, ref, contact_id, conversation_id, state, rating, comment, skip_reason, created_at, requested_at, answered_at`

type scanner interface{ Scan(...any) error }

func scan(r scanner) (Review, error) {
	var v Review
	var rating, created, requested, answered sql.NullInt64
	if err := r.Scan(&v.ID, &v.Ref, &v.Contact, &v.Conversation, &v.State, &rating, &v.Comment, &v.SkipReason, &created, &requested, &answered); err != nil {
		return Review{}, err
	}
	v.Rating = int(rating.Int64)
	v.CreatedAt = time.UnixMilli(created.Int64).UTC()
	if requested.Valid {
		v.RequestedAt = time.UnixMilli(requested.Int64).UTC()
	}
	if answered.Valid {
		v.AnsweredAt = time.UnixMilli(answered.Int64).UTC()
	}
	return v, nil
}

// ByRef returns the review of an order or appointment reference.
func (s *Store) ByRef(ctx context.Context, ref string) (Review, error) {
	v, err := scan(s.db.QueryRowContext(ctx, "SELECT "+cols+" FROM reviews WHERE ref = ?", ref))
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, core.ErrNotFound
	}
	return v, err
}

// List returns reviews newest first, at most limit.
func (s *Store) List(ctx context.Context, limit int) ([]Review, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT "+cols+" FROM reviews ORDER BY created_at DESC, id LIMIT ?", limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// MarkRequested records that the request was queued. It only moves a pending review.
func (s *Store) MarkRequested(ctx context.Context, id string, at time.Time) error {
	_, err := s.db.ExecContext(ctx, "UPDATE reviews SET state = 'requested', requested_at = ? WHERE id = ? AND state = 'pending'", at.UnixMilli(), id)
	return err
}

// MarkSkipped records why no request was sent. It only moves a pending review.
func (s *Store) MarkSkipped(ctx context.Context, id, reason string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE reviews SET state = 'skipped', skip_reason = ? WHERE id = ? AND state = 'pending'", reason, id)
	return err
}

// Awaiting returns the newest requested review of a contact whose request is
// not older than AnswerWindow.
func (s *Store) Awaiting(ctx context.Context, contact core.PrincipalID, now time.Time) (Review, bool, error) {
	v, err := scan(s.db.QueryRowContext(ctx, "SELECT "+cols+` FROM reviews WHERE contact_id = ? AND state = 'requested' AND requested_at >= ?
		ORDER BY requested_at DESC, id LIMIT 1`, string(contact), now.Add(-AnswerWindow).UnixMilli()))
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, false, nil
	}
	return v, err == nil, err
}

// Answer stores the customer's reply once; a second call changes nothing and
// reports false.
func (s *Store) Answer(ctx context.Context, id string, rating int, comment string, at time.Time) (bool, error) {
	if rating < 0 || rating > 5 {
		return false, fmt.Errorf("%w: rating", core.ErrInvalidArgs)
	}
	if len(comment) > MaxCommentBytes {
		comment = comment[:MaxCommentBytes]
		for len(comment) > 0 && !validUTF8Tail(comment) {
			comment = comment[:len(comment)-1]
		}
	}
	var r any
	if rating > 0 {
		r = rating
	}
	res, err := s.db.ExecContext(ctx, `UPDATE reviews SET state = 'answered', rating = ?, comment = ?, answered_at = ?
		WHERE id = ? AND state = 'requested'`, r, comment, at.UnixMilli(), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func validUTF8Tail(s string) bool { return strings.ToValidUTF8(s, "") == s }

// ParseReply reads a customer reply to a review request. Only a rating-led
// reply counts: a single digit 1 to 5, optionally followed by "/5" or
// "estrellas", then punctuation or a separator and a short comment. Anything
// else ("3 camisas", "hola", a question) is ordinary conversation.
func ParseReply(text string) (rating int, comment string, ok bool) {
	t := strings.TrimSpace(text)
	if t == "" || len(t) > MaxCommentBytes || strings.ContainsAny(t, "?¿") {
		return 0, "", false
	}
	c := t[0]
	if c < '1' || c > '5' {
		return 0, "", false
	}
	rest := t[1:]
	if rest != "" && rest[0] >= '0' && rest[0] <= '9' {
		return 0, "", false // "10 pedidos", "25": not a rating
	}
	marked := false
	if r, found := strings.CutPrefix(rest, "/5"); found {
		rest, marked = r, true
	}
	trimmed := strings.TrimLeft(rest, " \t")
	if lower := strings.ToLower(trimmed); strings.HasPrefix(lower, "estrella") {
		r := trimmed[len("estrella"):]
		r = strings.TrimPrefix(strings.TrimPrefix(r, "s"), "S")
		if r == "" || !isWordByte(r[0]) {
			rest, marked = r, true
			trimmed = strings.TrimLeft(rest, " \t")
		}
	}
	if trimmed == "" {
		return int(c - '0'), "", true
	}
	if !marked && !strings.ContainsRune(",.:;-)!", rune(trimmed[0])) {
		return 0, "", false // "3 camisas": a digit then a plain word
	}
	return int(c - '0'), strings.TrimSpace(strings.TrimLeft(trimmed, ",.:;-)! \t")), true
}

func isWordByte(b byte) bool {
	return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z' || b >= 0x80
}

// SubjectData returns every review of a data subject.
func SubjectData(ctx context.Context, db *sql.DB, principal core.PrincipalID) ([]Review, error) {
	rows, err := db.QueryContext(ctx, "SELECT "+cols+" FROM reviews WHERE contact_id = ? ORDER BY created_at, id", string(principal))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		v, err := scan(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

// EraseSubject deletes the reviews, campaign send rows and tags of a data subject.
func EraseSubject(ctx context.Context, db *sql.DB, principal core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	const linked = " OR conversation_id IN (SELECT id FROM conversations WHERE principal_id = ? AND group_id = '')"
	if _, err := tx.ExecContext(ctx, "DELETE FROM reviews WHERE contact_id = ?"+linked, string(principal), string(principal)); err != nil {
		return err
	}
	for _, q := range []string{"DELETE FROM campaign_sends WHERE contact_id = ?", "DELETE FROM contact_tags WHERE contact_id = ?"} {
		if _, err := tx.ExecContext(ctx, q, string(principal)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MergeSubject moves reviews, campaign send rows and tags when two contacts are merged.
func MergeSubject(ctx context.Context, db *sql.DB, from, to core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{
		"UPDATE reviews SET contact_id = ? WHERE contact_id = ?",
		"UPDATE OR IGNORE campaign_sends SET contact_id = ? WHERE contact_id = ?",
		"UPDATE OR IGNORE contact_tags SET contact_id = ? WHERE contact_id = ?",
	} {
		if _, err := tx.ExecContext(ctx, q, string(to), string(from)); err != nil {
			return err
		}
	}
	for _, q := range []string{"DELETE FROM campaign_sends WHERE contact_id = ?", "DELETE FROM contact_tags WHERE contact_id = ?"} {
		if _, err := tx.ExecContext(ctx, q, string(from)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
