package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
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
	was, err := e.GlobalPaused(ctx)
	if err != nil {
		return fmt.Errorf("engine: read global pause: %w", err)
	}
	// A tenant paused by another switch does not change effective state, so it
	// publishes nothing. Read before the write; a read failure counts as a
	// possible change (a spurious status event is harmless, a missing one is not).
	ids := e.ListTenants()
	changes := make(map[core.TenantID]bool, len(ids))
	for _, id := range ids {
		ps, perr := e.TenantPauseState(ctx, id)
		changes[id] = was != paused && (perr != nil || !(ps.Config || ps.Studio || ps.Client))
	}
	_, err = e.store.Engine().ExecContext(ctx, `INSERT INTO engine_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, stateGlobalPause, val)
	if err == nil {
		for _, id := range ids {
			if changes[id] {
				e.publishAgentStatus(id, paused)
			}
			if s := e.agent(id); s != nil {
				e.notifySlot(s, true)
			}
		}
	}
	return err
}

// GlobalPaused reports whether the engine-wide pause switch is active.
func (e *Engine) GlobalPaused(ctx context.Context) (bool, error) {
	var val string
	err := e.globalPause.QueryRowContext(ctx, stateGlobalPause).Scan(&val)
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
	var configPaused bool
	if s := e.agent(id); s != nil {
		configPaused = s.rtCfg.Paused
	}
	root, err := e.opts.Home.OpenTenantRoot(id)
	if err != nil {
		return PauseState{}, err
	}
	_, err = root.Lstat("agent.db")
	root.Close()
	if errors.Is(err, fs.ErrNotExist) {
		g, err := e.GlobalPaused(ctx)
		return PauseState{Global: g, Config: configPaused}, err
	}
	if err != nil {
		return PauseState{}, err
	}
	db, release, err := e.store.Tenant(ctx, id)
	if err != nil {
		return PauseState{}, err
	}
	defer release()
	return e.pauseState(ctx, db, configPaused)
}

func (e *Engine) pauseState(ctx context.Context, db *sql.DB, configPaused bool) (PauseState, error) {
	return e.readPauseState(ctx, configPaused, func() *sql.Row {
		return db.QueryRowContext(ctx, tenantPauseSQL, stateStudioPause, stateClientPause)
	})
}

const tenantPauseSQL = `SELECT
	COALESCE((SELECT value FROM agent_state WHERE key = ?), '0') = '1',
	COALESCE((SELECT value FROM agent_state WHERE key = ?), '0') = '1'`

func (rt *runtime) pauseStatus(ctx context.Context) (PauseState, error) {
	return rt.e.readPauseState(ctx, rt.rtCfg.Paused, func() *sql.Row {
		return rt.tenantPause.QueryRowContext(ctx, stateStudioPause, stateClientPause)
	})
}

func (e *Engine) readPauseState(ctx context.Context, configPaused bool, local func() *sql.Row) (PauseState, error) {
	g, err := e.GlobalPaused(ctx)
	ps := PauseState{Global: g, Config: configPaused}
	if err != nil {
		return ps, err
	}
	err = local().Scan(&ps.Studio, &ps.Client)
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
	if eff != ps.Effective() {
		e.publishAgentStatus(id, eff)
	}
	e.NotifyTenantWork(id)
	return nil
}

func b2i(b bool) int {
	if b {
		return 1
	}
	return 0
}

// NowUTC returns current UTC time.
func nowMillis() int64 { return time.Now().UnixMilli() }
