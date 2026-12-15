package rag

import (
	"context"
	"errors"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type fixedEmbedder struct {
	err     error
	queries *int
}

func (fixedEmbedder) Model() string { return "fixture/embedding" }
func (fixedEmbedder) Dim() int      { return 2 }
func (e fixedEmbedder) Embed(_ context.Context, _ core.Identity, query bool, texts []string) ([][]float32, error) {
	if query && e.queries != nil {
		*e.queries++
	}
	out := make([][]float32, len(texts))
	for i := range out {
		out[i] = []float32{1, 0}
	}
	return out, e.err
}

func TestRAGBackfill_EmbedsDocumentsAddedBeforeTheModel(t *testing.T) {
	const tenant core.TenantID = "synthetic"
	root := t.TempDir()
	db, err := store.Open(t.Context(), root+"/agent.db", migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	profiles := map[core.ProfileID]core.Profile{
		"owner":  {ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Collections: []string{"manual"}},
		"public": {ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Collections: []string{"manual"}},
	}
	open := func(e *fixedEmbedder) *DB {
		cfg := Config{DB: db, Tenant: tenant, Profiles: profiles, Brain: &testBrain{}, Dir: root}
		if e != nil {
			cfg.Embedder = *e
		}
		r, err := New(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := r.SyncACL(t.Context()); err != nil {
			t.Fatal(err)
		}
		return r
	}
	id := func(p core.ProfileID, trust core.Trust) core.Identity {
		id, err := core.NewIdentity(tenant, profiles[p], "someone", trust, core.OriginDirect, "", "")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner := id("owner", core.TrustOwner)
	if n, err := open(nil).Backfill(t.Context(), owner, -1); n != 0 || err != nil {
		t.Fatalf("no embedder: %d, %v", n, err)
	}
	for _, stmt := range []string{
		`INSERT INTO kb_documents (id, collection_id, title, path, mime, sha256, status, provenance, created_at, updated_at)
			SELECT 'd1', id, 'Manual', 'm.md', 'text/markdown', 'x', 'ready', 'owner', 1, 1 FROM kb_collections WHERE name = 'manual'`,
		`INSERT INTO kb_chunks (id, document_id, ordinal, text) VALUES ('c1', 'd1', 0, 'El despacho sale los martes'), ('c2', 'd1', 1, 'Sin cambios')`,
	} {
		if _, err := db.ExecContext(t.Context(), stmt); err != nil {
			t.Fatal(err)
		}
	}
	r := open(&fixedEmbedder{})
	if hits, err := r.Search(t.Context(), owner, "domicilio", 5); err != nil || len(hits) != 0 {
		t.Fatalf("found without a vector: %+v, %v", hits, err)
	}
	if _, err := r.Backfill(t.Context(), id("public", core.TrustCustomer), -1); !errors.Is(err, ErrForbidden) {
		t.Fatalf("a customer ran the backfill: %v", err)
	}
	if _, err := open(&fixedEmbedder{err: errors.New("down")}).Backfill(t.Context(), owner, -1); err == nil {
		t.Fatal("embedding failure hidden")
	}
	if n, err := r.Backfill(t.Context(), owner, 1); n != 1 || err != nil {
		t.Fatalf("limited backfill = %d, %v", n, err)
	}
	if hits, err := r.Search(t.Context(), owner, "domicilio", 5); err != nil || len(hits) != 1 || hits[0].ChunkID != "c1" {
		t.Fatalf("search after backfill = %+v, %v", hits, err)
	}
	if n, err := r.Backfill(t.Context(), owner, -1); n != 1 || err != nil {
		t.Fatalf("backfill of the rest = %d, %v", n, err)
	}
	if n, err := r.Backfill(t.Context(), owner, -1); n != 0 || err != nil {
		t.Fatalf("last backfill = %d, %v", n, err)
	}
	// Keywords come first: the query is embedded only when they fail.
	queries := 0
	r = open(&fixedEmbedder{queries: &queries})
	if hits, err := r.Search(t.Context(), owner, "despacho sale martes", 5); err != nil || len(hits) != 1 || hits[0].ChunkID != "c1" || queries != 0 {
		t.Fatalf("keyword search = %+v, %v, %d query embeddings", hits, err, queries)
	}
	if hits, err := r.Search(t.Context(), owner, "domicilio sale viernes", 5); err != nil || len(hits) != 2 || queries != 1 {
		t.Fatalf("semantic search = %+v, %v, %d query embeddings", hits, err, queries)
	}
}
