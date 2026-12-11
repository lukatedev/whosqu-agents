package admin

import (
	"net/http"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func providerSecretRef(provider string) (string, bool) {
	if !config.ValidID(provider) {
		return "", false
	}
	return gateway.ProviderSecretRef(provider)
}

type keyProviderView struct {
	Provider   string `json:"provider"`
	Configured bool   `json:"configured"`
}

// keyProviders lists the gateway's BYOK providers with whether a key is stored.
// It reports only presence, never key material or vault references.
func keyProviders(refs []string) []keyProviderView {
	out := []keyProviderView{}
	for _, name := range gateway.KnownProviders() {
		ref, ok := gateway.ProviderSecretRef(name)
		if !ok {
			continue
		}
		out = append(out, keyProviderView{Provider: name, Configured: slices.Contains(refs, ref)})
	}
	return out
}

func (s *Server) tenantRefs(r *http.Request, tid core.TenantID) ([]string, error) {
	if s.opts.Vaults == nil {
		return []string{}, nil
	}
	refs, err := s.opts.Vaults.Refs(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	if refs == nil {
		refs = []string{}
	}
	return refs, nil
}

// handleListKeys: studio gets the vault refs and the provider list; a client
// (byok only) never sees refs, since the vault also holds channel secrets.
func (s *Server) handleListKeys(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
	refs, err := s.tenantRefs(r, tid)
	if err != nil {
		return nil, err
	}
	if isClient(r) {
		return map[string]any{"providers": keyProviders(refs)}, nil
	}
	return map[string]any{"keys": refs, "providers": keyProviders(refs)}, nil
}

func (s *Server) handleGetKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
	provider := r.PathValue("provider")
	ref, ok := providerSecretRef(provider)
	if !ok {
		return nil, errStatus(http.StatusBadRequest, "unsupported provider")
	}
	refs, err := s.tenantRefs(r, tid)
	if err != nil {
		return nil, err
	}
	return keyProviderView{Provider: provider, Configured: slices.Contains(refs, ref)}, nil
}

// handlePutKey verifies a submitted customer API key WITHOUT holding any server
// lock across the external HTTP call, and registers the key into the tenant's
// vault/redactor ONLY AFTER verification succeeds (so unverified attacker input
// can never pollute global or cross-tenant redaction state!).
func (s *Server) handlePutKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
	if s.opts.KeyVerifier == nil {
		return nil, errStatus(http.StatusNotImplemented, "key verification unavailable")
	}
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
	if err := s.opts.KeyVerifier(r.Context(), provider, key); err != nil {
		return nil, errStatus(http.StatusBadGateway, "provider could not verify key")
	}

	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	// The plan can change during the verification call above: decide again.
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
	if err := s.opts.Vaults.Set(r.Context(), tid, ref, key); err != nil {
		return nil, err
	}
	out := map[string]any{"provider": provider, "stored": true}
	if principalFrom(r).Role == RoleStudio {
		out["ref"] = ref
	}
	return out, nil
}

func (s *Server) handleVerifyKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
	if s.opts.KeyVerifier == nil {
		return nil, errStatus(http.StatusNotImplemented, "key verification unavailable")
	}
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
	if err := s.opts.KeyVerifier(r.Context(), provider, val); err != nil {
		return nil, errStatus(http.StatusBadGateway, "provider could not verify key")
	}
	return map[string]any{"provider": provider, "verified": true}, nil
}

func (s *Server) handleDeleteKey(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if err := s.requireKeyAccess(r, tid); err != nil {
		return nil, err
	}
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
