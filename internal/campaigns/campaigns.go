// Package campaigns selects the contacts of a segment and records one campaign
// and its per-contact send rows. A contact who opted out, or who has not
// accepted the privacy notice, is never selected: the filter is in the SQL, so
// a dry run counts exactly the contacts a real send would reach.
package campaigns

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Bounds of a campaign.
const (
	MaxRecipients = 500
	MaxTextBytes  = 1000
	MaxTagBytes   = 32
	MaxDays       = 3650
)

var (
	tagPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,31}$`)
	keyPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,47}$`)
	statuses   = map[string]bool{"draft": true, "confirmed": true, "paid": true, "shipped": true, "delivered": true, "cancelled": true}
)

// Segment is the filter of a campaign. At least one field is required; fields
// combine with AND.
type Segment struct {
	VIP                 *bool  `json:"vip,omitempty"`
	OrderStatus         string `json:"order_status,omitempty"`
	ContactedWithinDays int    `json:"contacted_within_days,omitempty"`
	Tag                 string `json:"tag,omitempty"`
}

// Validate checks the segment.
func (s Segment) Validate() error {
	if s.VIP == nil && s.OrderStatus == "" && s.ContactedWithinDays == 0 && s.Tag == "" {
		return errors.New("segment needs at least one filter: vip, order_status, contacted_within_days or tag")
	}
	if s.OrderStatus != "" && !statuses[s.OrderStatus] {
		return errors.New("order_status must be draft, confirmed, paid, shipped, delivered or cancelled")
	}
	if s.ContactedWithinDays < 0 || s.ContactedWithinDays > MaxDays {
		return fmt.Errorf("contacted_within_days must be between 1 and %d", MaxDays)
	}
	if s.Tag != "" && !ValidTag(s.Tag) {
		return errors.New("tag must be 1 to 32 lowercase letters, digits, hyphens or underscores")
	}
	return nil
}

// ValidTag reports whether tag is a valid contact tag.
func ValidTag(tag string) bool { return tagPattern.MatchString(tag) }

// ValidKey reports whether key is a valid client-chosen idempotency key.
func ValidKey(key string) bool { return keyPattern.MatchString(key) }

// Recipient is one selected contact and the direct conversation to write in.
type Recipient struct {
	Contact      core.PrincipalID
	Conversation string
}

// Select returns the contacts of the segment that may be contacted: customers or
// unknown contacts (never staff, owner or system), not opted out, with the
// privacy notice of consentVersion accepted, in a direct chat. An empty
// consentVersion selects nobody (fail closed). At most limit contacts, by id.
func Select(ctx context.Context, db *sql.DB, seg Segment, consentVersion string, now time.Time, limit int) ([]Recipient, error) {
	if err := seg.Validate(); err != nil {
		return nil, err
	}
	if consentVersion == "" {
		return nil, nil
	}
	const direct = "x.group_id = '' AND x.chat_id NOT LIKE '%@g.us'"
	q := `SELECT c.id, cv.id FROM contacts c
		JOIN conversations cv ON cv.principal_id = c.id AND cv.group_id = '' AND cv.chat_id NOT LIKE '%@g.us'
		 AND cv.last_activity_at = (SELECT MAX(x.last_activity_at) FROM conversations x WHERE x.principal_id = c.id AND ` + direct + `)
		WHERE c.trust IN ('untrusted', 'customer') AND c.opt_out_at IS NULL AND c.consent_at IS NOT NULL AND c.consent_version = ?`
	args := []any{consentVersion}
	if seg.VIP != nil {
		v := 0
		if *seg.VIP {
			v = 1
		}
		q += " AND c.vip = ?"
		args = append(args, v)
	}
	if seg.OrderStatus != "" {
		q += " AND EXISTS (SELECT 1 FROM orders o WHERE o.contact_id = c.id AND o.status = ?)"
		args = append(args, seg.OrderStatus)
	}
	if seg.ContactedWithinDays > 0 {
		q += " AND cv.last_activity_at >= ?"
		args = append(args, now.AddDate(0, 0, -seg.ContactedWithinDays).UnixMilli())
	}
	if seg.Tag != "" {
		q += " AND EXISTS (SELECT 1 FROM contact_tags t WHERE t.contact_id = c.id AND t.tag = ?)"
		args = append(args, seg.Tag)
	}
	q += " GROUP BY c.id ORDER BY c.id LIMIT ?"
	args = append(args, limit)
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []Recipient
	for rows.Next() {
		var r Recipient
		var id string
		if err := rows.Scan(&id, &r.Conversation); err != nil {
			return nil, err
		}
		r.Contact = core.PrincipalID(id)
		out = append(out, r)
	}
	return out, rows.Err()
}

// Conversation returns the most recent direct conversation of a contact, or ""
// when it has none.
func Conversation(ctx context.Context, db *sql.DB, contact core.PrincipalID) (string, error) {
	var id string
	err := db.QueryRowContext(ctx, `SELECT id FROM conversations WHERE principal_id = ? AND group_id = '' AND chat_id NOT LIKE '%@g.us'
		ORDER BY last_activity_at DESC, id LIMIT 1`, string(contact)).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// Campaign is a stored campaign.
type Campaign struct {
	ID       string
	Segment  Segment
	Text     string
	Template string
	Language string
	Status   string
	Total    int
	Created  time.Time
}

// Status counts the send rows of a campaign by state.
type Status struct {
	ID      string         `json:"id"`
	Status  string         `json:"status"`
	Total   int            `json:"total"`
	Queued  int            `json:"queued"`
	Skipped int            `json:"skipped"`
	Pending int            `json:"pending"`
	Reasons map[string]int `json:"skipped_reasons"`
}

// Store reads and writes campaigns of one agent database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Store over the agent database.
func New(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// NewID returns a campaign id: derived from key when given, else random.
func NewID(key string) string {
	if key != "" {
		return "cmp_" + key
	}
	return "cmp_" + strings.ToLower(rand.Text()[:20])
}

// Create stores a campaign and one pending row per recipient. It reports false
// and changes nothing when the id already exists (a repeated confirmation).
func (s *Store) Create(ctx context.Context, c Campaign, to []Recipient) (bool, error) {
	seg, err := json.Marshal(c.Segment)
	if err != nil {
		return false, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer tx.Rollback()
	now := s.now().UnixMilli()
	res, err := tx.ExecContext(ctx, `INSERT INTO campaigns (id, segment, text, template, language, total, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (id) DO NOTHING`, c.ID, string(seg), c.Text, c.Template, c.Language, len(to), now, now)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	for _, r := range to {
		if _, err := tx.ExecContext(ctx, "INSERT INTO campaign_sends (campaign_id, contact_id) VALUES (?, ?)", c.ID, string(r.Contact)); err != nil {
			return false, err
		}
	}
	return true, tx.Commit()
}

// Mark sets the state of one send row; only a pending row moves.
func (s *Store) Mark(ctx context.Context, id string, contact core.PrincipalID, state, reason string) error {
	_, err := s.db.ExecContext(ctx, "UPDATE campaign_sends SET state = ?, reason = ? WHERE campaign_id = ? AND contact_id = ? AND state = 'pending'", state, reason, id, string(contact))
	return err
}

// Fail counts a transient send failure of a pending row. At limit failures the
// row is skipped as send_failed and Fail reports true.
func (s *Store) Fail(ctx context.Context, id string, contact core.PrincipalID, limit int) (bool, error) {
	var state string
	err := s.db.QueryRowContext(ctx, `UPDATE campaign_sends SET attempts = attempts + 1,
		state = CASE WHEN attempts + 1 >= ? THEN 'skipped' ELSE state END,
		reason = CASE WHEN attempts + 1 >= ? THEN 'send_failed' ELSE reason END
		WHERE campaign_id = ? AND contact_id = ? AND state = 'pending' RETURNING state`, limit, limit, id, string(contact)).Scan(&state)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	return state == "skipped", err
}

// Finish marks the campaign done when no send row is pending.
func (s *Store) Finish(ctx context.Context, id string) error {
	_, err := s.db.ExecContext(ctx, `UPDATE campaigns SET status = 'done', updated_at = ? WHERE id = ?
		AND NOT EXISTS (SELECT 1 FROM campaign_sends WHERE campaign_id = ? AND state = 'pending')`, s.now().UnixMilli(), id, id)
	return err
}

// Get returns a stored campaign.
func (s *Store) Get(ctx context.Context, id string) (Campaign, error) {
	var c Campaign
	var seg string
	var created int64
	err := s.db.QueryRowContext(ctx, "SELECT id, segment, text, template, language, status, total, created_at FROM campaigns WHERE id = ?", id).
		Scan(&c.ID, &seg, &c.Text, &c.Template, &c.Language, &c.Status, &c.Total, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return Campaign{}, core.ErrNotFound
	}
	if err != nil {
		return Campaign{}, err
	}
	if err := json.Unmarshal([]byte(seg), &c.Segment); err != nil {
		return Campaign{}, err
	}
	c.Created = time.UnixMilli(created).UTC()
	return c, nil
}

// Pending returns the contacts of a campaign still to send, by id.
func (s *Store) Pending(ctx context.Context, id string) ([]core.PrincipalID, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT contact_id FROM campaign_sends WHERE campaign_id = ? AND state = 'pending' ORDER BY contact_id", id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []core.PrincipalID
	for rows.Next() {
		var c string
		if err := rows.Scan(&c); err != nil {
			return nil, err
		}
		out = append(out, core.PrincipalID(c))
	}
	return out, rows.Err()
}

// StatusOf returns counts only: no contact ids, names or message text.
func (s *Store) StatusOf(ctx context.Context, id string) (Status, error) {
	c, err := s.Get(ctx, id)
	if err != nil {
		return Status{}, err
	}
	st := Status{ID: c.ID, Status: c.Status, Total: c.Total, Reasons: map[string]int{}}
	rows, err := s.db.QueryContext(ctx, "SELECT state, reason, COUNT(*) FROM campaign_sends WHERE campaign_id = ? GROUP BY state, reason", id)
	if err != nil {
		return Status{}, err
	}
	defer rows.Close()
	for rows.Next() {
		var state, reason string
		var n int
		if err := rows.Scan(&state, &reason, &n); err != nil {
			return Status{}, err
		}
		switch state {
		case "queued":
			st.Queued += n
		case "skipped":
			st.Skipped += n
			st.Reasons[reason] += n
		default:
			st.Pending += n
		}
	}
	return st, rows.Err()
}

// SetTags replaces the tags of a contact.
func SetTags(ctx context.Context, db *sql.DB, contact core.PrincipalID, tags []string) error {
	if len(tags) > 20 {
		return errors.New("at most 20 tags")
	}
	for _, t := range tags {
		if !ValidTag(t) {
			return fmt.Errorf("tag %q must be 1 to 32 lowercase letters, digits, hyphens or underscores", t)
		}
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, "DELETE FROM contact_tags WHERE contact_id = ?", string(contact)); err != nil {
		return err
	}
	for _, t := range tags {
		if _, err := tx.ExecContext(ctx, "INSERT OR IGNORE INTO contact_tags (contact_id, tag) VALUES (?, ?)", string(contact), t); err != nil {
			return err
		}
	}
	return tx.Commit()
}
