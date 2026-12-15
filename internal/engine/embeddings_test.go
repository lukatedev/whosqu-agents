package engine

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/memory"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const embeddingsAgentYAML = `name: Embed Shop
timezone: UTC
plan: development
profiles:
  owner:
    kind: owner
    models: [gemini/gemini-3.5-flash-lite]
    collections: [manual]
`

// embedServer fakes embedContent: texts about delivery share one direction and
// every other text another, with the vector size the request asks for.
func embedServer(t *testing.T, calls *atomic.Int32) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body struct {
			TaskType             *string
			OutputDimensionality int
			Content              struct{ Parts []struct{ Text string } }
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Content.Parts) != 1 {
			t.Errorf("bad embed request: %v", err)
			return
		}
		text := body.Content.Parts[0].Text
		if body.TaskType != nil || (!strings.HasPrefix(text, "title: none | text: ") && !strings.HasPrefix(text, "task: search result | query: ")) {
			t.Errorf("embedding 2 wants the task in the text: taskType=%v text=%q", body.TaskType, text)
		}
		dim := body.OutputDimensionality
		if dim == 0 {
			dim = 3072
		}
		values := make([]float32, dim)
		if strings.Contains(text, "domicilio") || strings.Contains(text, "despacho") {
			values[0] = 1
		} else {
			values[1] = 1
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": map[string]any{"values": values}})
	}))
	t.Cleanup(srv.Close)
	return srv
}

func embeddingsEngine(t *testing.T, url string) (*Engine, core.TenantID) {
	t.Helper()
	home, tid := setupEngineFixture(t, embeddingsAgentYAML, `providers:
  gemini: {kind: gemini, secretref: GEMINI, baseurl: "`+url+`/v1beta"}
embeddings: {kind: hosted, model: gemini/gemini-embedding-2, dim: 768}
`)
	secrets := extfake.NewTenantSecretResolver()
	secrets.SetTenantSecret(tid, "GEMINI", "synthetic-key")
	e, err := New(t.Context(), Options{Home: home, Offline: true, Secrets: secrets, AllowLoopbackProviders: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	return e, tid
}

func TestEmbeddings_HostedGeminiIndexesMemoriesWithoutListingTheModel(t *testing.T) {
	var calls atomic.Int32
	e, tid := embeddingsEngine(t, embedServer(t, &calls).URL)
	rt, release, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := rt.db.ExecContext(t.Context(), `INSERT INTO memories
		(id, owner_profile, title, content, provenance, valid_from, created_at, updated_at)
		VALUES ('m1', 'owner', 'Reparto', 'El despacho sale los martes', 'owner', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if n, err := e.BackfillEmbeddings(t.Context(), tid); err != nil || n != 1 {
		t.Fatalf("backfill = %d, %v", n, err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM vectors WHERE model = 'gemini/gemini-embedding-2' AND dim = 768"); n != 1 {
		t.Fatalf("stored vectors = %d", n)
	}
	id, err := core.NewIdentity(tid, rt.tCfg.Profiles["owner"].Profile, "boss", core.TrustOwner, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// No shared word: only the vectors can find it.
	hits, err := rt.memory.Search(t.Context(), id, memory.Query{Text: "domicilio"})
	if err != nil || len(hits) != 1 || hits[0].ID != "m1" {
		t.Fatalf("semantic search = %+v, %v", hits, err)
	}
	// Nothing is missing any more: only the probe is paid again.
	before := calls.Load()
	if n, err := e.BackfillEmbeddings(t.Context(), tid); err != nil || n != 0 || calls.Load() != before+1 {
		t.Fatalf("second backfill = %d, %v, calls %d", n, err, calls.Load()-before)
	}
}

func TestEmbeddings_BackfillReportsAModelThatDoesNotAnswer(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	e, tid := embeddingsEngine(t, srv.URL)
	if _, err := e.BackfillEmbeddings(t.Context(), tid); err == nil {
		t.Fatal("a failing embedding model was accepted")
	} else if errors.Is(err, ErrBackfillIncomplete) {
		t.Fatal("a model that never answered counts as working")
	}
}

func TestEmbeddings_ConfigIsValidated(t *testing.T) {
	for _, bad := range []EmbeddingsSpec{
		{Kind: "other", Model: "a/b", Dim: 3}, {Model: "a/b"}, {Model: "a/b", Dim: -1}, {Kind: "hosted", Model: "plain", Dim: 3},
	} {
		if bad.Validate() == nil {
			t.Errorf("%+v accepted", bad)
		}
	}
	if err := (EmbeddingsSpec{Kind: "local", Model: "embeddinggemma-2", Dim: 768}).Validate(); err != nil {
		t.Error(err)
	}
	// A block converted without a size must not stop the agent from loading.
	if _, err := ParseRuntime([]byte("embeddings: {kind: hosted, model: a/b}")); err != nil {
		t.Error(err)
	}
}

func TestEmbeddings_DefaultAppliesToAgentsWithoutTheirOwn(t *testing.T) {
	t.Setenv(DefaultEmbeddingsEnv, "gemini/gemini-embedding-2:768")
	var calls atomic.Int32
	home, tid := setupEngineFixture(t, embeddingsAgentYAML, `providers:
  gemini: {kind: gemini, secretref: GEMINI, baseurl: "`+embedServer(t, &calls).URL+`/v1beta"}
`)
	secrets := extfake.NewTenantSecretResolver()
	secrets.SetTenantSecret(tid, "GEMINI", "synthetic-key")
	e, err := New(t.Context(), Options{Home: home, Offline: true, Secrets: secrets, AllowLoopbackProviders: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	if _, err := e.BackfillEmbeddings(t.Context(), tid); err != nil {
		t.Fatal(err)
	}
	if err := e.Reload(t.Context(), tid); err != nil {
		t.Fatal(err)
	}
	rt, release, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if rt.embedder == nil || rt.embedder.Model() != "gemini/gemini-embedding-2" {
		t.Fatal("the default was lost on reload")
	}
	id, err := core.NewIdentity(tid, rt.tCfg.Profiles["owner"].Profile, "boss", core.TrustOwner, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if rt.rag == nil {
		profiles := map[core.ProfileID]core.Profile{"owner": rt.tCfg.Profiles["owner"].Profile}
		// Search never calls the brain, which this engine runs without.
		rt.rag, err = rag.New(rag.Config{DB: rt.db, Tenant: tid, Dir: t.TempDir(), Profiles: profiles, Brain: &brainclient.UnixClient{}, Embedder: rt.embedder})
		if err != nil {
			t.Fatal(err)
		}
	}
	before := calls.Load()
	if _, err := (&runtimeContextSource{rt: rt}).Retrieve(t.Context(), id, "domicilio"); err != nil || calls.Load() != before+1 {
		t.Fatalf("one turn embedded its message %d times, %v", calls.Load()-before, err)
	}
}

func TestEmbeddings_DefaultIsOptionalAndValidated(t *testing.T) {
	own := EmbeddingsSpec{Kind: "local", Model: "embeddinggemma-2", Dim: 768}
	if got, err := DefaultEmbeddings(); err != nil || got != (EmbeddingsSpec{}) || own.Or(got) != own || (EmbeddingsSpec{}).Or(got) != got {
		t.Fatalf("unset default = %+v, %v", got, err)
	}
	for _, bad := range []string{"gemini/gemini-embedding-2", "gemini/gemini-embedding-2:0", "gemini/gemini-embedding-2:x", ":768"} {
		t.Setenv(DefaultEmbeddingsEnv, bad)
		if _, err := DefaultEmbeddings(); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	t.Setenv(DefaultEmbeddingsEnv, "gemini/gemini-embedding-2:768")
	def, err := DefaultEmbeddings()
	if err != nil || def != (EmbeddingsSpec{Kind: "hosted", Model: "gemini/gemini-embedding-2", Dim: 768}) {
		t.Fatalf("default = %+v, %v", def, err)
	}
	incomplete := EmbeddingsSpec{Kind: "local", Model: "embeddinggemma-2"}
	if own.Or(def) != own || incomplete.Or(def) != incomplete || (EmbeddingsSpec{}).Or(def) != def {
		t.Fatal("the default must only replace a missing block")
	}
}

func TestEmbeddings_BackfillReportsAProviderLimitAsIncomplete(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) > 1 {
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		values := make([]float32, 768)
		values[0] = 1
		_ = json.NewEncoder(w).Encode(map[string]any{"embedding": map[string]any{"values": values}})
	}))
	defer srv.Close()
	e, tid := embeddingsEngine(t, srv.URL)
	rt, release, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := rt.db.ExecContext(t.Context(), `INSERT INTO memories
		(id, owner_profile, title, content, provenance, valid_from, created_at, updated_at)
		VALUES ('m1', 'owner', 'Reparto', 'El despacho sale los martes', 'owner', 1, 1, 1)`); err != nil {
		t.Fatal(err)
	}
	if _, err := e.BackfillEmbeddings(t.Context(), tid); !errors.Is(err, ErrBackfillIncomplete) {
		t.Fatalf("limited backfill = %v", err)
	}
}
