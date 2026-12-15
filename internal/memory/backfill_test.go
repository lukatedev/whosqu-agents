package memory

import (
	"context"
	"errors"
	"fmt"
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
