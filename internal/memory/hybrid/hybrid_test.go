package hybrid

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	_ "modernc.org/sqlite"
)

func hybridDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+filepath.Join(t.TempDir(), "agent.db")+
		"?_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)&_txlock=immediate")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	files, err := migrations.AgentFiles()
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range files {
		if _, err := db.Exec(file.SQL); err != nil {
			t.Fatal(err)
		}
	}
	return db
}

// note inserts a memory of a profile and stores a vector with cosine similarity
// sim to the unit vector (1, 0, 0) for model.
func note(t *testing.T, db *sql.DB, id, profile, text, model string, sim float64) {
	t.Helper()
	ctx := t.Context()
	if _, err := db.ExecContext(ctx, `INSERT INTO memories (id, scope, owner_profile, title, content, provenance, valid_from, created_at, updated_at)
		VALUES (?, 'private', ?, '', ?, 'owner', 1, 1, 1)`, id, profile, text); err != nil {
		t.Fatal(err)
	}
	if model == "" {
		return
	}
	v := []float32{float32(sim), float32(math.Sqrt(1 - sim*sim)), 0}
	if err := Put(ctx, db, "memory", id, model, v, "SELECT 1 FROM memories WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
}

func source(profile string) Source {
	return Source{Kind: "memory", FTS: "memories_fts", From: "memories t", Where: "t.owner_profile = ?", Args: []any{profile}}
}

func ids(hits []Hit) string {
	var out []string
	for _, h := range hits {
		out = append(out, h.ID)
	}
	return strings.Join(out, ",")
}

func TestHybridSearch_VisibilityFiltersBeforeRanking(t *testing.T) {
	db := hybridDB(t)
	// The foreign row is the closest vector and the best keyword match.
	note(t, db, "foreign", "beta", "secret lighthouse code", "m", 1)
	note(t, db, "mine", "alpha", "ordinary harbour note", "m", 0.9)
	hits, err := Search(t.Context(), db, source("alpha"), Query{Text: "secret lighthouse code", Model: "m", Vector: []float32{1, 0, 0}, Limit: 5})
	if err != nil || ids(hits) != "mine" {
		t.Fatalf("hits = %v, err = %v; want only the caller's row", ids(hits), err)
	}
	hits, err = Search(t.Context(), db, source("beta"), Query{Text: "secret lighthouse code", Model: "m", Vector: []float32{1, 0, 0}, Limit: 5})
	if err != nil || ids(hits) != "foreign" {
		t.Fatalf("beta hits = %v, err = %v", ids(hits), err)
	}
}

func TestHybridSearch_ModelAndDimensionNeverMix(t *testing.T) {
	db := hybridDB(t)
	note(t, db, "a", "alpha", "ordinary harbour note", "model-a", 0.95)
	search := func(model string, vector []float32) string {
		hits, err := Search(t.Context(), db, source("alpha"), Query{Text: "zzz", Model: model, Vector: vector, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return ids(hits)
	}
	if got := search("model-a", []float32{1, 0, 0}); got != "a" {
		t.Fatalf("same model and dimension = %q", got)
	}
	if got := search("model-b", []float32{1, 0, 0}); got != "" {
		t.Fatalf("other model matched vectors of model-a: %q", got)
	}
	if got := search("model-a", []float32{1, 0, 0, 0}); got != "" {
		t.Fatalf("other dimension matched: %q", got)
	}
}

func TestHybridSearch_ThresholdAndKeywordMargin(t *testing.T) {
	db := hybridDB(t)
	note(t, db, "near", "alpha", "red lantern", "m", 0.47) // below 0.50, inside the 0.05 margin
	note(t, db, "far", "alpha", "blue lantern", "m", 0.40) // below the margin
	search := func(text string) string {
		hits, err := Search(t.Context(), db, source("alpha"), Query{Text: text, Model: "m", Vector: []float32{1, 0, 0}, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return ids(hits)
	}
	if got := search("red lantern"); got != "near" {
		t.Fatalf("all terms and sim within the margin = %q, want near", got)
	}
	if got := search("blue lantern"); got != "" {
		t.Fatalf("sim below threshold minus margin = %q, want nothing", got)
	}
	// Only some terms match: the margin does not apply and 0.47 is below the threshold.
	if got := search("red submarine"); got != "" {
		t.Fatalf("partial keyword match under the threshold = %q, want nothing", got)
	}
}

func TestHybridSearch_WithoutVectorEveryTermMustMatch(t *testing.T) {
	db := hybridDB(t)
	note(t, db, "lantern", "alpha", "red lantern", "", 0)
	note(t, db, "boat", "alpha", "red boat", "", 0)
	search := func(text string) string {
		hits, err := Search(t.Context(), db, source("alpha"), Query{Text: text, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		return ids(hits)
	}
	if got := search("red lantern"); got != "lantern" {
		t.Fatalf("nil vector, all terms = %q", got)
	}
	if got := search("red submarine"); got != "" {
		t.Fatalf("nil vector, partial match = %q, want nothing", got)
	}
}

type testEmbedder struct {
	dim    int
	vector []float32
	err    error
	block  bool
}

func (e testEmbedder) Model() string { return "test-model" }
func (e testEmbedder) Dim() int      { return e.dim }
func (e testEmbedder) Embed(ctx context.Context, _ core.Identity, _ bool, _ []string) ([][]float32, error) {
	if e.block {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return [][]float32{e.vector}, e.err
}

func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	lastWarn.Store(0)
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &buf
}

func TestQueryVector_FallbackIsLoggedOncePerInterval(t *testing.T) {
	buf := captureLog(t)
	e := testEmbedder{dim: 3, err: errors.New("brain: HTTP 503: embedding server failed")}
	for range 3 {
		if v := QueryVector(t.Context(), e, core.Identity{}, "question"); v != nil {
			t.Fatalf("vector = %v after an embedding error", v)
		}
	}
	if n := strings.Count(buf.String(), "query embedding failed"); n != 1 {
		t.Fatalf("warnings = %d, want 1 (rate limited):\n%s", n, buf.String())
	}
	if !strings.Contains(buf.String(), "HTTP 503") || strings.Contains(buf.String(), "question") {
		t.Fatalf("warning must carry the error and never the query text:\n%s", buf.String())
	}
}

func TestQueryVector_WrongDimensionIsLoggedAndFallsBack(t *testing.T) {
	buf := captureLog(t)
	e := testEmbedder{dim: 3, vector: []float32{1, 0}}
	if v := QueryVector(t.Context(), e, core.Identity{}, "question"); v != nil {
		t.Fatalf("vector = %v for a wrong dimension", v)
	}
	if !strings.Contains(buf.String(), "invalid query vector") {
		t.Fatalf("no warning for a wrong dimension:\n%s", buf.String())
	}
	if v := QueryVector(t.Context(), testEmbedder{dim: 3, vector: []float32{0, 1, 0}}, core.Identity{}, "question"); len(v) != 3 {
		t.Fatalf("valid vector = %v", v)
	}
}

func TestQueryVector_TimesOut(t *testing.T) {
	captureLog(t)
	previous := queryTimeout
	queryTimeout = 50 * time.Millisecond
	t.Cleanup(func() { queryTimeout = previous })
	start := time.Now()
	if v := QueryVector(t.Context(), testEmbedder{dim: 3, block: true}, core.Identity{}, "question"); v != nil {
		t.Fatalf("vector = %v", v)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("QueryVector blocked for %v", elapsed)
	}
}
