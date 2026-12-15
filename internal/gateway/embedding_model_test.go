package gateway

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestGateway_ConfiguredEmbeddingModelIsAllowedOnlyForEmbedding(t *testing.T) {
	var body map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body = requestBody(t, r)
		_, _ = io.WriteString(w, `{"embedding":{"values":[0.5,0.25]}}`)
	}))
	defer server.Close()
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 1_000_000_000},
		ext.PlanSpec{Name: "fixture", DailyAIRequests: 100}, plan.Config{})
	profile, id := identity(t, "sample", "owner", core.ProfileOwner, core.TrustOwner)
	profile.Models = []string{"gemini/gemini-3.5-flash-lite"}
	tenant.Profiles = []core.Profile{profile}
	tenant.Providers = map[string]ProviderSpec{"gemini": {Kind: "gemini", SecretRef: "g", BaseURL: server.URL + "/v1beta"}}
	tenant.Embedding = EmbeddingModel{Model: "gemini/gemini-embedding-001", Dim: 2}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret("sample", "g", "synthetic-key")
	s, err := New(Config{Tenants: map[core.TenantID]TenantConfig{"sample": tenant}, Secrets: resolver, AllowLoopbackEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.Embed(t.Context(), ext.EmbedRequest{Identity: id, Model: "gemini/gemini-embedding-001", Texts: []string{"one"}})
	if err != nil || res.Dim != 2 {
		t.Fatalf("configured model refused: %+v, %v", res, err)
	}
	if body["outputDimensionality"] != float64(2) || body["taskType"] != "RETRIEVAL_DOCUMENT" {
		t.Fatalf("wrong request: %v", body)
	}
	if _, err := s.Embed(t.Context(), ext.EmbedRequest{Identity: id, Model: "gemini/gemini-embedding-2", Texts: []string{"one"}}); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("another embedding model was allowed: %v", err)
	}
	if _, err := s.Generate(t.Context(), ext.ModelRequest{Identity: id, Models: []string{"gemini/gemini-embedding-001"}}); err == nil {
		t.Fatal("the embedding model was allowed for chat")
	}
}
