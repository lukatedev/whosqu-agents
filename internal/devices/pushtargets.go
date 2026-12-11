package devices

import (
	"context"
	"time"
)

// PushTarget is a push row with the owning device's role and capability scopes,
// so a dispatcher can decide who may be told about an event.
type PushTarget struct {
	Push
	Role   Role
	Scopes []string
}

// ListPushTargets returns the push rows of active devices bound to the tenant
// plus those of unscoped studio devices. Devices of a vanished tenant are skipped.
func (s *Store) ListPushTargets(ctx context.Context, tenantID string) ([]PushTarget, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT p.device_id, p.kind, p.endpoint, p.salt, p.created_at, d.role, d.scopes
		FROM device_push p JOIN devices d ON d.id = p.device_id
		WHERE d.revoked_at IS NULL AND (d.tenant_id = ? OR (d.role = 'studio' AND d.scope = 'unscoped'))
		AND (d.tenant_id IS NULL OR EXISTS (SELECT 1 FROM tenants t WHERE t.id = d.tenant_id))
		ORDER BY p.created_at, p.device_id`, tenantID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []PushTarget
	for rows.Next() {
		var t PushTarget
		var kind, role, scopes string
		var at int64
		if err := rows.Scan(&t.DeviceID, &kind, &t.Endpoint, &t.Salt, &at, &role, &scopes); err != nil {
			return nil, err
		}
		t.Kind, t.CreatedAt = PushKind(kind), time.UnixMilli(at)
		t.Role, t.Scopes = Role(role), splitScopes(scopes)
		out = append(out, t)
	}
	return out, rows.Err()
}
