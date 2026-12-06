// Package audit records structured decisions in tamper-evident, hash-chained tables. Prompts,
// payloads and secrets are never recorded: every free-text field passes a mandatory redactor,
// and a logger without one cannot be constructed. A failed write is returned so callers can
// fail closed.
package audit

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrNoRedactor is returned when a logger is built without a literal-secret redactor.
var ErrNoRedactor = errors.New("audit: a redactor is required")

// Event is one decision or model/tool outcome of a tenant.
type Event struct {
	At       time.Time
	Identity core.Identity
	Stage    string
	Model    string
	Tool     string
	Decision core.Decision
	Reason   string
	Usage    core.Usage
	Error    string // redacted by the logger
}

// Logger appends events and applies retention.
type Logger interface {
	Record(ctx context.Context, ev Event) error
	// Purge removes events older than cutoff.
	Purge(ctx context.Context, cutoff time.Time) (int64, error)
}

// Log is the Logger of one tenant database (agent.db audit_log).
type Log struct {
	db     *sql.DB
	tenant core.TenantID
	redact func(string) string
}

var _ Logger = (*Log)(nil)

// New returns the logger of the tenant that owns db. redact removes literal secret values
// (secrets.Resolver.Redactor for the tenant) before the pattern redactor runs; nil is an error.
func New(db *sql.DB, tenant core.TenantID, redact func(string) string) (*Log, error) {
	if redact == nil {
		return nil, ErrNoRedactor
	}
	if db == nil || !core.ValidTenantID(tenant) {
		return nil, errors.New("audit: database and a valid tenant are required")
	}
	return &Log{db: db, tenant: tenant, redact: redact}, nil
}

// Record implements Logger. A cancelled turn is still recorded. Personal principals are
// stored only as an HMAC under the contact's own salt, so erasing the salt (Ley 1581)
// unlinks the rows without mutating the chain.
func (l *Log) Record(ctx context.Context, ev Event) error {
	if ev.Identity.Tenant != l.tenant {
		return errors.New("audit: identity belongs to another tenant")
	}
	if ev.Stage == "" {
		return errors.New("audit: stage is required")
	}
	if !ev.Decision.Valid() {
		return errors.New("audit: invalid decision")
	}
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	ctx = context.WithoutCancel(ctx)
	tx, err := l.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: record: %w", err)
	}
	defer tx.Rollback()
	principal, mac, err := l.principal(ctx, tx, string(ev.Identity.Principal))
	if err != nil {
		return fmt.Errorf("audit: record: %w", err)
	}
	// Model and tool names can come from model output, so they are cleaned too.
	err = agentTable.appendRow(ctx, tx, []any{
		ev.At.UnixMilli(), string(ev.Identity.Profile), principal, mac, string(ev.Identity.Turn),
		clean(l.redact, ev.Stage), clean(l.redact, ev.Model), clean(l.redact, ev.Tool), ev.Decision.String(),
		clean(l.redact, ev.Reason), ev.Usage.InputTokens, ev.Usage.OutputTokens, clean(l.redact, ev.Error),
	})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("audit: record: %w", err)
	}
	return nil
}

// principal returns the (principal_id, principal_hmac) columns. A principal that is a stored
// contact is pseudonymized with its audit_hmac_salt (created on first use); any other
// principal, such as "job:<name>", is not personal data and is stored as is.
func (l *Log) principal(ctx context.Context, tx *sql.Tx, p string) (string, string, error) {
	if p == "" {
		return "", "", nil
	}
	var salt []byte
	err := tx.QueryRowContext(ctx, "SELECT audit_hmac_salt FROM contacts WHERE id = ?", p).Scan(&salt)
	if errors.Is(err, sql.ErrNoRows) {
		return clean(l.redact, p), "", nil
	}
	if err != nil {
		return "", "", err
	}
	if len(salt) == 0 {
		salt = make([]byte, 16)
		if _, err := rand.Read(salt); err != nil {
			return "", "", err
		}
		res, err := tx.ExecContext(ctx, "UPDATE contacts SET audit_hmac_salt = ? WHERE id = ? AND (audit_hmac_salt IS NULL OR length(audit_hmac_salt) = 0)", salt, p)
		if err != nil {
			return "", "", err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return "", "", err
		}
		if n != 1 {
			// Someone else stored a salt first (or the contact vanished): use the stored one.
			if err := tx.QueryRowContext(ctx, "SELECT audit_hmac_salt FROM contacts WHERE id = ?", p).Scan(&salt); err != nil {
				return "", "", fmt.Errorf("audit: re-read salt: %w", err)
			}
			if len(salt) == 0 {
				return "", "", errors.New("audit: contact has no usable HMAC salt")
			}
		}
	}
	m := hmac.New(sha256.New, salt)
	m.Write([]byte(p))
	return "", hex.EncodeToString(m.Sum(nil)), nil
}

// Verify checks the hash chain and returns the number of rows verified.
func (l *Log) Verify(ctx context.Context) (int64, error) { return agentTable.verify(ctx, l.db) }

// Purge implements Logger.
func (l *Log) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	n, err := agentTable.purge(ctx, l.db, cutoff.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("audit: purge: %w", err)
	}
	return n, nil
}

// AdminEvent is one decision of the admin API.
type AdminEvent struct {
	At       time.Time
	TokenID  string // empty for anonymous requests
	Role     string // "studio", "lead", "client" or empty
	Action   string
	Target   string // redacted by the logger
	Decision string // "allow" or "deny"
}

// AdminLog is the logger of engine.db admin_audit.
type AdminLog struct {
	db     *sql.DB
	redact func(string) string
}

// NewAdmin returns the admin audit logger. redact must not be nil.
func NewAdmin(db *sql.DB, redact func(string) string) (*AdminLog, error) {
	if redact == nil {
		return nil, ErrNoRedactor
	}
	if db == nil {
		return nil, errors.New("audit: database is required")
	}
	return &AdminLog{db: db, redact: redact}, nil
}

// Record appends an admin decision. The target is redacted, length-capped and valid UTF-8.
func (a *AdminLog) Record(ctx context.Context, ev AdminEvent) error {
	if ev.Action == "" {
		return errors.New("audit: action is required")
	}
	if ev.Decision != "allow" && ev.Decision != "deny" {
		return errors.New("audit: decision must be allow or deny")
	}
	var role, token any
	switch ev.Role {
	case "":
	case "studio", "lead", "client":
		role = ev.Role
	default:
		return fmt.Errorf("audit: invalid role %q", ev.Role)
	}
	if ev.TokenID != "" {
		token = clean(a.redact, ev.TokenID)
	}
	if ev.At.IsZero() {
		ev.At = time.Now()
	}
	ctx = context.WithoutCancel(ctx)
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("audit: admin record: %w", err)
	}
	defer tx.Rollback()
	err = adminTable.appendRow(ctx, tx, []any{ev.At.UnixMilli(), token, role,
		clean(a.redact, strings.TrimSpace(ev.Action)), clean(a.redact, ev.Target), ev.Decision})
	if err == nil {
		err = tx.Commit()
	}
	if err != nil {
		return fmt.Errorf("audit: admin record: %w", err)
	}
	return nil
}

// Verify checks the hash chain and returns the number of rows verified.
func (a *AdminLog) Verify(ctx context.Context) (int64, error) { return adminTable.verify(ctx, a.db) }

// Purge removes admin audit rows older than cutoff.
func (a *AdminLog) Purge(ctx context.Context, cutoff time.Time) (int64, error) {
	n, err := adminTable.purge(ctx, a.db, cutoff.UnixMilli())
	if err != nil {
		return 0, fmt.Errorf("audit: admin purge: %w", err)
	}
	return n, nil
}
