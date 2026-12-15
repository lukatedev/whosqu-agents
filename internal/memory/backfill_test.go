package memory

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// limitedEmbedder fails after a number of calls, like a provider rate limit.
type limitedEmbedder struct {
	conceptEmbedder
	left int
}

func (e *limitedEmbedder) Embed(ctx context.Context, id core.Identity, query bool, texts []string) ([][]float32, error) {
	if e.left == 0 {
		return nil, errors.New("rate limited")
	}
	e.left--
	return e.conceptEmbedder.Embed(ctx, id, query, texts)
}

func TestMemoryBackfill_KeepsProgressWhenTheProviderStops(t *testing.T) {
	s, db := memoryFixture(t, nil)
	owner := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	for i := range 40 {
		execSQL(t, db, fmt.Sprintf(`INSERT INTO memories (id, scope, owner_profile, title, content, provenance, valid_from, created_at, updated_at)
			VALUES ('m%d', 'private', 'alpha', 'Note', 'a kettle %d', 'owner', 1, 1, 1)`, i, i))
	}
	e := &limitedEmbedder{conceptEmbedder{model: "limited", axes: testAxes}, 1}
	s.cfg.Embedder = e
	if n, err := s.Backfill(t.Context(), owner); n != 32 || err == nil || countVectors(t, db, "limited") != 32 {
		t.Fatalf("interrupted backfill = %d, %v, stored %d", n, err, countVectors(t, db, "limited"))
	}
	e.left = 1
	if n, err := s.Backfill(t.Context(), owner); n != 8 || err != nil || countVectors(t, db, "limited") != 40 {
		t.Fatalf("resumed backfill = %d, %v", n, err)
	}
}

func TestMemorySearch_EmbedsTheQueryOnlyWhenKeywordsFail(t *testing.T) {
	s, _ := memoryFixture(t, nil)
	alpha := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	beta := identity(t, s, "beta", "owner-b", core.TrustOwner, "")
	e := &observedEmbedder{Embedder: conceptEmbedder{model: "observed", axes: testAxes}}
	s.cfg.Embedder = e
	add(t, s, alpha, "Kitchen", "the red kettle is in the cupboard")
	add(t, s, alpha, "Visit", "where is this for you")
	for _, tc := range []struct {
		name, text string
		id         core.Identity
		calls      int
		found      bool
	}{
		{"every term matches", "red kettle cupboard", alpha, 0, true},
		{"only the meaning matches", "red teapot cupboard", alpha, 1, true},
		{"two terms are too weak", "red kettle", alpha, 1, true},
		{"common words do not count", "where is this for you", alpha, 1, true},
		{"a note of another profile does not count", "red kettle cupboard", beta, 1, false},
	} {
		e.queryCalls = 0
		hits, err := s.Search(t.Context(), tc.id, Query{Text: tc.text})
		if err != nil || e.queryCalls != tc.calls || (len(hits) == 1) != tc.found {
			t.Errorf("%s: %d query embeddings, hits %+v, %v", tc.name, e.queryCalls, hits, err)
		}
	}
}

func TestMemorySearch_ANoteWithBothWordsDoesNotHideTheOneThatAnswers(t *testing.T) {
	s, _ := memoryFixture(t, nil)
	id := identity(t, s, "alpha", "owner-a", core.TrustOwner, "")
	s.cfg.Embedder = conceptEmbedder{model: "concepts", axes: testAxes}
	add(t, s, id, "Suppliers", "the kettle supplier has no Sunday hours")
	add(t, s, id, "Holidays", "the teapot workshop opens from nine to five")
	hits, err := s.Search(t.Context(), id, Query{Text: "kettle hours"})
	if err != nil || !slices.ContainsFunc(hits, func(h Item) bool { return h.Title == "Holidays" }) {
		t.Fatalf("the note that answers was hidden: %+v, %v", hits, err)
	}
}
