package router

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrUnknownContact means the principal has no contact row.
var ErrUnknownContact = errors.New("router: unknown contact")

// Consent is the data-protection consent state of a contact. Zero times mean not given.
type Consent struct {
	At       time.Time `json:"at"`
	Version  string    `json:"version"`    // privacy notice that was accepted
	IntlAt   time.Time `json:"intl_at"`    // cross-border processing consent
	OptOutAt time.Time `json:"opt_out_at"` // zero while contact may receive messages
}

// MayContact reports whether a contact may receive a proactive message: they
// accepted notice version and did not opt out.
func (c Consent) MayContact(version string) bool {
	return version != "" && !c.At.IsZero() && c.Version == version && c.OptOutAt.IsZero()
}

// Required reports whether the contact must still see and accept the notice:
// only public profiles ask, and a new version asks again.
func (c Consent) Required(p core.Profile, version string) bool {
	return p.Kind == core.ProfilePublic && (c.At.IsZero() || c.IntlAt.IsZero() || c.Version != version)
}

func fromMillis(v sql.NullInt64) time.Time {
	if !v.Valid {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64).UTC()
}

// Consent returns the consent state of a contact.
func (r *DB) Consent(ctx context.Context, p core.PrincipalID) (Consent, error) {
	var at, intl, out sql.NullInt64
	var version sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT consent_at, consent_version, intl_consent_at, opt_out_at FROM contacts WHERE id = ?`, string(p)).
		Scan(&at, &version, &intl, &out)
	if errors.Is(err, sql.ErrNoRows) {
		return Consent{}, ErrUnknownContact
	}
	if err != nil {
		return Consent{}, fmt.Errorf("router: consent: %w", err)
	}
	return Consent{At: fromMillis(at), Version: version.String, IntlAt: fromMillis(intl), OptOutAt: fromMillis(out)}, nil
}

// SetOptOut records that the contact asked for no more messages, or undoes it.
func (r *DB) SetOptOut(ctx context.Context, p core.PrincipalID, out bool) error {
	var at any
	if out {
		at = r.now().UnixMilli()
	}
	res, err := r.db.ExecContext(ctx, "UPDATE contacts SET opt_out_at = ? WHERE id = ?", at, string(p))
	if err != nil {
		return fmt.Errorf("router: opt-out: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrUnknownContact, err)
	}
	return nil
}

// ReplayOptOut applies an opt-out or opt-in recorded at Unix millisecond at
// unless the contact holds a newer state. It reports whether the contact changed.
func (r *DB) ReplayOptOut(ctx context.Context, p core.PrincipalID, out bool, at int64) (bool, error) {
	q := "UPDATE contacts SET opt_out_at = ?1 WHERE id = ?2 AND (opt_out_at IS NULL OR opt_out_at < ?1)"
	if !out {
		q = "UPDATE contacts SET opt_out_at = NULL WHERE id = ?2 AND opt_out_at <= ?1"
	}
	res, err := r.db.ExecContext(ctx, q, at, string(p))
	if err != nil {
		return false, fmt.Errorf("router: replay opt-out: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// Rename corrects the display name of a contact. The name the platform reports
// no longer replaces it.
func (r *DB) Rename(ctx context.Context, p core.PrincipalID, name string) error {
	res, err := r.db.ExecContext(ctx, "UPDATE contacts SET display_name = ?, name_corrected_at = ? WHERE id = ?", name, r.now().UnixMilli(), string(p))
	if err != nil {
		return fmt.Errorf("router: rename: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrUnknownContact, err)
	}
	return nil
}

// RecordConsent stores acceptance of a notice version; international records
// separate consent for cross-border processing.
func (r *DB) RecordConsent(ctx context.Context, p core.PrincipalID, version string, international bool) error {
	if version == "" {
		return errors.New("router: consent needs a notice version")
	}
	now := r.now().UnixMilli()
	var intl any
	if international {
		intl = now
	}
	res, err := r.db.ExecContext(ctx, `UPDATE contacts SET consent_at = ?, consent_version = ?, intl_consent_at = ? WHERE id = ?`,
		now, version, intl, string(p))
	if err != nil {
		return fmt.Errorf("router: consent: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrUnknownContact, err)
	}
	return nil
}

var exports = []struct{ name, query string }{
	{"contact", "SELECT id, display_name, trust, consent_at, consent_version, intl_consent_at, opt_out_at, name_corrected_at, created_at FROM contacts WHERE id = ?"},
	{"identities", "SELECT platform, kind, value FROM contact_identities WHERE contact_id = ?"},
	{"approvals", "SELECT * FROM approvals WHERE requested_by = ? OR principal_id = ?"},
	{"usage", "SELECT * FROM usage WHERE principal_id = ?"},
	{"decisions", "SELECT * FROM audit_log WHERE principal_id = ?"},
}

// Export returns the contact data held in contacts, identities, approvals, usage
// and the audit log.
func (r *DB) Export(ctx context.Context, p core.PrincipalID) (map[string][]map[string]any, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("router: export: %w", err)
	}
	defer tx.Rollback()
	out := map[string][]map[string]any{}
	for _, e := range exports {
		var rows []map[string]any
		if e.name == "approvals" {
			rows, err = queryRows(ctx, tx, e.query, string(p), string(p))
		} else {
			rows, err = queryRows(ctx, tx, e.query, string(p))
		}
		if err != nil {
			return nil, fmt.Errorf("router: export %s: %w", e.name, err)
		}
		out[e.name] = rows
	}
	if len(out["contact"]) == 0 {
		return nil, ErrUnknownContact
	}
	return out, nil
}

func queryRows(ctx context.Context, tx *sql.Tx, q string, args ...any) ([]map[string]any, error) {
	rows, err := tx.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []map[string]any
	for rows.Next() {
		values := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range values {
			ptrs[i] = &values[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := map[string]any{}
		for i, c := range cols {
			row[c] = values[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// Delete removes the contact (along with its audit_hmac_salt, unlinking
// hash-chained audit_log rows without mutating the chain), deletes its
// approvals, and anonymises usage and change rows. Callers must erase memories
// and episodes first because agent.db enforces ON DELETE RESTRICT.
func (r *DB) Delete(ctx context.Context, p core.PrincipalID) error {
	if p == "" {
		return ErrUnknownContact
	}
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("router: delete: %w", err)
	}
	defer tx.Rollback()
	for _, q := range []string{
		"DELETE FROM approvals WHERE requested_by = ? OR principal_id = ?",
		"UPDATE approvals SET decided_by = NULL WHERE decided_by = ?",
		"UPDATE usage SET principal_id = '', conversation_id = '' WHERE principal_id = ?",
		"UPDATE changes SET actor_contact = NULL WHERE actor_contact = ?",
	} {
		var err error
		if q == "DELETE FROM approvals WHERE requested_by = ? OR principal_id = ?" {
			_, err = tx.ExecContext(ctx, q, string(p), string(p))
		} else {
			_, err = tx.ExecContext(ctx, q, string(p))
		}
		if err != nil {
			return fmt.Errorf("router: delete: %w", err)
		}
	}
	res, err := tx.ExecContext(ctx, "DELETE FROM contacts WHERE id = ?", string(p))
	if err != nil {
		return fmt.Errorf("router: delete: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(ErrUnknownContact, err)
	}
	return tx.Commit()
}
