package hitl

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Check is the idempotent approval check used by the agent loop. It opens an
// approval for (turn_id, call_id) if none exists, returns HITL while pending,
// Allow + a sealed core.ApprovalReceipt exactly once when approved (consuming
// it with full origin verification), and Deny otherwise.
func (d *DB) Check(ctx context.Context, r Request) (core.Decision, string, core.ApprovalReceipt, error) {
	a, err := d.Create(ctx, r)
	if errors.Is(err, ErrMismatch) {
		return core.Deny, "", core.ApprovalReceipt{}, nil
	}
	if err != nil {
		return core.Deny, "", core.ApprovalReceipt{}, err
	}
	switch {
	case a.State == "pending" && d.now().Before(a.ExpiresAt):
		return core.HITL, a.ID, core.ApprovalReceipt{}, nil
	case a.State == "pending":
		_, err := d.update(ctx, "UPDATE approvals SET state = 'expired' WHERE id = ? AND state = 'pending'", a.ID)
		return core.Deny, a.ID, core.ApprovalReceipt{}, err
	case a.State != "approved":
		return core.Deny, a.ID, core.ApprovalReceipt{}, nil
	}
	receipt, err := d.Consume(ctx, a.ID, r.Identity, r.Call)
	switch {
	case err == nil:
		return core.Allow, a.ID, receipt, nil
	case errors.Is(err, ErrNotApproved), errors.Is(err, ErrMismatch), errors.Is(err, ErrExpired):
		return core.Deny, a.ID, core.ApprovalReceipt{}, nil
	default:
		return core.Deny, a.ID, core.ApprovalReceipt{}, err
	}
}

// Require implements ext.ApprovalGate. If an approval for (inv.Identity.Turn,
// inv.CallID) is already approved and matches full origin and args, Require
// consumes it and returns a sealed core.ApprovalReceipt. Otherwise it opens (or
// keeps) a pending approval and returns core.ErrApprovalRequired, or
// core.ErrPermissionDenied if denied/expired/mismatched.
func (d *DB) Require(ctx context.Context, inv core.Invocation, summaryRedacted string) (core.ApprovalReceipt, error) {
	if !inv.Identity.Valid() || inv.Identity.Tenant != d.tenant || inv.Identity.Turn == "" || inv.CallID == "" {
		return core.ApprovalReceipt{}, core.ErrInvalidIdentity
	}
	// Check if an approval row already exists for (turn_id, call_id) so we preserve
	// the exact tool name created by the loop or an earlier Require call.
	var existingID, existingTool string
	err := d.db.QueryRowContext(ctx,
		"SELECT id, tool FROM approvals WHERE turn_id = ? AND call_id = ?",
		string(inv.Identity.Turn), inv.CallID).Scan(&existingID, &existingTool)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return core.ApprovalReceipt{}, fmt.Errorf("hitl: require: %w", err)
	}
	toolName := existingTool
	if toolName == "" {
		toolName = inferToolName(summaryRedacted)
	}
	call := core.ToolCall{ID: inv.CallID, Name: toolName, Args: inv.Args}
	decision, _, receipt, err := d.Check(ctx, Request{
		Identity:        inv.Identity,
		Call:            call,
		SummaryRedacted: summaryRedacted,
	})
	if err != nil {
		return core.ApprovalReceipt{}, err
	}
	switch decision {
	case core.Allow:
		return receipt, nil
	case core.HITL:
		return core.ApprovalReceipt{}, core.ErrApprovalRequired
	default:
		return core.ApprovalReceipt{}, core.ErrPermissionDenied
	}
}

func inferToolName(summary string) string {
	s := strings.TrimSpace(summary)
	if s == "" {
		return "tool"
	}
	if name, _, ok := strings.Cut(s, ":"); ok {
		name = strings.TrimSpace(name)
		if name != "" && !strings.ContainsAny(name, " \t\n") {
			return name
		}
	}
	if fields := strings.Fields(s); len(fields) > 0 && len(fields[0]) <= 64 {
		return fields[0]
	}
	return "tool"
}

// Pending returns the approvals that can still be decided, oldest first.
func (d *DB) Pending(ctx context.Context) ([]Approval, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT id FROM approvals WHERE state = 'pending' AND expires_at > ?
		ORDER BY created_at, rowid`, d.now().UnixMilli())
	if err != nil {
		return nil, fmt.Errorf("hitl: pending: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return nil, fmt.Errorf("hitl: pending: %w", err)
		}
		ids = append(ids, id)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, fmt.Errorf("hitl: pending: %w", err)
	}
	out := make([]Approval, 0, len(ids))
	for _, id := range ids {
		a, err := d.get(ctx, id)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}
