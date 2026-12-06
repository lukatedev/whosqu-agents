package admin

import (
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func providerSecretRef(provider string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(provider)) {
	case "gemini":
		return "GEMINI_API_KEY", true
	case "anthropic":
		return "ANTHROPIC_API_KEY", true
	case "openai":
		return "OPENAI_API_KEY", true
	case "opencode-go":
		return "OPENCODE_GO_API_KEY", true
	default:
		return "", false
	}
}

func (s *Server) handleListKeys(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Vaults == nil {
		return map[string]any{"keys": []string{}}, nil
	}
	refs, err := s.opts.Vaults.Refs(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	return map[string]any{"keys": refs}, nil
}

// handlePutKey verifies a submitted customer API key WITHOUT holding any server
// lock across the external HTTP call, and registers the key into the tenant's
// vault/redactor ONLY AFTER verification succeeds (so unverified attacker input
// can never pollute global or cross-tenant redaction state!).
func (s *Server) handlePutKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if !core.ValidTenantID(tid) {
		return nil, core.ErrNotFound
	}
	if s.opts.Vaults == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "vault unavailable")
	}
	provider := r.PathValue("provider")
	ref, ok := providerSecretRef(provider)
	if !ok {
		return nil, errStatus(http.StatusBadRequest, "unsupported provider")
	}
	var body struct {
		Key string `json:"key"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	key := strings.TrimSpace(body.Key)
	if key == "" {
		return nil, errStatus(http.StatusBadRequest, "key is required")
	}

	// Verify BEFORE taking any per-tenant lock and BEFORE storing in the vault!
	if s.opts.KeyVerifier != nil {
		if err := s.opts.KeyVerifier(r.Context(), provider, key); err != nil {
			// Ephemeral request-scoped redaction: never echo the submitted key.
			msg := strings.ReplaceAll(err.Error(), key, "[REDACTED]")
			return nil, errStatus(http.StatusBadGateway, "key verification failed: "+msg)
		}
	}

	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.opts.Vaults.Set(r.Context(), tid, ref, key); err != nil {
		return nil, err
	}
	return map[string]any{"provider": provider, "ref": ref, "stored": true}, nil
}

func (s *Server) handleVerifyKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Vaults == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "vault unavailable")
	}
	provider := r.PathValue("provider")
	ref, ok := providerSecretRef(provider)
	if !ok {
		return nil, errStatus(http.StatusBadRequest, "unsupported provider")
	}
	// Read key briefly; do NOT hold lock across external HTTP verification!
	val, err := s.opts.Vaults.SecretFor(r.Context(), tid, "provider_custom", ref)
	if err != nil {
		return nil, core.ErrNotFound
	}
	if s.opts.KeyVerifier != nil {
		if err := s.opts.KeyVerifier(r.Context(), provider, val); err != nil {
			msg := strings.ReplaceAll(err.Error(), val, "[REDACTED]")
			return nil, errStatus(http.StatusBadGateway, "verification failed: "+msg)
		}
	}
	return map[string]any{"provider": provider, "verified": true}, nil
}

func (s *Server) handleDeleteKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Vaults == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "vault unavailable")
	}
	ref, ok := providerSecretRef(r.PathValue("provider"))
	if !ok {
		return nil, errStatus(http.StatusBadRequest, "unsupported provider")
	}
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if err := s.opts.Vaults.Delete(r.Context(), tid, ref); err != nil {
		return nil, err
	}
	return map[string]bool{"deleted": true}, nil
}
