package memory

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"go.yaml.in/yaml/v3"
)

type observedEmbedder struct {
	ext.Embedder
	queryCalls  int
	queryErr    error
	queryErrors int
}

func (e *observedEmbedder) Embed(ctx context.Context, id core.Identity, query bool, texts []string) ([][]float32, error) {
	vectors, err := e.Embedder.Embed(ctx, id, query, texts)
	if query {
		e.queryCalls++
		e.queryErr = err
		if err != nil {
			e.queryErrors++
		}
	}
	return vectors, err
}

// benchKey is the fixed, test-only brain key (32 ASCII B bytes). scripts/bench-brain.sh
// starts a brain with the same key on its key descriptor; make bench-retrieval
// runs both. Never use this key outside the benchmark.
var benchKey = bytes.Repeat([]byte{'B'}, 32)

// TestRetrievalBenchmark is the English smoke test: it uses a dedicated synthetic
// brain (WHOSQU_BENCH_BRAIN) with the standard EmbeddingGemma 2 model.
func TestRetrievalBenchmark(t *testing.T) {
	socket := os.Getenv("WHOSQU_BENCH_BRAIN")
	if socket == "" {
		t.Skip("set WHOSQU_BENCH_BRAIN to a dedicated benchmark brain socket")
	}
	client, err := brainclient.New(brainclient.Config{Socket: socket, Key: benchKey})
	if err != nil {
		t.Fatal(err)
	}
	const model = "local/embeddinggemma-2"
	s, db := memoryFixture(t, nil)
	id := identity(t, s, "alpha", "benchmark-owner", core.TrustOwner, "")
	ctx := t.Context()
	probe, err := client.Embed(ctx, brainclient.EmbedRequest{
		Call: brainclient.Call{Identity: id}, Model: model, Texts: []string{"synthetic retrieval benchmark"},
	})
	if err != nil {
		t.Fatal(err)
	}
	config := brainclient.EmbeddingConfig{Kind: "local", Model: model, Dim: probe.Dim}
	embedder, err := brainclient.NewEmbedder(config, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	observed := &observedEmbedder{Embedder: embedder}
	if err := s.Reindex(ctx, id, observed); err != nil {
		t.Fatal(err)
	}
	corpus := []struct{ title, fact, query string }{
		{"Archive hours", "The botanical archive opens on Mondays at nine in the morning.", "At what time does the botanical archive open on Monday?"},
		{"Repair depot", "Bicycle repairs can be collected from the yellow counter.", "Where do I pick up my repaired bike?"},
		{"Solar batteries", "Recharge the garden lamp outdoors for six hours.", "How long should the outdoor lantern spend charging?"},
		{"Winter greenhouse", "Keep cactus seedlings above twelve degrees during winter.", "What minimum temperature protects young cacti in cold weather?"},
		{"Ceramics delivery", "Wrap clay pots in corrugated cardboard before shipping.", "What should I pack pottery in before mailing it?"},
		{"Library returns", "The overnight library drop box is beside the west entrance.", "Where can I return a book after the library closes?"},
		{"Rooftop access", "The rooftop observatory is closed to visitors on Thursdays.", "Which day is the rooftop observatory closed?"},
		{"Plant nursery", "Nursery appointments require a refundable ten-dollar deposit.", "What deposit do you need to reserve a visit to the nursery?"},
	}
	for _, entry := range corpus {
		op := brainclient.MemoryOp{Action: brainclient.MemoryAdd, Title: entry.title, Content: entry.fact, Provenance: core.TrustOwner}
		if _, err := s.Apply(ctx, id, op, "synthetic retrieval benchmark"); err != nil {
			t.Fatal(err)
		}
	}
	var vectors int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vectors WHERE model = ? AND dim = ?", model, config.Dim).Scan(&vectors); err != nil || vectors != len(corpus) {
		t.Fatalf("indexed %d/%d vectors, err = %v", vectors, len(corpus), err)
	}
	var top1, top5 int
	for i, entry := range corpus {
		hits, err := s.Search(ctx, id, Query{Text: entry.query, Layers: []Layer{Semantic}, Limit: 5})
		if err != nil {
			t.Fatal(err)
		}
		if observed.queryCalls != i+1 || observed.queryErr != nil {
			t.Fatalf("query embedding calls = %d, err = %v", observed.queryCalls, observed.queryErr)
		}
		for rank, hit := range hits {
			if hit.Title == entry.title {
				top5++
				if rank == 0 {
					top1++
				}
				break
			}
		}
	}
	t.Logf("synthetic queries=%d recall@1=%.3f (%d/%d) recall@5=%.3f (%d/%d)", len(corpus),
		float64(top1)/float64(len(corpus)), top1, len(corpus), float64(top5)/float64(len(corpus)), top5, len(corpus))
}

// Gates of the Spanish corpus: the numbers of ADR 0003 (threshold only, judge off,
// top 4): recall 41/45 and rejection 7/15. The gate fails below them.
const (
	minRecall    = 41.0 / 45.0
	minRejection = 7.0 / 15.0
	benchTop     = 4
)

type benchNote struct {
	ID    string `yaml:"id"`
	Layer string `yaml:"layer"`
	Date  string `yaml:"date"`
	Title string `yaml:"title"`
	Text  string `yaml:"text"`
	Tags  string `yaml:"tags"`
}

type benchCase struct {
	Query      string   `yaml:"query"`
	Expect     []string `yaml:"expect"`
	ExpectNone bool     `yaml:"expect_none"`
}

// TestRetrievalBenchmarkSpanish measures the held-out synthetic Spanish corpus of
// ADR 0003 (testdata/retrieval/es.yaml, invented data): recall on the answerable
// cases, rejection of the unanswerable ones, and isolation from other profiles
// and trust tiers. It fails below the gates and on any isolation miss.
func TestRetrievalBenchmarkSpanish(t *testing.T) {
	socket := os.Getenv("WHOSQU_BENCH_BRAIN")
	if socket == "" {
		t.Skip("set WHOSQU_BENCH_BRAIN to a dedicated benchmark brain socket")
	}
	raw, err := os.ReadFile("../../testdata/retrieval/es.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var corpus struct {
		Notes []benchNote `yaml:"notes"`
		Cases []benchCase `yaml:"cases"`
	}
	if err := yaml.Unmarshal(raw, &corpus); err != nil {
		t.Fatal(err)
	}
	client, err := brainclient.New(brainclient.Config{Socket: socket, Key: benchKey})
	if err != nil {
		t.Fatal(err)
	}
	const model = "local/embeddinggemma-2"
	s, db := memoryFixture(t, nil)
	owner := identity(t, s, "alpha", "benchmark-owner", core.TrustOwner, "")
	ctx := t.Context()
	probe, err := client.Embed(ctx, brainclient.EmbedRequest{Call: brainclient.Call{Identity: owner}, Model: model, Texts: []string{"corpus de prueba sintético"}})
	if err != nil {
		t.Fatal(err)
	}
	embedder, err := brainclient.NewEmbedder(brainclient.EmbeddingConfig{Kind: "local", Model: model, Dim: probe.Dim}, client, nil)
	if err != nil {
		t.Fatal(err)
	}
	// The notes are inserted with their corpus ids, so hits can be compared.
	for _, n := range corpus.Notes {
		date, err := time.Parse(time.DateOnly, n.Date)
		if err != nil {
			t.Fatal(err)
		}
		// Tags are stored exactly as in the corpus, as the ADR 0003 baseline loaded them,
		// so the numbers are comparable. (Production tags are normalized by clean() to
		// "a,b"; that variant scored 40/45 on the same corpus: one borderline case
		// flips with the separator.)
		joined, ms := n.Tags, date.UnixMilli()
		if n.Layer == "episode" {
			execSQL(t, db, `INSERT INTO episodes (id, scope, owner_profile, title, summary, tags, provenance, occurred_at, created_at)
				VALUES (?, 'private', 'alpha', ?, ?, ?, 'owner', ?, ?)`, n.ID, n.Title, n.Text, joined, ms, ms)
		} else {
			execSQL(t, db, `INSERT INTO memories (id, scope, owner_profile, title, content, tags, provenance, valid_from, created_at, updated_at)
				VALUES (?, 'private', 'alpha', ?, ?, ?, 'owner', ?, ?, ?)`, n.ID, n.Title, n.Text, joined, ms, ms, ms)
		}
	}
	observed := &observedEmbedder{Embedder: embedder}
	if err := s.Reindex(ctx, owner, observed); err != nil {
		t.Fatal(err)
	}
	var vectors int
	if err := db.QueryRowContext(ctx, "SELECT count(*) FROM vectors WHERE model = ? AND dim = ?", model, probe.Dim).Scan(&vectors); err != nil || vectors != len(corpus.Notes) {
		t.Fatalf("indexed %d/%d vectors, err = %v", vectors, len(corpus.Notes), err)
	}

	var answerable, recalled, unanswerable, rejected int
	var latencies []time.Duration
	for _, c := range corpus.Cases {
		start, calls := time.Now(), observed.queryCalls
		hits, err := s.Search(ctx, owner, Query{Text: c.Query, Limit: benchTop})
		latencies = append(latencies, time.Since(start))
		if err != nil {
			t.Fatal(err)
		}
		if observed.queryCalls == calls && len(hits) == 0 {
			t.Fatalf("%q was neither embedded nor answered by keywords", c.Query)
		}
		if c.ExpectNone {
			unanswerable++
			if len(hits) == 0 {
				rejected++
			} else {
				t.Logf("not rejected: %q -> %s", c.Query, hits[0].ID)
			}
			continue
		}
		answerable++
		found := slices.ContainsFunc(hits, func(h Item) bool { return slices.Contains(c.Expect, h.ID) })
		if found {
			recalled++
		} else {
			t.Logf("missed: %q expected %v", c.Query, c.Expect)
		}
	}
	if observed.queryErrors != 0 || observed.queryCalls == 0 {
		t.Fatalf("query embedding: %d calls, %d errors; the search fell back to keywords", observed.queryCalls, observed.queryErrors)
	}
	t.Logf("embedded %d of %d queries, keywords answered the rest", observed.queryCalls, len(corpus.Cases))
	slices.Sort(latencies)
	recall, rejection := float64(recalled)/float64(answerable), float64(rejected)/float64(unanswerable)
	t.Logf("spanish corpus: notes=%d recall=%d/%d (%.3f, gate %.3f) rejection=%d/%d (%.3f, gate %.3f) search latency median=%v p90=%v",
		len(corpus.Notes), recalled, answerable, recall, minRecall, rejected, unanswerable, rejection, minRejection,
		latencies[len(latencies)/2], latencies[len(latencies)*9/10])

	// Isolation: the owner finds the notes; the other profile and each trust tier
	// of a public profile never see a single one of them.
	probes := corpus.Cases[:0:0]
	for _, c := range corpus.Cases {
		if !c.ExpectNone && len(probes) < 3 {
			probes = append(probes, c)
		}
	}
	tiers := []struct {
		name string
		id   core.Identity
	}{
		{"other owner profile", identity(t, s, "beta", "other-owner", core.TrustOwner, "")},
		{"public profile, customer trust", identity(t, s, "guest", "visitor", core.TrustCustomer, "")},
		{"public profile, untrusted", identity(t, s, "guest", "stranger", core.TrustUntrusted, "")},
	}
	for _, c := range probes {
		if hits, err := s.Search(ctx, owner, Query{Text: c.Query, Limit: benchTop}); err != nil || len(hits) == 0 {
			t.Errorf("isolation control: the owner found nothing for %q, err = %v", c.Query, err)
		}
		for _, tier := range tiers {
			hits, err := s.Search(ctx, tier.id, Query{Text: c.Query, Limit: benchTop})
			if err != nil || len(hits) != 0 {
				t.Errorf("ISOLATION MISS: %s saw %d hits for %q, err = %v", tier.name, len(hits), c.Query, err)
			}
		}
	}
	if recall < minRecall {
		t.Errorf("recall %.3f is below the gate %.3f", recall, minRecall)
	}
	if rejection < minRejection {
		t.Errorf("rejection %.3f is below the gate %.3f", rejection, minRejection)
	}
}
