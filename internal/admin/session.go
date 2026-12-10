package admin

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// sessionTokenKey is unexported on purpose: only code in this package can set
// it, so no HTTP header, query or body can ever carry it.
type sessionTokenKey struct{}

// InProcessSessionRequest returns a copy of r that the Admin handler will
// authenticate as the admin token tokenID, without any bearer secret. It is
// meant for the in-process Web Panel only. The handler re-reads the token on
// every request, so a revoked token (or one that no longer exists) is refused
// and the stored role and scope always win.
func InProcessSessionRequest(r *http.Request, tokenID string) *http.Request {
	r = r.WithContext(context.WithValue(r.Context(), sessionTokenKey{}, tokenID))
	r.Header.Del("Authorization")
	return r
}

func sessionTokenID(r *http.Request) (string, bool) {
	id, ok := r.Context().Value(sessionTokenKey{}).(string)
	return id, ok
}

// AuthenticateByID loads the principal of a live (existing, not revoked)
// admin token by ID.
func AuthenticateByID(ctx context.Context, db *sql.DB, id string) (Principal, bool, error) {
	if id == "" {
		return Principal{}, false, nil
	}
	var p Principal
	var tid sql.NullString
	var revoked sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT id, name, role, scope, tenant_id, revoked_at
		FROM admin_tokens WHERE id = ?`, id).Scan(&p.TokenID, &p.Name, &p.Role, &p.Scope, &tid, &revoked)
	if errors.Is(err, sql.ErrNoRows) {
		return Principal{}, false, nil
	}
	if err != nil {
		return Principal{}, false, err
	}
	if revoked.Valid {
		return Principal{}, false, nil
	}
	p.TenantID = core.TenantID(tid.String)
	return p, true, nil
}
