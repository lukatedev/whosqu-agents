package engine

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// SupportRequest is a request left for studio operators in engine.db.
type SupportRequest struct {
	ID          string           `json:"id"`
	TenantID    core.TenantID    `json:"tenant_id"`
	ProfileID   core.ProfileID   `json:"profile_id"`
	PrincipalID core.PrincipalID `json:"principal_id,omitempty"`
	Kind        string           `json:"kind"`
	Text        string           `json:"text"`
	Status      string           `json:"status"`
	CreatedAt   time.Time        `json:"created_at"`
	DoneAt      *time.Time       `json:"done_at,omitempty"`
}

// CreateSupportRequest inserts a support request in engine.db.
func (e *Engine) CreateSupportRequest(ctx context.Context, id core.Identity, kind, text string) (SupportRequest, error) {
	if !core.ValidTenantID(id.Tenant) || id.Profile == "" {
		return SupportRequest{}, core.ErrInvalidIdentity
	}
	switch kind {
	case "plan_upgrade", "storage_compaction", "other":
	default:
		kind = "other"
	}
	now := time.Now().UTC()
	req := SupportRequest{
		ID:          rand.Text(),
		TenantID:    id.Tenant,
		ProfileID:   id.Profile,
		PrincipalID: id.Principal,
		Kind:        kind,
		Text:        text,
		Status:      "open",
		CreatedAt:   now,
	}
	_, err := e.store.Engine().ExecContext(ctx, `INSERT INTO support_requests
		(id, tenant_id, profile_id, principal_id, kind, text, status, created_at)
		VALUES (?, ?, ?, ?, ?, ?, 'open', ?)`,
		req.ID, string(req.TenantID), string(req.ProfileID), string(req.PrincipalID), req.Kind, req.Text, now.UnixMilli())
	if err != nil {
		return SupportRequest{}, fmt.Errorf("engine: support request: %w", err)
	}
	return req, nil
}

// ListSupportRequests returns support requests filtered optionally by status.
func (e *Engine) ListSupportRequests(ctx context.Context, status string) ([]SupportRequest, error) {
	q := `SELECT id, tenant_id, profile_id, principal_id, kind, text, status, created_at, done_at FROM support_requests`
	var args []any
	if status != "" {
		q += ` WHERE status = ?`
		args = append(args, status)
	}
	q += ` ORDER BY created_at DESC LIMIT 200`
	rows, err := e.store.Engine().QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SupportRequest{}
	for rows.Next() {
		var r SupportRequest
		var created int64
		var done sql.NullInt64
		if err := rows.Scan(&r.ID, &r.TenantID, &r.ProfileID, &r.PrincipalID, &r.Kind, &r.Text, &r.Status, &created, &done); err != nil {
			return nil, err
		}
		r.CreatedAt = time.UnixMilli(created).UTC()
		if done.Valid {
			t := time.UnixMilli(done.Int64).UTC()
			r.DoneAt = &t
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// CompleteSupportRequest marks a support request as done.
func (e *Engine) CompleteSupportRequest(ctx context.Context, requestID string) error {
	res, err := e.store.Engine().ExecContext(ctx, `UPDATE support_requests SET status = 'done', done_at = ? WHERE id = ?`,
		time.Now().UnixMilli(), requestID)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return errors.Join(core.ErrNotFound, errors.New("unknown support request"))
	}
	return nil
}
