package admin

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func (s *Server) handleStatus(r *http.Request) (any, error) {
	p := principalFrom(r)
	if s.opts.Engine == nil {
		return map[string]any{"ok": true, "role": p.Role, "scope": p.Scope}, nil
	}
	rep := s.opts.Engine.Health(r.Context())
	type tenantHealthJSON struct {
		engine.TenantHealthInfo
		Paused bool              `json:"paused"`
		Pause  engine.PauseState `json:"pause"`
	}
	tenants := make(map[string]tenantHealthJSON)
	for id, info := range rep.Tenants {
		if p.Scope == ScopeTenant && id != string(p.TenantID) {
			continue
		}
		tenants[id] = tenantHealthJSON{info, info.Paused.Effective(), info.Paused}
	}
	return struct {
		engine.HealthReport
		Tenants map[string]tenantHealthJSON `json:"tenants"`
		Role    string                      `json:"role"`
		Scope   string                      `json:"scope"`
	}{rep, tenants, p.Role, p.Scope}, nil
}

func (s *Server) handleGlobalPause(r *http.Request) (any, error) {
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	if err := s.opts.Engine.SetGlobalPause(r.Context(), true); err != nil {
		return nil, err
	}
	return map[string]bool{"paused": true}, nil
}

func (s *Server) handleGlobalResume(r *http.Request) (any, error) {
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	if err := s.opts.Engine.SetGlobalPause(r.Context(), false); err != nil {
		return nil, err
	}
	return map[string]bool{"paused": false}, nil
}

func (s *Server) handleListAgents(r *http.Request) (any, error) {
	ids, err := engine.TenantIDs(s.opts.Home)
	if err != nil {
		return nil, err
	}
	type agentSummary struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Timezone string `json:"timezone"`
		Plan     string `json:"plan"`
		Paused   bool   `json:"paused"`
		Profiles int    `json:"profiles"`
		Error    string `json:"error,omitempty"`
	}
	caller := principalFrom(r)
	out := make([]agentSummary, 0, len(ids))
	for _, id := range ids {
		// Defence in depth: tenant-scoped callers only ever see their own tenant.
		if caller.Scope == ScopeTenant && caller.TenantID != id {
			continue
		}
		a, err := s.opts.Home.LoadAgent(id)
		if err != nil {
			out = append(out, agentSummary{ID: string(id), Error: "configuration could not be loaded"})
			continue
		}
		paused := false
		if s.opts.Engine != nil {
			if ps, err := s.opts.Engine.TenantPauseState(r.Context(), id); err == nil {
				paused = ps.Effective()
			}
		}
		out = append(out, agentSummary{
			ID:       string(id),
			Name:     a.Tenant.Name,
			Timezone: a.Tenant.Timezone,
			Plan:     a.Tenant.Plan,
			Paused:   paused,
			Profiles: len(a.Profiles),
		})
	}
	return map[string]any{"agents": out}, nil
}

func (s *Server) handleCreateAgent(r *http.Request) (any, error) {
	var body struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Timezone string `json:"timezone"`
		Plan     string `json:"plan"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	tid := core.TenantID(body.ID)
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()

	if body.Name == "" {
		body.Name = body.ID
	}
	if body.Timezone == "" {
		body.Timezone = "UTC"
	}
	if body.Plan == "" {
		body.Plan = "starter"
	}
	if s.opts.Plans != nil {
		if _, ok := s.opts.Plans.Get(body.Plan); !ok {
			return nil, errStatus(http.StatusBadRequest, "unknown plan")
		}
	}
	if _, err := s.opts.Home.LoadAgent(tid); err == nil {
		return nil, errStatus(http.StatusConflict, "agent already exists")
	}
	yamlDoc := fmt.Sprintf("name: %q\ntimezone: %q\nplan: %q\nprofiles:\n  customer:\n    kind: public\n",
		body.Name, body.Timezone, body.Plan)
	if _, err := config.ParseAgent(tid, []byte(yamlDoc)); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := s.opts.Home.InitTenant(tid, "customer"); err != nil {
		return nil, err
	}
	if err := writeTenantFileAtomic(s.opts.Home, tid, "agent.yaml", []byte(yamlDoc)); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"id": body.ID, "name": body.Name, "plan": body.Plan}), nil
}

// handleGetAgent returns ONLY a safe masked summary (never raw agent.yaml or
// secrets), so scoped studio tokens cannot use it to bypass config masking.
func (s *Server) handleGetAgent(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	type profSummary struct {
		ID   string `json:"id"`
		Kind string `json:"kind"`
	}
	profs := make([]profSummary, 0, len(a.Profiles))
	for _, pr := range a.Profiles {
		profs = append(profs, profSummary{ID: string(pr.ID), Kind: string(pr.Kind)})
	}
	var paused engine.PauseState
	if s.opts.Engine != nil {
		paused, err = s.opts.Engine.TenantPauseState(r.Context(), tid)
		if err != nil {
			return nil, err
		}
	}
	return map[string]any{
		"id":       string(a.Tenant.ID),
		"name":     a.Tenant.Name,
		"timezone": a.Tenant.Timezone,
		"plan":     a.Tenant.Plan,
		"paused":   paused.Effective(),
		"pause":    paused,
		"profiles": profs,
	}, nil
}

// handleDeleteAgent stops the tenant before evicting its database and
// removing tenant data. The staged directory remains available for a retry
// if the filesystem removal fails after the database transaction commits.
func (s *Server) handleDeleteAgent(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()

	dir, err := s.opts.Home.TenantDir(tid)
	if err != nil {
		return nil, core.ErrNotFound
	}
	staged := filepath.Join(filepath.Dir(dir), ".deleting-"+string(tid))
	_, err = os.Lstat(dir)
	if errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Lstat(staged); errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		} else if err != nil {
			return nil, err
		}
		if err := deleteTenantRows(r.Context(), s.engineDB, tid); err != nil {
			return nil, err
		}
		if err := os.RemoveAll(staged); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": string(tid)}, nil
	}
	if err != nil {
		return nil, err
	}
	cleanup := func() error {
		if s.opts.Engine != nil {
			release, err := s.opts.Engine.Store().ReserveTenantRemoval(tid)
			if err != nil {
				return err
			}
			defer release()
		}
		return finishTenantRemoval(r.Context(), s.engineDB, tid, dir, staged)
	}
	if s.opts.Engine != nil {
		err = s.opts.Engine.RemoveAgent(r.Context(), tid, cleanup)
	} else {
		err = cleanup()
	}
	if err != nil {
		return nil, err
	}
	return map[string]any{"deleted": string(tid)}, nil
}

func finishTenantRemoval(ctx context.Context, db *sql.DB, tid core.TenantID, dir, staged string) error {
	if _, err := os.Lstat(staged); err == nil {
		return core.ErrConflict
	} else if !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err := os.Rename(dir, staged); err != nil {
		return err
	}
	if err := deleteTenantRows(ctx, db, tid); err != nil {
		return errors.Join(err, os.Rename(staged, dir))
	}
	if err := os.RemoveAll(staged); err != nil {
		return err
	}
	return nil
}

func deleteTenantRows(ctx context.Context, db *sql.DB, tenant core.TenantID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `SELECT name FROM sqlite_schema AS tbl
		WHERE type = 'table' AND EXISTS (
			SELECT 1 FROM pragma_table_info(tbl.name) WHERE name = 'tenant_id'
		)`)
	if err != nil {
		return err
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			return errors.Join(err, rows.Close())
		}
		tables = append(tables, table)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, table := range tables {
		identifier := `"` + strings.ReplaceAll(table, `"`, `""`) + `"`
		if _, err := tx.ExecContext(ctx, "DELETE FROM "+identifier+" WHERE tenant_id = ?", tenant); err != nil {
			return err
		}
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM tenants WHERE id = ?`, tenant); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) reloadAfterWrite(r *http.Request, id core.TenantID, result map[string]any) map[string]any {
	if message := s.reloadSaved(r, id); message != "" {
		result["reload_error"] = message
	}
	return result
}

func (s *Server) reloadSaved(r *http.Request, id core.TenantID) string {
	if s.opts.Engine != nil {
		if err := s.opts.Engine.Reload(r.Context(), id); err != nil {
			s.logFailure(r.Pattern, principalFrom(r), err)
			return "Configuration saved. The engine could not reload it."
		}
	}
	return ""
}

func (s *Server) handleReloadAgent(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	if err := s.opts.Engine.Reload(r.Context(), tid); err != nil {
		return nil, err
	}
	return map[string]any{"reloaded": string(tid)}, nil
}

func (s *Server) handleConfigView(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	raw, err := s.opts.Home.ReadTenantFile(tid, "agent.yaml")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	var node yaml.Node
	if err := yaml.Unmarshal(raw, &node); err != nil {
		return nil, errStatus(http.StatusBadRequest, "invalid yaml")
	}
	if hasAliasNode(&node) {
		return nil, errStatus(http.StatusBadRequest, "yaml aliases are not allowed")
	}
	masked := maskYAMLSecrets(&node)
	out, err := yaml.Marshal(masked)
	if err != nil {
		return nil, err
	}
	return map[string]any{"agent": string(tid), "yaml": string(out)}, nil
}

func (s *Server) handleGetConfig(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	raw, err := s.opts.Home.ReadTenantFile(tid, "agent.yaml")
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	return map[string]any{"agent": string(tid), "yaml": string(raw)}, nil
}

func (s *Server) handlePutConfig(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body struct {
		YAML string `json:"yaml"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if _, err := config.ParseAgent(tid, []byte(body.YAML)); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := writeTenantFileAtomic(s.opts.Home, tid, "agent.yaml", []byte(body.YAML)); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

func (s *Server) handlePutProfile(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	pid := r.PathValue("profile")
	if !config.ValidID(pid) {
		return nil, errStatus(http.StatusBadRequest, "invalid profile id")
	}
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body struct {
		Kind        string   `json:"kind"`
		Tools       []string `json:"tools"`
		Collections []string `json:"collections"`
		Channels    []string `json:"channels"`
		Models      []string `json:"models"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	raw, err := s.opts.Home.ReadTenantFile(tid, "agent.yaml")
	if err != nil {
		return nil, core.ErrNotFound
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	profs, _ := doc["profiles"].(map[string]any)
	if profs == nil {
		profs = map[string]any{}
	}
	profile, _ := profs[pid].(map[string]any)
	if profile == nil {
		profile = map[string]any{}
	}
	if body.Kind != "" {
		profile["kind"] = body.Kind
	}
	for key, value := range map[string][]string{
		"tools": body.Tools, "collections": body.Collections, "channels": body.Channels, "models": body.Models,
	} {
		if value != nil {
			profile[key] = value
		}
	}
	profs[pid] = profile
	doc["profiles"] = profs
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if _, err := config.ParseAgent(tid, out); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := writeTenantFileAtomic(s.opts.Home, tid, "agent.yaml", out); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

func (s *Server) handleDeleteProfile(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	pid := r.PathValue("profile")
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	raw, err := s.opts.Home.ReadTenantFile(tid, "agent.yaml")
	if err != nil {
		return nil, core.ErrNotFound
	}
	var doc map[string]any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	profs, _ := doc["profiles"].(map[string]any)
	if _, ok := profs[pid]; !ok {
		return nil, core.ErrNotFound
	}
	delete(profs, pid)
	out, err := yaml.Marshal(doc)
	if err != nil {
		return nil, err
	}
	if _, err := config.ParseAgent(tid, out); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := writeTenantFileAtomic(s.opts.Home, tid, "agent.yaml", out); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

func (s *Server) handleListRoutes(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"routes": rc.Routes}, nil
}

func (s *Server) handleAddRoute(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var rt engine.RouteSpec
	if err := decodeJSON(r, &rt); err != nil {
		return nil, err
	}
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	rc.Routes = append(rc.Routes, rt)
	if err := rc.Validate(); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := saveRuntimeYAML(s.opts.Home, tid, rc); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"routes": rc.Routes}), nil
}

func (s *Server) handleDeleteRoute(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	num, err := strconv.Atoi(r.PathValue("number"))
	if err != nil || num < 1 {
		return nil, errStatus(http.StatusBadRequest, "invalid route number")
	}
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	if num > len(rc.Routes) {
		return nil, core.ErrNotFound
	}
	rc.Routes = slices.Delete(rc.Routes, num-1, num)
	if err := saveRuntimeYAML(s.opts.Home, tid, rc); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"routes": rc.Routes}), nil
}

func (s *Server) handleListChannels(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	// Strip options values that look secret-like in case any exist.
	type chanView struct {
		Type     string `json:"type"`
		Account  string `json:"account"`
		Disabled bool   `json:"disabled,omitempty"`
	}
	out := make([]chanView, 0, len(rc.Channels))
	for _, ch := range rc.Channels {
		out = append(out, chanView{Type: ch.Type, Account: ch.Account, Disabled: ch.Disabled})
	}
	return map[string]any{"channels": out}, nil
}

func (s *Server) handlePutChannel(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	chType := r.PathValue("type")
	acct := r.PathValue("account")
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body struct {
		Disabled bool           `json:"disabled"`
		Options  map[string]any `json:"options"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	spec := engine.ChannelSpec{Type: chType, Account: acct, Disabled: body.Disabled, Options: body.Options}
	replaced := false
	for i := range rc.Channels {
		if rc.Channels[i].Type == chType && rc.Channels[i].Account == acct {
			rc.Channels[i] = spec
			replaced = true
			break
		}
	}
	if !replaced {
		rc.Channels = append(rc.Channels, spec)
	}
	if err := saveRuntimeYAML(s.opts.Home, tid, rc); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

func (s *Server) handleDeleteChannel(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	chType := r.PathValue("type")
	acct := r.PathValue("account")
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	before := len(rc.Channels)
	rc.Channels = slices.DeleteFunc(rc.Channels, func(c engine.ChannelSpec) bool {
		return c.Type == chType && c.Account == acct
	})
	if len(rc.Channels) == before {
		return nil, core.ErrNotFound
	}
	if err := saveRuntimeYAML(s.opts.Home, tid, rc); err != nil {
		return nil, err
	}
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

func saveRuntimeYAML(home config.Home, tid core.TenantID, rc engine.RuntimeConfig) error {
	b, err := yaml.Marshal(rc)
	if err != nil {
		return err
	}
	return saveValidatedRuntimeYAML(home, tid, b)
}

func saveValidatedRuntimeYAML(home config.Home, tid core.TenantID, b []byte) error {
	if _, err := engine.ParseRuntime(b); err != nil {
		return errStatus(http.StatusBadRequest, err.Error())
	}
	return writeTenantFileAtomic(home, tid, "runtime.yaml", b)
}

func writeTenantFileAtomic(home config.Home, tid core.TenantID, rel string, data []byte) error {
	clean, err := config.CleanRel(rel)
	if err != nil {
		return err
	}
	root, err := home.OpenTenantRoot(tid)
	if err != nil {
		return err
	}
	defer root.Close()
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".%s.%s.tmp", filepath.Base(clean), hex.EncodeToString(nonce[:]))
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = root.Rename(tmp, clean)
	}
	if err != nil {
		_ = root.Remove(tmp)
		return err
	}
	return nil
}

func hasAliasNode(n *yaml.Node) bool {
	if n == nil {
		return false
	}
	if n.Kind == yaml.AliasNode {
		return true
	}
	for _, c := range n.Content {
		if hasAliasNode(c) {
			return true
		}
	}
	return false
}

func maskYAMLSecrets(n *yaml.Node) *yaml.Node {
	if n == nil {
		return nil
	}
	cp := *n
	if len(n.Content) > 0 {
		cp.Content = make([]*yaml.Node, len(n.Content))
		for i, c := range n.Content {
			cp.Content[i] = maskYAMLSecrets(c)
		}
	}
	if cp.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(cp.Content); i += 2 {
			k := strings.ToLower(cp.Content[i].Value)
			if strings.Contains(k, "secret") || strings.Contains(k, "token") || strings.Contains(k, "key") || strings.Contains(k, "password") {
				cp.Content[i+1] = &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: "[REDACTED]"}
			}
		}
	}
	return &cp
}
