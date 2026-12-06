package memory

import (
	"bytes"
	"context"
	"os"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type observedEmbedder struct {
	ext.Embedder
	queryCalls int
	queryErr   error
}

func (e *observedEmbedder) Embed(ctx context.Context, id core.Identity, query bool, texts []string) ([][]float32, error) {
	vectors, err := e.Embedder.Embed(ctx, id, query, texts)
	if query {
		e.queryCalls++
		e.queryErr = err
	}
	return vectors, err
}

// TestRetrievalBenchmark uses a dedicated synthetic brain configured with 32
// ASCII B bytes on its key descriptor and the standard EmbeddingGemma 2 model.
func TestRetrievalBenchmark(t *testing.T) {
	socket := os.Getenv("WHOSQU_BENCH_BRAIN")
	if socket == "" {
		t.Skip("set WHOSQU_BENCH_BRAIN to a dedicated benchmark brain socket")
	}
	client, err := brainclient.New(brainclient.Config{Socket: socket, Key: bytes.Repeat([]byte{'B'}, 32)})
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
