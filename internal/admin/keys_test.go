package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const adminKeysPath = "/v1/agents/tenant-a/keys/"

func setupAdminKeys(t *testing.T) (*Server, string) {
	t.Helper()
	home, _, s := setupTwoTenantEngine(t)
	keyPath := filepath.Join(t.TempDir(), "master.key")
	if err := secrets.GenerateMasterKeyFile(keyPath); err != nil {
		t.Fatal(err)
	}
	masterKey, err := secrets.LoadMasterKey(keyPath, home)
	if err != nil {
		t.Fatal(err)
	}
	s.opts.Vaults, err = secrets.New(home, masterKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, p8Token(t, s)
}

func TestAdminKeys_ProvidersComeFromGatewayRegistry(t *testing.T) {
	s, token := setupAdminKeys(t)
	const key = "synthetic-admin-provider-key"
	probes := 0
	s.opts.KeyVerifier = providerKeyVerifier(&http.Client{Transport: p8Transport(func(r *http.Request) (*http.Response, error) {
		probes++
		if r.Method != http.MethodGet || !strings.HasSuffix(r.URL.Path, "/models") {
			t.Errorf("unexpected key probe %s %s", r.Method, r.URL)
		}
		return &http.Response{StatusCode: http.StatusOK, Body: http.NoBody}, nil
	})})
	providers := gateway.KnownProviders()
	var factoryNames []string
	for _, factory := range gateway.BuiltinFactories() {
		factoryNames = append(factoryNames, factory.Kind())
	}
	if !slices.Equal(providers, factoryNames) {
		t.Fatalf("known providers %v differ from registered factories %v", providers, factoryNames)
	}
	for _, provider := range providers {
		ref, ok := gateway.ProviderSecretRef(provider)
		if !ok {
			if provider != "responses" {
				t.Errorf("missing BYOK ref for %s", provider)
			}
			continue
		}
		t.Run(provider, func(t *testing.T) {
			path := adminKeysPath + provider
			w := p8Request(t, s, token, http.MethodPut, path, map[string]string{"key": key})
			var result struct {
				Ref string `json:"ref"`
			}
			if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &result) != nil {
				t.Fatalf("PUT = %d %s", w.Code, w.Body)
			}
			if result.Ref != ref {
				t.Fatalf("PUT stored ref %q, want %q", result.Ref, ref)
			}
			if w := p8Request(t, s, token, http.MethodPost, path+"/verify", nil); w.Code != http.StatusOK {
				t.Fatalf("verify = %d %s", w.Code, w.Body)
			}
		})
	}
	before := probes
	for _, provider := range []string{"unknown-provider", "responses", "Gemini", "%20gemini", "gemini%2Fother"} {
		t.Run(provider, func(t *testing.T) {
			path := adminKeysPath + provider
			for _, method := range []string{http.MethodPut, http.MethodPost, http.MethodDelete} {
				requestPath := path
				if method == http.MethodPost {
					requestPath += "/verify"
				}
				w := p8Request(t, s, token, method, requestPath, map[string]string{"key": key})
				if w.Code != http.StatusBadRequest {
					t.Errorf("%s = %d %s, want 400", method, w.Code, w.Body)
				}
			}
		})
	}
	if probes != before {
		t.Error("unknown or malformed provider reached the key verifier")
	}
}

func TestAdminKeys_DeleteRemovesVaultSecretAndAudits(t *testing.T) {
	s, token := setupAdminKeys(t)
	const ref, secret = "GEMINI_API_KEY", "synthetic-key-to-delete"
	for _, tenant := range []core.TenantID{"tenant-a", "tenant-b"} {
		if err := s.opts.Vaults.Set(t.Context(), tenant, ref, secret); err != nil {
			t.Fatal(err)
		}
	}
	const path = adminKeysPath + "gemini"
	if w := p8Request(t, s, token, http.MethodDelete, path, nil); w.Code != http.StatusOK ||
		!strings.Contains(w.Body.String(), `"deleted":true`) || strings.Contains(w.Body.String(), secret) {
		t.Fatalf("DELETE status = %d, expected success without secret", w.Code)
	}
	if _, err := s.opts.Vaults.SecretFor(t.Context(), "tenant-a", ext.PurposeProviderCustom, ref); !errors.Is(err, secrets.ErrNotFound) {
		t.Fatalf("deleted key lookup error = %v, want ErrNotFound", err)
	}
	if value, err := s.opts.Vaults.SecretFor(t.Context(), "tenant-b", ext.PurposeProviderCustom, ref); err != nil || value != secret {
		t.Fatalf("other tenant's key changed, lookup error = %v", err)
	}
	var tokenID, role, action, target, decision string
	if err := s.engineDB.QueryRowContext(t.Context(), `
		SELECT token_id, role, action, target_redacted, decision FROM admin_audit
		WHERE action = 'DELETE /v1/agents/{agent}/keys/{provider}'`).
		Scan(&tokenID, &role, &action, &target, &decision); err != nil {
		t.Fatal(err)
	}
	if decision != "allow" || target != path+" result=ok status=200" {
		t.Error("DELETE was not audited as a successful removal")
	}
	for _, field := range []string{tokenID, role, action, target, decision} {
		if strings.Contains(field, secret) {
			t.Fatal("audit event contains the deleted secret")
		}
	}
	if rows, err := s.adminAudit.Verify(t.Context()); err != nil || rows != 1 {
		t.Fatalf("audit verification = %d rows, %v, want a single valid event", rows, err)
	}
}

func TestAdminKeys_ClientPUTOmitsVaultReference(t *testing.T) {
	s, studio := setupAdminKeys(t)
	s.opts.Plans = assemble.NewPlanCatalog(ext.PlanSpec{Name: "starter", BillingMode: ext.BillingBYOK})
	s.opts.KeyVerifier = func(context.Context, string, string) error { return nil }
	_, client, err := CreateScopedToken(t.Context(), s.engineDB, "client", RoleClient, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		token  string
		hasRef bool
	}{{studio, true}, {client, false}} {
		w := p8Request(t, s, tc.token, http.MethodPut, adminKeysPath+"gemini", map[string]string{"key": "synthetic-key"})
		wantCode(t, w, http.StatusOK)
		got := jsonBody[map[string]any](t, w)
		if _, hasRef := got["ref"]; hasRef != tc.hasRef || got["provider"] != "gemini" || got["stored"] != true {
			t.Errorf("PUT returned %v, want ref present = %v", got, tc.hasRef)
		}
	}
}
