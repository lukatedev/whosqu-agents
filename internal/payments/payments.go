// Package payments holds the payment reconciliation records of one agent
// (agent.db): reviews that customers' proofs create, and bank confirmation
// emails that can raise a review to priority. The engine never approves a
// payment: a review leaves "pending" only through Decide, which the admin API
// reserves to an unscoped studio credential.
package payments

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Review states and priorities.
const (
	StatusPending   = "pending"
	StatusConfirmed = "confirmed"
	StatusRejected  = "rejected"

	PriorityNormal = "normal"
	PriorityHigh   = "high"
)

// ErrInvalid marks input the caller can fix. Its text is safe to show a model.
var ErrInvalid = errors.New("invalid payment data")

const (
	// maxPerHour and maxPending bound what one chat can queue for the humans.
	maxPerHour = 5
	maxPending = 10
	// matchWindow is how far a bank email may be from the date the customer
	// says they paid when no reference ties the two together.
	matchWindow = 72 * time.Hour
	// confirmationRetention bounds rows kept for confirmations that matched nothing.
	confirmationRetention = 90 * 24 * time.Hour
	maxAmountMinor        = int64(1_000_000_000_000_00)
	maxNote               = 500
)

var (
	amountRe    = regexp.MustCompile(`^[0-9]{1,14}(\.[0-9]{1,2})?$`)
	currencyRe  = regexp.MustCompile(`^[A-Z]{3}$`)
	referenceRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9 ._/#-]{0,63}$`)
	nonAlnum    = regexp.MustCompile(`[^A-Z0-9]`)
)

// Review is one payment proof waiting for, or past, a person's decision.
type Review struct {
	ID                    string
	Conversation          string
	Profile               string
	Principal             string
	Method                string
	AmountMinor           int64
	Currency              string
	Reference             string
	PaidAt                time.Time
	ProofRef              string
	ProofName             string
	ProofMIME             string
	Status                string
	Priority              string
	MatchedConfirmationID string
	CreatedAt             time.Time
	DecidedAt             *time.Time
	DecidedBy             string
	Note                  string
}

// Store reads and writes the payment tables of one agent database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Store over agent.db.
func New(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// SetClock replaces the clock; tests only.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func newID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()[:20]) }

// ParseAmount converts a plain decimal ("125000" or "125000.50") to minor units.
// Grouping separators and symbols are refused so no amount is guessed.
func ParseAmount(s string) (int64, error) {
	s = strings.TrimSpace(s)
	if !amountRe.MatchString(s) {
		return 0, fmt.Errorf("%w: amount must be a plain number such as 125000 or 125000.50", ErrInvalid)
	}
	whole, frac, _ := strings.Cut(s, ".")
	for len(frac) < 2 {
		frac += "0"
	}
	var minor int64
	for _, c := range whole + frac {
		minor = minor*10 + int64(c-'0')
		if minor > maxAmountMinor {
			return 0, fmt.Errorf("%w: amount too large", ErrInvalid)
		}
	}
	if minor <= 0 {
		return 0, fmt.Errorf("%w: amount must be positive", ErrInvalid)
	}
	return minor, nil
}

// FormatAmount renders minor units as a decimal string.
func FormatAmount(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

func parseDate(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	var t time.Time
	var err error
	if len(s) == len("2006-01-02") {
		t, err = time.Parse("2006-01-02", s)
	} else {
		t, err = time.Parse(time.RFC3339, s)
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("%w: paid_at must be YYYY-MM-DD or RFC 3339", ErrInvalid)
	}
	if t.After(now.Add(24*time.Hour)) || t.Before(now.Add(-366*24*time.Hour)) {
		return time.Time{}, fmt.Errorf("%w: paid_at is out of range", ErrInvalid)
	}
	return t.UTC(), nil
}

func cleanReference(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s != "" && !referenceRe.MatchString(s) {
		return "", fmt.Errorf("%w: reference has unsupported characters or is too long", ErrInvalid)
	}
	return s, nil
}

func normRef(s string) string { return nonAlnum.ReplaceAllString(strings.ToUpper(s), "") }

// Submission is what payment_proof_submit records. Identity and conversation come
// from the invocation, never from the model's arguments.
type Submission struct {
	Identity  core.Identity
	Method    string
	Amount    string
	Currency  string
	Reference string
	PaidAt    string
	ProofRef  string // empty: the latest attachment the customer sent in this chat
}

// Submit validates a proof and stores a pending review. It never sets another
// status. A repeated submission of the same proof returns the existing review.
func (s *Store) Submit(ctx context.Context, cfg *config.Payments, in Submission) (Review, bool, error) {
	if cfg == nil {
		return Review{}, false, core.ErrPermissionDenied
	}
	id := in.Identity
	if !id.Valid() || id.Conversation == "" || id.Principal == "" {
		return Review{}, false, core.ErrInvalidIdentity
	}
	if _, ok := cfg.Method(in.Method); !ok {
		return Review{}, false, fmt.Errorf("%w: unknown payment method", ErrInvalid)
	}
	if in.Currency != cfg.Currency {
		return Review{}, false, fmt.Errorf("%w: currency must be %s", ErrInvalid, cfg.Currency)
	}
	minor, err := ParseAmount(in.Amount)
	if err != nil {
		return Review{}, false, err
	}
	now := s.now()
	paidAt, err := parseDate(in.PaidAt, now)
	if err != nil {
		return Review{}, false, err
	}
	ref, err := cleanReference(in.Reference)
	if err != nil {
		return Review{}, false, err
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Review{}, false, err
	}
	defer tx.Rollback()

	att, err := proofAttachment(ctx, tx, id, in.ProofRef)
	if err != nil {
		return Review{}, false, err
	}
	var existing string
	err = tx.QueryRowContext(ctx, `SELECT id FROM payment_reviews WHERE conversation_id = ? AND proof_ref = ? AND status = 'pending'`,
		string(id.Conversation), att.Ref).Scan(&existing)
	if err == nil {
		r, gerr := getReview(ctx, tx, existing)
		return r, true, gerr
	} else if !errors.Is(err, sql.ErrNoRows) {
		return Review{}, false, err
	}
	var recent, pending int
	if err := tx.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(created_at > ?), 0), COALESCE(SUM(status = 'pending'), 0)
		FROM payment_reviews WHERE conversation_id = ?`, now.Add(-time.Hour).UnixMilli(), string(id.Conversation)).Scan(&recent, &pending); err != nil {
		return Review{}, false, err
	}
	if recent >= maxPerHour || pending >= maxPending {
		return Review{}, false, fmt.Errorf("%w: too many payment proofs from this chat; a person will review the ones already sent", core.ErrRateLimited)
	}

	r := Review{
		ID: newID("pay"), Conversation: string(id.Conversation), Profile: string(id.Profile), Principal: string(id.Principal),
		Method: in.Method, AmountMinor: minor, Currency: in.Currency, Reference: ref, PaidAt: paidAt,
		ProofRef: att.Ref, ProofName: clip(att.Name, 200), ProofMIME: clip(att.MIME, 100),
		Status: StatusPending, Priority: PriorityNormal, CreatedAt: now.UTC(),
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO payment_reviews
		(id, conversation_id, profile_id, principal_id, method, amount_minor, currency, reference, paid_at, proof_ref, proof_name, proof_mime, status, priority, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, 'pending', 'normal', ?)`,
		r.ID, r.Conversation, r.Profile, r.Principal, r.Method, r.AmountMinor, r.Currency, r.Reference, r.PaidAt.UnixMilli(),
		r.ProofRef, r.ProofName, r.ProofMIME, r.CreatedAt.UnixMilli()); err != nil {
		if !isUniqueViolation(err) {
			return Review{}, false, err
		}
		// A concurrent submission of the same proof won: it is the existing review.
		return s.existingPending(ctx, id.Conversation, att.Ref)
	}
	// The bank email may have arrived before the proof.
	if err := matchOpenConfirmation(ctx, tx, &r); err != nil {
		return Review{}, false, err
	}
	if err := tx.Commit(); err != nil {
		return Review{}, false, err
	}
	return r, false, nil
}

func isUniqueViolation(err error) bool {
	return err != nil && strings.Contains(err.Error(), "UNIQUE constraint failed")
}

// existingPending returns the pending review of a proof, as a duplicate.
func (s *Store) existingPending(ctx context.Context, conv core.ConversationID, proofRef string) (Review, bool, error) {
	var existing string
	if err := s.db.QueryRowContext(ctx, `SELECT id FROM payment_reviews WHERE conversation_id = ? AND proof_ref = ? AND status = 'pending'`,
		string(conv), proofRef).Scan(&existing); err != nil {
		return Review{}, false, err
	}
	r, err := s.Get(ctx, existing)
	return r, true, err
}

func clip(s string, n int) string {
	if len(s) > n {
		return strings.ToValidUTF8(s[:n], "")
	}
	return s
}

// proofAttachment finds the image or PDF the customer sent in this very
// conversation. A reference that belongs to any other conversation (or tenant,
// or principal) is refused with the same error as one that does not exist.
func proofAttachment(ctx context.Context, tx *sql.Tx, id core.Identity, ref string) (core.Attachment, error) {
	notFound := fmt.Errorf("%w: the proof must be an image or PDF the customer sent in this chat; ask them to send it", ErrInvalid)
	rows, err := tx.QueryContext(ctx, `SELECT m.parts_json FROM messages m JOIN conversations c ON c.id = m.conversation_id
		WHERE c.id = ?1 AND c.principal_id = ?2 AND c.profile_id = ?3 AND c.group_id = '' AND m.seq > c.reset_seq
		  AND m.role = 'user' AND (m.contact_id IS NULL OR m.contact_id = ?2)
		  AND EXISTS (SELECT 1 FROM json_each(m.parts_json) p WHERE p.value ->> 'attachment' IS NOT NULL)
		ORDER BY m.seq DESC LIMIT 50`, string(id.Conversation), string(id.Principal), string(id.Profile))
	if err != nil {
		return core.Attachment{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var raw []byte
		if err := rows.Scan(&raw); err != nil {
			return core.Attachment{}, err
		}
		var parts []core.Part
		if err := json.Unmarshal(raw, &parts); err != nil {
			continue
		}
		for i := len(parts) - 1; i >= 0; i-- {
			a := parts[i].Attachment
			if a == nil || a.Ref == "" || !(strings.HasPrefix(a.MIME, "image/") || a.MIME == "application/pdf") {
				continue
			}
			if ref == "" || a.Ref == ref {
				return *a, nil
			}
		}
	}
	if err := rows.Err(); err != nil {
		return core.Attachment{}, err
	}
	return core.Attachment{}, notFound
}

const reviewCols = `id, conversation_id, profile_id, principal_id, method, amount_minor, currency, reference, paid_at,
	proof_ref, proof_name, proof_mime, status, priority, COALESCE(matched_confirmation_id, ''), created_at, decided_at, decided_by, note`

type querier interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type scanner interface{ Scan(...any) error }

func scanReview(row scanner) (Review, error) {
	var r Review
	var paid, created int64
	var decided sql.NullInt64
	if err := row.Scan(&r.ID, &r.Conversation, &r.Profile, &r.Principal, &r.Method, &r.AmountMinor, &r.Currency, &r.Reference, &paid,
		&r.ProofRef, &r.ProofName, &r.ProofMIME, &r.Status, &r.Priority, &r.MatchedConfirmationID, &created, &decided, &r.DecidedBy, &r.Note); err != nil {
		return Review{}, err
	}
	r.PaidAt, r.CreatedAt = time.UnixMilli(paid).UTC(), time.UnixMilli(created).UTC()
	if decided.Valid {
		t := time.UnixMilli(decided.Int64).UTC()
		r.DecidedAt = &t
	}
	return r, nil
}

func getReview(ctx context.Context, q querier, id string) (Review, error) {
	r, err := scanReview(q.QueryRowContext(ctx, `SELECT `+reviewCols+` FROM payment_reviews WHERE id = ?`, id))
	if errors.Is(err, sql.ErrNoRows) {
		return Review{}, core.ErrNotFound
	}
	return r, err
}

// Get returns one review; an unknown id is core.ErrNotFound.
func (s *Store) Get(ctx context.Context, id string) (Review, error) { return getReview(ctx, s.db, id) }

// Filter narrows List. Empty fields match everything.
type Filter struct {
	Status   string
	Priority string
	Limit    int
}

// ValidStatus and ValidPriority check query values before they reach SQL.
func ValidStatus(s string) bool {
	return s == "" || s == StatusPending || s == StatusConfirmed || s == StatusRejected
}
func ValidPriority(s string) bool { return s == "" || s == PriorityNormal || s == PriorityHigh }

// List returns reviews, high priority first, then newest first.
func (s *Store) List(ctx context.Context, f Filter) ([]Review, error) {
	if !ValidStatus(f.Status) || !ValidPriority(f.Priority) {
		return nil, core.ErrInvalidArgs
	}
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 200
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+reviewCols+` FROM payment_reviews
		WHERE (?1 = '' OR status = ?1) AND (?2 = '' OR priority = ?2)
		ORDER BY CASE priority WHEN 'high' THEN 0 ELSE 1 END, created_at DESC, id LIMIT ?3`, f.Status, f.Priority, f.Limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Review{}
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Decide records a person's decision on a pending review. Only a pending review
// can be decided, and only to confirmed or rejected.
func (s *Store) Decide(ctx context.Context, id, decision, note, by string) (Review, error) {
	if decision != StatusConfirmed && decision != StatusRejected {
		return Review{}, core.ErrInvalidArgs
	}
	if len(note) > maxNote || strings.ContainsRune(note, 0) {
		return Review{}, core.ErrInvalidArgs
	}
	res, err := s.db.ExecContext(ctx, `UPDATE payment_reviews SET status = ?, decided_at = ?, decided_by = ?, note = ?
		WHERE id = ? AND status = 'pending'`, decision, s.now().UnixMilli(), clip(by, 120), note, id)
	if err != nil {
		return Review{}, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return Review{}, err
	}
	if n == 0 {
		if _, err := s.Get(ctx, id); err != nil {
			return Review{}, err
		}
		return Review{}, fmt.Errorf("%w: the review was already decided", core.ErrConflict)
	}
	return s.Get(ctx, id)
}

// Confirmation is a parsed bank email. No body is kept: Subject is only hashed.
type Confirmation struct {
	Sender     string
	ReceivedAt string // RFC 3339
	Amount     string
	Currency   string
	Reference  string
	Subject    string
}

// Ingest stores a bank confirmation and, when its sender is exactly one of the
// configured trusted senders and it matches a pending review, raises that review
// to high priority. It returns the raised review, or nil. A sender that is not
// trusted is stored but can never raise anything, and the caller learns nothing
// about which case happened.
func (s *Store) Ingest(ctx context.Context, cfg *config.Payments, in Confirmation) (*Review, error) {
	if cfg == nil {
		return nil, core.ErrPermissionDenied
	}
	sender := strings.ToLower(strings.TrimSpace(in.Sender))
	if sender == "" || len(sender) > 254 || strings.ContainsAny(sender, " <>\r\n\t") {
		return nil, fmt.Errorf("%w: sender must be a plain email address", ErrInvalid)
	}
	minor, err := ParseAmount(in.Amount)
	if err != nil {
		return nil, err
	}
	if !currencyRe.MatchString(in.Currency) {
		return nil, fmt.Errorf("%w: currency must be an ISO 4217 code", ErrInvalid)
	}
	now := s.now()
	at, err := time.Parse(time.RFC3339, strings.TrimSpace(in.ReceivedAt))
	if err != nil || at.After(now.Add(24*time.Hour)) || at.Before(now.Add(-366*24*time.Hour)) {
		return nil, fmt.Errorf("%w: received_at must be RFC 3339 within the last year", ErrInvalid)
	}
	ref, err := cleanReference(in.Reference)
	if err != nil {
		return nil, err
	}
	if len(in.Subject) > 998 {
		return nil, fmt.Errorf("%w: subject too long", ErrInvalid)
	}
	sum := sha256.Sum256([]byte(in.Subject))
	trusted := 0
	if cfg.TrustedSender(sender) {
		trusted = 1
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	// Unmatched rows do not live forever.
	if _, err := tx.ExecContext(ctx, `DELETE FROM payment_confirmations WHERE matched_review_id IS NULL AND received_at < ?`,
		now.Add(-confirmationRetention).UnixMilli()); err != nil {
		return nil, err
	}
	c := confirmationRow{id: newID("pcf"), received: at.UTC().UnixMilli(), minor: minor, currency: in.Currency, reference: ref}
	res, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO payment_confirmations
		(id, sender, trusted, received_at, amount_minor, currency, reference, raw_subject_hash, created_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.id, sender, trusted, c.received, minor, in.Currency, ref, hex.EncodeToString(sum[:]), now.UnixMilli())
	if err != nil {
		return nil, err
	}
	var raised *Review
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 1 && trusted == 1 {
		raised, err = raiseMatchingReview(ctx, tx, c)
		if err != nil {
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return raised, nil
}

type confirmationRow struct {
	id        string
	received  int64
	minor     int64
	currency  string
	reference string
}

// refsAgree implements the matching rule shared by both directions: amount and
// currency always agree (checked by the SQL); two references must be equal when
// both exist; otherwise the dates must be close.
func refsAgree(reviewRef, confRef string, paid, received int64) bool {
	a, b := normRef(reviewRef), normRef(confRef)
	if a != "" && b != "" {
		return a == b
	}
	d := received - paid
	if d < 0 {
		d = -d
	}
	return time.Duration(d)*time.Millisecond <= matchWindow
}

// firstAgreeing reads (id, reference, timestamp) candidates in order and returns
// the id of the first one that agrees. It closes rows and reports a cursor error
// instead of reading it as "no candidate".
func firstAgreeing(rows *sql.Rows, agrees func(id, ref string, ts int64) bool) (string, error) {
	defer rows.Close()
	var hit string
	for rows.Next() {
		var id, ref string
		var ts int64
		if err := rows.Scan(&id, &ref, &ts); err != nil {
			return "", err
		}
		if hit == "" && agrees(id, ref, ts) {
			hit = id
		}
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	return hit, nil
}

func raiseMatchingReview(ctx context.Context, tx *sql.Tx, c confirmationRow) (*Review, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, reference, paid_at FROM payment_reviews
		WHERE status = 'pending' AND matched_confirmation_id IS NULL AND currency = ? AND amount_minor = ?
		ORDER BY created_at, id LIMIT 200`, c.currency, c.minor)
	if err != nil {
		return nil, err
	}
	hit, err := firstAgreeing(rows, func(_, ref string, paid int64) bool {
		return refsAgree(ref, c.reference, paid, c.received)
	})
	if err != nil {
		return nil, err
	}
	if hit == "" {
		return nil, nil
	}
	return link(ctx, tx, hit, c.id)
}

// matchOpenConfirmation links a new review to an earlier trusted confirmation.
func matchOpenConfirmation(ctx context.Context, tx *sql.Tx, r *Review) error {
	rows, err := tx.QueryContext(ctx, `SELECT id, reference, received_at FROM payment_confirmations
		WHERE trusted = 1 AND matched_review_id IS NULL AND currency = ? AND amount_minor = ?
		ORDER BY received_at, id LIMIT 200`, r.Currency, r.AmountMinor)
	if err != nil {
		return err
	}
	hit, err := firstAgreeing(rows, func(_, ref string, recv int64) bool {
		return refsAgree(r.Reference, ref, r.PaidAt.UnixMilli(), recv)
	})
	if err != nil {
		return err
	}
	if hit == "" {
		return nil
	}
	linked, err := link(ctx, tx, r.ID, hit)
	if err != nil || linked == nil {
		return err
	}
	*r = *linked
	return nil
}

// link ties a pending review to a confirmation and raises its priority. It does
// not touch the status: only a person decides.
func link(ctx context.Context, tx *sql.Tx, reviewID, confirmationID string) (*Review, error) {
	res, err := tx.ExecContext(ctx, `UPDATE payment_reviews SET priority = 'high', matched_confirmation_id = ?
		WHERE id = ? AND status = 'pending' AND matched_confirmation_id IS NULL`, confirmationID, reviewID)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, nil
	}
	if _, err := tx.ExecContext(ctx, `UPDATE payment_confirmations SET matched_review_id = ? WHERE id = ?`, reviewID, confirmationID); err != nil {
		return nil, err
	}
	r, err := getReview(ctx, tx, reviewID)
	if err != nil {
		return nil, err
	}
	return &r, nil
}

// SubjectRows returns the reviews of a data subject for the Ley 1581 export.
func SubjectRows(ctx context.Context, db *sql.DB, principal core.PrincipalID) ([]Review, error) {
	rows, err := db.QueryContext(ctx, `SELECT `+reviewCols+` FROM payment_reviews WHERE principal_id = ? ORDER BY created_at, id`, string(principal))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Review
	for rows.Next() {
		r, err := scanReview(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// EraseSubject deletes the reviews of a data subject and the confirmations
// matched to them (an unmatched confirmation holds no customer data).
func EraseSubject(ctx context.Context, db *sql.DB, principal core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `DELETE FROM payment_confirmations WHERE matched_review_id IN (SELECT id FROM payment_reviews WHERE principal_id = ?)`, string(principal)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM payment_reviews WHERE principal_id = ?`, string(principal)); err != nil {
		return err
	}
	return tx.Commit()
}

// MergeSubject moves reviews when two contacts are merged.
func MergeSubject(ctx context.Context, db *sql.DB, from, to core.PrincipalID) error {
	_, err := db.ExecContext(ctx, `UPDATE payment_reviews SET principal_id = ? WHERE principal_id = ?`, string(to), string(from))
	return err
}
