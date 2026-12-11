package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/hitl"
)

type approvalJSON struct {
	ID        string          `json:"id"`
	State     string          `json:"state"`
	Profile   string          `json:"profile"`
	Channel   string          `json:"channel"`
	Account   string          `json:"account"`
	ChatID    string          `json:"chat_id"`
	Principal string          `json:"principal"`
	Tool      string          `json:"tool"`
	Args      json.RawMessage `json:"args"`
	ArgsHash  string          `json:"args_hash"`
	Summary   string          `json:"summary"`
	Execution bool            `json:"execution"`
	DecidedBy string          `json:"decided_by,omitempty"`
	DecidedAt string          `json:"decided_at,omitempty"`
	ExpiresAt string          `json:"expires_at"`
}

func approvalView(ctx context.Context, db *sql.DB, a hitl.Approval) (approvalJSON, error) {
	req := a.Request
	id := req.Identity
	out := approvalJSON{
		ID: a.ID, State: a.State, Profile: string(id.Profile), Principal: string(id.Principal),
		Tool: req.Call.Name, Args: req.Call.Args, ArgsHash: a.ArgsHash, Summary: a.ArgsSummaryRedacted,
		Execution: req.Execution, ExpiresAt: a.ExpiresAt.UTC().Format(time.RFC3339),
		DecidedBy: string(a.DecidedBy),
	}
	if !a.DecidedAt.IsZero() {
		out.DecidedAt = a.DecidedAt.UTC().Format(time.RFC3339)
	}
	// HITL readback carries the conversation ID. Its channel address lives in the tenant DB.
	err := db.QueryRowContext(ctx, `SELECT channel, account, chat_id FROM conversations WHERE id = ?`, id.Conversation).
		Scan(&out.Channel, &out.Account, &out.ChatID)
	if errors.Is(err, sql.ErrNoRows) { // an erased conversation must not hide the approval
		err = nil
	}
	return out, err
}
