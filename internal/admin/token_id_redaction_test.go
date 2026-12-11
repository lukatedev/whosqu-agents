package admin

import (
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

// Static token ids are written to audit rows; the redactor must never mask them.
func TestAdminToken_IDSurvivesAuditRedaction(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	for i := 0; i < 5000; i++ {
		rec, _, err := CreateToken(t.Context(), db, "t", RoleStudio)
		if err != nil {
			t.Fatal(err)
		}
		if got := audit.Redact(rec.ID); got != rec.ID {
			t.Fatalf("audit redaction changed token id %q -> %q", rec.ID, got)
		}
	}
}
