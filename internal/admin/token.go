// Package admin serves the loopback-only Admin JSON API with strict RBAC
// (studio-unscoped, studio, lead, client), per-tenant isolation, hash-chained
// admin audit logging, and Ley 1581 data-subject export/erasure endpoints.
package admin

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	RoleStudio = "studio"
	// RoleLead is a strictly global, read-only operator-level role: it always
	// has ScopeUnscoped and can never be bound to a tenant. A tenant-bound
	// caller must use RoleClient (or a tenant-scoped RoleStudio token).
	RoleLead   = "lead"
	RoleClient = "client"

	ScopeUnscoped = "unscoped"
	ScopeTenant   = "tenant"
)

// Principal is an authenticated admin API caller derived strictly from its
// hashed bearer token in engine.db.
type Principal struct {
	// TokenID is the admin token id, or the device id for a device principal so
	// audit rows and stream caps are keyed by the device, not by a rotating token.
	TokenID  string
	Name     string
	Role     string
	Scope    string
	TenantID core.TenantID
	// DeviceID, DeviceTokenID and Scopes are set only for device principals.
	// Scopes only ever narrow what Role and Scope already allow.
	DeviceID      string
	DeviceTokenID string
	Scopes        []string
}

// IsDevice reports whether p authenticated with a device access token.
func (p Principal) IsDevice() bool { return p.DeviceID != "" }

// IsUnscopedStudio reports whether p is an operator-level unscoped studio token.
func (p Principal) IsUnscopedStudio() bool {
	return p.Role == RoleStudio && p.Scope == ScopeUnscoped && p.TenantID == ""
}

// TokenRecord is the public metadata of an admin token (never the secret).
type TokenRecord struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	Role      string     `json:"role"`
	Scope     string     `json:"scope"`
	TenantID  string     `json:"tenant_id,omitempty"`
	CreatedAt time.Time  `json:"created_at"`
	RevokedAt *time.Time `json:"revoked_at,omitempty"`
}

func hashToken(raw string) []byte {
	sum := sha256.Sum256([]byte(raw))
	return sum[:]
}

// CreateToken issues an unscoped studio or lead token.
func CreateToken(ctx context.Context, db *sql.DB, name, role string) (TokenRecord, string, error) {
	return CreateScopedToken(ctx, db, name, role, "")
}

// CreateScopedToken issues an admin token.
//   - role="client" requires a valid non-empty tenantID (scope="tenant").
//   - role="lead" requires an empty tenantID (scope="unscoped").
//   - role="studio" may be unscoped (tenantID=="") or tenant-scoped (tenantID!="").
func CreateScopedToken(ctx context.Context, db *sql.DB, name, role, tenantID string) (TokenRecord, string, error) {
	name = strings.TrimSpace(name)
	if name == "" || len(name) > 120 {
		return TokenRecord{}, "", errors.New("admin: token name is required (max 120 bytes)")
	}
	var scope string
	var tidVal any
	switch role {
	case RoleClient:
		if !config.ValidID(tenantID) {
			return TokenRecord{}, "", errors.New("admin: client token requires a valid tenant id")
		}
		scope = ScopeTenant
		tidVal = tenantID
	case RoleLead:
		if tenantID != "" {
			return TokenRecord{}, "", errors.New("admin: the lead role is global and cannot be scoped to a tenant; use the client role for a tenant-scoped token")
		}
		scope = ScopeUnscoped
		tidVal = nil
	case RoleStudio:
		if tenantID == "" {
			scope = ScopeUnscoped
			tidVal = nil
		} else {
			if !config.ValidID(tenantID) {
				return TokenRecord{}, "", errors.New("admin: invalid tenant id")
			}
			scope = ScopeTenant
			tidVal = tenantID
		}
	default:
		return TokenRecord{}, "", fmt.Errorf("admin: invalid role %q", role)
	}

	var rawBytes [32]byte
	if _, err := rand.Read(rawBytes[:]); err != nil {
		return TokenRecord{}, "", err
	}
	raw := "wsq_" + hex.EncodeToString(rawBytes[:])
	id, err := devices.RandomLetters(26) // letters only: digit runs would be masked in audit rows
	if err != nil {
		return TokenRecord{}, "", err
	}
	now := time.Now().UTC()
	_, err = db.ExecContext(ctx, `INSERT INTO admin_tokens (id, name, hash, role, scope, tenant_id, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?)`,
		id, name, hashToken(raw), role, scope, tidVal, now.UnixMilli())
	if err != nil {
		return TokenRecord{}, "", fmt.Errorf("admin: create token: %w", err)
	}
	return TokenRecord{
		ID:        id,
		Name:      name,
		Role:      role,
		Scope:     scope,
		TenantID:  tenantID,
		CreatedAt: now,
	}, raw, nil
}

// Authenticate verifies a bearer token against admin_tokens using constant-time
// hash comparison and ensures the token is not revoked.
func Authenticate(ctx context.Context, db *sql.DB, raw string) (Principal, bool, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return Principal{}, false, nil
	}
	want := hashToken(raw)
	var p Principal
	var stored []byte
	var tid sql.NullString
	var revoked sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT id, name, hash, role, scope, tenant_id, revoked_at
		FROM admin_tokens WHERE hash = ?`, want).Scan(&p.TokenID, &p.Name, &stored, &p.Role, &p.Scope, &tid, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, false, nil
	}
	if err != nil {
		return Principal{}, false, err
	}
	if subtle.ConstantTimeCompare(want, stored) != 1 || revoked.Valid {
		return Principal{}, false, nil
	}
	p.TenantID = core.TenantID(tid.String)
	return p, true, nil
}

// ListTokens lists all admin tokens without secrets.
func ListTokens(ctx context.Context, db *sql.DB) ([]TokenRecord, error) {
	rows, err := db.QueryContext(ctx, `SELECT id, name, role, scope, tenant_id, created_at, revoked_at
		FROM admin_tokens ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []TokenRecord{}
	for rows.Next() {
		var r TokenRecord
		var tid sql.NullString
		var created int64
		var revoked sql.NullInt64
		if err := rows.Scan(&r.ID, &r.Name, &r.Role, &r.Scope, &tid, &created, &revoked); err != nil {
			return nil, err
		}
		r.TenantID = tid.String
		r.CreatedAt = time.UnixMilli(created).UTC()
		if revoked.Valid {
			t := time.UnixMilli(revoked.Int64).UTC()
			r.RevokedAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// RevokeToken revokes one token by ID.
func RevokeToken(ctx context.Context, db *sql.DB, id string) error {
	res, err := db.ExecContext(ctx, `UPDATE admin_tokens SET revoked_at = ? WHERE id = ? AND revoked_at IS NULL`,
		time.Now().UnixMilli(), id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return core.ErrNotFound
	}
	return nil
}

// RevokeTenantTokens revokes every active token scoped to tenantID.
func RevokeTenantTokens(ctx context.Context, db *sql.DB, tenantID core.TenantID) error {
	_, err := db.ExecContext(ctx, `UPDATE admin_tokens SET revoked_at = ? WHERE tenant_id = ? AND revoked_at IS NULL`,
		time.Now().UnixMilli(), string(tenantID))
	return err
}
