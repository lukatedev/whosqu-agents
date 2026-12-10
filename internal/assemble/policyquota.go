package assemble

import (
	"context"
	"database/sql"
	"fmt"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	quotaWindow    = time.Hour
	quotaRetention = 24 * time.Hour
)

// QuotaStore persists admitted tool calls in the agent DB (policy_tool_calls) so
// max_calls_per_hour survives restarts. Admission is atomic: one mutex serialises the
// count-then-insert transaction of all callers of the store.
type QuotaStore struct {
	DB  *sql.DB
	Now func() time.Time // defaults to time.Now

	mu sync.Mutex
}

// Admit counts one call of tool by profile in turn against q. It returns "" when admitted or
// the reason code (quota.turn, quota.hour) when a limit is reached. A (turn, call) pair that
// was already admitted is admitted again without counting (a resumed or retried call).
func (s *QuotaStore) Admit(ctx context.Context, profile core.ProfileID, tool string, turn core.TurnID, callID string, q policy.QuotaRule) (string, error) {
	if s == nil || s.DB == nil {
		return "", fmt.Errorf("quota store unavailable")
	}
	now := time.Now
	if s.Now != nil {
		now = s.Now
	}
	nowMs := now().UnixMilli()
	s.mu.Lock()
	defer s.mu.Unlock()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return "", fmt.Errorf("quota: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	var seen int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM policy_tool_calls WHERE turn_id = ? AND call_id = ?", string(turn), callID).Scan(&seen); err != nil {
		return "", fmt.Errorf("quota: %w", err)
	}
	if seen > 0 {
		return "", nil
	}
	if q.MaxCallsPerTurn > 0 {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM policy_tool_calls WHERE turn_id = ? AND tool = ?", string(turn), tool).Scan(&n); err != nil {
			return "", fmt.Errorf("quota: %w", err)
		}
		if n >= q.MaxCallsPerTurn {
			return policy.ReasonQuotaTurn, nil
		}
	}
	if q.MaxCallsPerHour > 0 {
		var n int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM policy_tool_calls WHERE profile_id = ? AND tool = ? AND at_ms > ?",
			string(profile), tool, nowMs-quotaWindow.Milliseconds()).Scan(&n); err != nil {
			return "", fmt.Errorf("quota: %w", err)
		}
		if n >= q.MaxCallsPerHour {
			return policy.ReasonQuotaHour, nil
		}
	}
	if _, err := tx.ExecContext(ctx, "DELETE FROM policy_tool_calls WHERE at_ms < ?", nowMs-quotaRetention.Milliseconds()); err != nil {
		return "", fmt.Errorf("quota: prune: %w", err)
	}
	if _, err := tx.ExecContext(ctx, "INSERT INTO policy_tool_calls (profile_id, tool, turn_id, call_id, at_ms) VALUES (?, ?, ?, ?, ?)",
		string(profile), tool, string(turn), callID, nowMs); err != nil {
		return "", fmt.Errorf("quota: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", fmt.Errorf("quota: %w", err)
	}
	return "", nil
}
