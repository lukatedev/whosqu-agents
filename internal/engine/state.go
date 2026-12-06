package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	stateGlobalPause = "paused"
	stateStudioPause = "paused_studio"
	stateClientPause = "paused_client"
)

// ErrPausedByStudio is returned when a client token tries to unpause a tenant
// that was paused by studio or by configuration.
var ErrPausedByStudio = errors.New("engine: agent is paused by studio or configuration")

// PauseState describes why a tenant is paused.
type PauseState struct {
	Global bool `json:"global"`
	Config bool `json:"config"`
	Studio bool `json:"studio"`
	Client bool `json:"client"`
}

// Effective reports whether any pause switch is active.
func (p PauseState) Effective() bool {
	return p.Global || p.Config || p.Studio || p.Client
}

// SetGlobalPause sets or clears the engine-wide pause switch in engine_state.
func (e *Engine) SetGlobalPause(ctx context.Context, paused bool) error {
	val := "0"
	if paused {
		val = "1"
	}
	_, err := e.store.Engine().ExecContext(ctx, `INSERT INTO engine_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, stateGlobalPause, val)
	return err
}

// GlobalPaused reports whether the engine-wide pause switch is active.
func (e *Engine) GlobalPaused(ctx context.Context) (bool, error) {
	var val string
	err := e.store.Engine().QueryRowContext(ctx, `SELECT value FROM engine_state WHERE key = ?`, stateGlobalPause).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return val == "1", nil
}

// TenantPauseState returns the pause flags for a tenant.
func (e *Engine) TenantPauseState(ctx context.Context, id core.TenantID) (PauseState, error) {
	g, err := e.GlobalPaused(ctx)
	if err != nil {
		return PauseState{}, err
	}
	ps := PauseState{Global: g}
	if s := e.agent(id); s != nil {
		ps.Config = s.rtCfg.Paused
	}
	db, release, err := e.store.Tenant(ctx, id)
	if err != nil {
		return ps, err
	}
	defer release()
	ps.Studio, err = agentStateFlag(ctx, db, stateStudioPause)
	if err != nil {
		return ps, err
	}
	ps.Client, err = agentStateFlag(ctx, db, stateClientPause)
	return ps, err
}

// SetTenantPause sets or clears a tenant pause switch on behalf of actorRole
// ("studio" or "client"). A client cannot unpause a studio or config pause.
func (e *Engine) SetTenantPause(ctx context.Context, id core.TenantID, actorRole string, paused bool) error {
	if actorRole != "studio" && actorRole != "client" {
		return fmt.Errorf("engine: invalid pause role %q", actorRole)
	}
	ps, err := e.TenantPauseState(ctx, id)
	if err != nil {
		return err
	}
	if !paused && actorRole == "client" && (ps.Studio || ps.Config || ps.Global) {
		return ErrPausedByStudio
	}
	db, release, err := e.store.Tenant(ctx, id)
	if err != nil {
		return err
	}
	defer release()
	key := stateClientPause
	if actorRole == "studio" {
		key = stateStudioPause
	}
	val := "0"
	if paused {
		val = "1"
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, val); err != nil {
		return err
	}
	// If studio resumes, also clear client pause if requested.
	if actorRole == "studio" && !paused {
		_, _ = db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, '0')
			ON CONFLICT (key) DO UPDATE SET value = '0'`, stateClientPause)
	}
	// Reflect effective pause in engine.db tenants table.
	eff := paused
	if !paused {
		next, err := e.TenantPauseState(ctx, id)
		if err == nil {
			eff = next.Effective()
		}
	}
	_, _ = e.store.Engine().ExecContext(ctx, `UPDATE tenants SET paused = ? WHERE id = ?`, b2i(eff), string(id))
	return nil
}

func agentStateFlag(ctx context.Context, db *sql.DB, key string) (bool, error) {
	var val string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, key).Scan(&val)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return val == "1", nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// NowUTC returns current UTC time.
func nowMillis() int64 { return time.Now().UnixMilli() }
