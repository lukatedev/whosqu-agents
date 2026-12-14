package scheduler

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func analystDB(t *testing.T) (*sql.DB, audit.Logger) {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	al, err := audit.New(db, "shop", func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	return db, al
}

func TestSalesAnalyst_HandlerStoresOneReportPerLocalDay(t *testing.T) {
	db, al := analystDB(t)
	bogota, _ := time.LoadLocation("America/Bogota")
	now := time.Date(2026, 12, 15, 4, 30, 0, 0, time.UTC) // 23:30 of Dec 14 in Bogota
	start := time.Date(2026, 12, 14, 0, 0, 0, 0, bogota)
	inWindow := start.Add(2 * time.Hour).UnixMilli()
	before := start.Add(-time.Hour).UnixMilli() // Dec 13 local, 04:59 UTC Dec 14: not in the local day
	for _, q := range []string{
		"INSERT INTO contacts (id, trust, created_at) VALUES ('p1', 'customer', 1)",
		"INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at) VALUES ('c1', 'fake', 'a', 'x', 'public', 'p1', 1, 1)",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	for id, at := range map[string]int64{"m1": inWindow, "m2": before} {
		if _, err := db.Exec("INSERT INTO messages (id, conversation_id, role, parts_json, created_at) VALUES (?, 'c1', 'user', '[]', ?)", id, at); err != nil {
			t.Fatal(err)
		}
	}
	h, err := AnalystHandler(AnalystConfig{DB: db, Tenant: "shop", Policy: config.Analyst{Enabled: true, Time: "23:30"}, Location: bogota, Audit: al, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	job := core.Identity{Tenant: "shop", Principal: "job"}
	for range 3 {
		if err := h(context.Background(), job, Job{}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	var day string
	if err := db.QueryRow("SELECT COUNT(*), MIN(day) FROM sales_reports").Scan(&n, &day); err != nil || n != 1 || day != "2026-12-14" {
		t.Fatalf("reports = %d %q %v", n, day, err)
	}
	var m string
	if err := db.QueryRow("SELECT json_extract(metrics, '$.conversations') FROM sales_reports").Scan(&m); err != nil || m != "1" {
		t.Fatalf("conversations in the local day = %q %v", m, err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM audit_log WHERE stage = 'sales_analyst'").Scan(&n); err != nil || n != 1 {
		t.Fatalf("audit rows = %d %v", n, err)
	}
	// The next day stores a new report.
	now = now.Add(24 * time.Hour)
	if err := h(context.Background(), job, Job{}); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM sales_reports").Scan(&n); err != nil || n != 2 {
		t.Fatalf("reports after next day = %d", n)
	}
}

func TestSalesAnalyst_DisabledHandlerStoresNothing(t *testing.T) {
	db, al := analystDB(t)
	h, err := AnalystHandler(AnalystConfig{DB: db, Tenant: "shop", Audit: al})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: "shop"}, Job{}); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sales_reports").Scan(&n); err != nil || n != 0 {
		t.Fatalf("disabled analyst stored %d reports", n)
	}
}
