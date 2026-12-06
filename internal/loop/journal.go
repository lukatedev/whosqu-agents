package loop

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// State of a journalled tool call in the tool_calls table.
type State string

const (
	StateStarted State = "started"
	StateDone    State = "done"
	StateFailed  State = "failed"
	StateDenied  State = "denied"
)

// Entry is one journalled tool call.
type Entry struct {
	Tool     string
	ArgsHash string
	State    State
	Result   *core.ToolResult // nil while started
}

// Journal records tool calls write-ahead before execution so side effects are
// not repeated across crashes or retries.
type Journal interface {
	Get(ctx context.Context, turn core.TurnID, callID string) (Entry, bool, error)
	// Start fails if the (turn_id, call_id) row already exists.
	Start(ctx context.Context, turn core.TurnID, call core.ToolCall, effect core.Effect) error
	Finish(ctx context.Context, turn core.TurnID, callID string, s State, r core.ToolResult) error
}

// ArgsHash returns the SHA-256 hex digest of raw tool arguments.
func ArgsHash(args json.RawMessage) string {
	h := sha256.Sum256(args)
	return hex.EncodeToString(h[:])
}

type sqlJournal struct{ db *sql.DB }

// NewJournal stores the write-ahead tool journal in the tool_calls table.
// The parent row in turns must already exist.
func NewJournal(db *sql.DB) Journal { return sqlJournal{db} }

func (j sqlJournal) Get(ctx context.Context, turn core.TurnID, callID string) (Entry, bool, error) {
	var e Entry
	var result sql.NullString
	err := j.db.QueryRowContext(ctx,
		"SELECT tool, args_hash, state, result_json FROM tool_calls WHERE turn_id = ? AND call_id = ?",
		string(turn), callID).Scan(&e.Tool, &e.ArgsHash, &e.State, &result)
	if errors.Is(err, sql.ErrNoRows) {
		return Entry{}, false, nil
	}
	if err != nil {
		return Entry{}, false, fmt.Errorf("loop: journal: %w", err)
	}
	if result.Valid {
		if err := json.Unmarshal([]byte(result.String), &e.Result); err != nil {
			return Entry{}, false, fmt.Errorf("loop: journal result: %w", err)
		}
	}
	return e, true, nil
}

func (j sqlJournal) Start(ctx context.Context, turn core.TurnID, call core.ToolCall, effect core.Effect) error {
	_, err := j.db.ExecContext(ctx, `
		INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at)
		VALUES (?, ?, ?, ?, ?, 'started', ?)`,
		string(turn), call.ID, call.Name, effect.String(), ArgsHash(call.Args), time.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("loop: journal start: %w", err)
	}
	return nil
}

func (j sqlJournal) Finish(ctx context.Context, turn core.TurnID, callID string, s State, r core.ToolResult) error {
	b, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("loop: journal result: %w", err)
	}
	res, err := j.db.ExecContext(ctx,
		"UPDATE tool_calls SET state = ?, result_json = ?, finished_at = ? WHERE turn_id = ? AND call_id = ? AND state = 'started'",
		string(s), string(b), time.Now().UnixMilli(), string(turn), callID)
	if err != nil {
		return fmt.Errorf("loop: journal finish: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return fmt.Errorf("loop: journal finish: call %q is not running", callID)
	}
	return nil
}
