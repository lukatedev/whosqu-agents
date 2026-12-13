package payments

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

// A cursor that ends because of an error (cancelled context, closed database)
// must surface it instead of reading as "no candidate".
func TestPAY08_CandidateScanSurfacesRowsError(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`INSERT INTO payment_confirmations (id, sender, trusted, received_at, amount_minor, currency, raw_subject_hash, created_at)
		VALUES ('pcf_1', 's@x.test', 1, 1, 100, 'COP', 'h', 1)`); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	rows, err := db.QueryContext(ctx, "SELECT id, reference, received_at FROM payment_confirmations")
	if err != nil {
		t.Fatal(err)
	}
	cancel()
	time.Sleep(200 * time.Millisecond) // database/sql closes the cursor asynchronously
	hit, err := firstAgreeing(rows, func(string, string, int64) bool { return true })
	if err == nil {
		t.Fatalf("the cursor error was swallowed: hit=%q", hit)
	}
}
