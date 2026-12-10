package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const policyFile = "policy.yaml"

// policyProfile resolves the profile of an existing agent. Unknown agent and unknown
// profile return the same core.ErrNotFound so neither is an existence oracle.
func (s *Server) policyProfile(tid core.TenantID, pid string) (core.Profile, error) {
	if !config.ValidID(pid) {
		return core.Profile{}, core.ErrNotFound
	}
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, config.ErrInvalidID) || errors.Is(err, config.ErrPathEscape) {
			return core.Profile{}, core.ErrNotFound
		}
		return core.Profile{}, err
	}
	for _, p := range a.Profiles {
		if string(p.ID) == pid {
			return p, nil
		}
	}
	return core.Profile{}, core.ErrNotFound
}

// specJSON converts a spec to its snake_case document form (the YAML key names).
func specJSON(spec *policy.Spec) (any, error) {
	raw, err := yaml.Marshal(spec)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		return nil, err
	}
	return doc, nil
}

func (s *Server) handleGetPolicy(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	prof, err := s.policyProfile(tid, r.PathValue("profile"))
	if err != nil {
		return nil, err
	}
	raw, err := s.opts.Home.ReadTenantFile(tid, filepath.Join("profiles", string(prof.ID), policyFile))
	if errors.Is(err, fs.ErrNotExist) {
		return map[string]any{"exists": false, "spec": nil, "yaml": ""}, nil
	}
	if err != nil {
		return nil, err
	}
	spec, err := policy.ParseSpec(raw)
	if err != nil {
		// A stored file that no longer parses is a server-side fault, not input.
		return nil, fmt.Errorf("stored policy invalid: %w", err)
	}
	doc, err := specJSON(spec)
	if err != nil {
		return nil, err
	}
	return map[string]any{"exists": true, "spec": doc, "yaml": s.opts.Redact(string(raw))}, nil
}

func readSpecBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, policy.MaxSpecBytes+1))
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, "could not read body")
	}
	if len(b) > policy.MaxSpecBytes {
		return nil, errStatus(http.StatusRequestEntityTooLarge, fmt.Sprintf("policy larger than %d bytes", policy.MaxSpecBytes))
	}
	return b, nil
}

func validateSpecBytes(b []byte) (*policy.Spec, error) {
	if err := config.CheckText(string(b)); err != nil {
		return nil, errStatus(http.StatusBadRequest, "policy.yaml: "+err.Error())
	}
	spec, err := policy.ParseSpec(b)
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	return spec, nil
}

func (s *Server) handlePutPolicy(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	prof, err := s.policyProfile(tid, r.PathValue("profile"))
	if err != nil {
		return nil, err
	}
	body, err := readSpecBody(r)
	if err != nil {
		return nil, err
	}
	spec, err := validateSpecBytes(body)
	if err != nil {
		return nil, err
	}
	// Store the canonical form of the validated spec, never the caller's bytes.
	canonical, err := yaml.Marshal(spec)
	if err != nil {
		return nil, err
	}
	if _, err := policy.ParseSpec(canonical); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := writeProfileFileAtomic(s.opts.Home, tid, string(prof.ID), policyFile, canonical); err != nil {
		return nil, err
	}
	sum := sha256.Sum256(canonical)
	p := principalFrom(r)
	s.auditAction(r, p, "policy.put", fmt.Sprintf("%s/%s sha256=%s", tid, prof.ID, hex.EncodeToString(sum[:8])), http.StatusOK)
	return s.reloadAfterWrite(r, tid, map[string]any{"ok": true}), nil
}

// auditAction records an extra admin audit entry for a policy action. The target is
// redacted before it is stored.
func (s *Server) auditAction(r *http.Request, p Principal, action, target string, code int) {
	s.auditDecision(r.Context(), p, action, audit.RedactSecrets(target), code)
}

// writeProfileFileAtomic writes profiles/<profile>/<name> through the tenant root: temp file
// in the same directory, fsync, rename, mode 0600, no symlink or ".." traversal.
func writeProfileFileAtomic(home config.Home, tid core.TenantID, profile, name string, data []byte) error {
	root, err := home.OpenTenantRoot(tid)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, d := range []string{"profiles", filepath.Join("profiles", profile)} {
		if err := root.Mkdir(d, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	dir, err := root.OpenRoot(filepath.Join("profiles", profile))
	if err != nil {
		return fmt.Errorf("%w: %v", config.ErrPathEscape, err)
	}
	defer dir.Close()
	nonce := make([]byte, 6)
	if _, err := rand.Read(nonce); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".%s.%s.tmp", name, hex.EncodeToString(nonce))
	f, err := dir.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err = errors.Join(err, f.Sync(), f.Close()); err == nil {
		err = dir.Rename(tmp, name)
	}
	if err != nil {
		_ = dir.Remove(tmp)
		return err
	}
	return nil
}

func (s *Server) handleSimulatePolicy(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	prof, err := s.policyProfile(tid, r.PathValue("profile"))
	if err != nil {
		return nil, err
	}
	var body struct {
		Tool    string          `json:"tool"`
		Args    map[string]any  `json:"args"`
		Tainted bool            `json:"tainted"`
		Trust   string          `json:"trust"`
		Spec    json.RawMessage `json:"spec"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Tool == "" {
		return nil, errStatus(http.StatusBadRequest, "tool is required")
	}
	var spec *policy.Spec
	if len(body.Spec) > 0 && string(body.Spec) != "null" {
		if len(body.Spec) > policy.MaxSpecBytes {
			return nil, errStatus(http.StatusRequestEntityTooLarge, "spec too large")
		}
		if spec, err = validateSpecBytes(body.Spec); err != nil {
			return nil, err
		}
	} else if spec, err = s.opts.Home.LoadPolicy(tid, prof.ID); err != nil {
		return nil, fmt.Errorf("stored policy invalid: %w", err)
	}
	trust := core.ProfileMaxTrust(prof.Kind)
	if body.Trust != "" {
		t, err := core.ParseTrust(body.Trust)
		if err != nil {
			return nil, errStatus(http.StatusBadRequest, "invalid trust")
		}
		trust = min(t, trust)
	}
	ident := core.Identity{
		Tenant: tid, Profile: prof.ID, ProfileKind: prof.Kind,
		Principal: "admin:simulate", Trust: trust, Origin: core.OriginDirect,
	}
	// An unknown tool gets the zero ToolDef (EffectExternal), so it fails closed.
	def, known := core.ToolDef{}, false
	if s.opts.ToolDef != nil {
		def, known = s.opts.ToolDef(tid, body.Tool)
	}
	def.Name = body.Tool
	rawArgs, err := json.Marshal(body.Args)
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, "invalid args")
	}
	if body.Args == nil {
		rawArgs = []byte("{}")
	}
	dir, err := s.opts.Home.TenantDir(tid)
	if err != nil {
		return nil, core.ErrNotFound
	}
	decision, reason := policy.Evaluate(r.Context(), spec, policy.Env{TenantDir: dir}, ident, prof, def,
		core.ToolCall{ID: "simulate", Name: body.Tool, Args: rawArgs}, body.Tainted)
	s.auditAction(r, principalFrom(r), "policy.simulate",
		fmt.Sprintf("%s/%s tool=%s decision=%s reason=%s", tid, prof.ID, body.Tool, decision, reason), http.StatusOK)
	return map[string]any{"decision": decision.String(), "reason": reason, "tool_known": known}, nil
}
