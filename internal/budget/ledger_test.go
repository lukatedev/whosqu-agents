package budget

import (
	"bytes"
	"context"
	"database/sql"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type ledgerTestStore struct {
	ext.Store
	engine, tenant *sql.DB
}

func (s ledgerTestStore) Engine() *sql.DB { return s.engine }
func (s ledgerTestStore) Tenant(context.Context, core.TenantID) (*sql.DB, func(), error) {
	return s.tenant, func() {}, nil
}

func openLedgerTestDB(t *testing.T, kind migrations.Kind) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "fixture.db"), kind)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func setupLedger(t *testing.T) (*Ledger, ledgerTestStore, core.Identity) {
	t.Helper()
	s := ledgerTestStore{engine: openLedgerTestDB(t, migrations.KindEngine), tenant: openLedgerTestDB(t, migrations.KindAgent)}
	tenant := core.Tenant{ID: "tenant-a", Timezone: "UTC"}
	l, err := New(s, tenant, Config{})
	if err != nil {
		t.Fatal(err)
	}
	profile := core.Profile{ID: "profile-a", TenantID: tenant.ID, Kind: core.ProfileCustomer}
	id, err := core.NewIdentity(tenant.ID, profile, "contact-a", core.TrustCustomer, core.OriginDirect, "chat-a", "turn-a")
	if err != nil {
		t.Fatal(err)
	}
	return l, s, id
}

func TestSweepChargesExpiredOpenReservationsOnce(t *testing.T) {
	l, s, id := setupLedger(t)
	ctx := t.Context()
	reserve := func(amount Amount) *Reservation {
		t.Helper()
		r, err := l.Reserve(ctx, id, "test-model", "chat", "2026-01-01", amount, time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}
	expired := reserve(Amount{Tokens: 12, MicroUSD: 34})
	fresh := reserve(Amount{Tokens: 3, MicroUSD: 5})
	released := reserve(Amount{Tokens: 6, MicroUSD: 8})
	if err := released.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.tenant.ExecContext(ctx, "UPDATE budget_reservations SET expires_at = 1 WHERE id IN (?, ?)", expired.key, released.key); err != nil {
		t.Fatal(err)
	}

	for _, want := range []int{1, 0} {
		if count, err := l.Sweep(ctx); count != want || err != nil {
			t.Fatalf("Sweep = (%d, %v), want (%d, nil)", count, err, want)
		}
	}
	for key, want := range map[string]string{expired.key: "settled", fresh.key: "open", released.key: "released"} {
		var state string
		err := s.tenant.QueryRowContext(ctx, "SELECT state FROM budget_reservations WHERE id = ?", key).Scan(&state)
		if err != nil || state != want {
			t.Errorf("reservation %s state = %q, %v, want %q", key, state, err, want)
		}
	}
	var rows int
	var usage Amount
	err := s.tenant.QueryRowContext(ctx, "SELECT count(*), sum(input_tokens), sum(cost_micro_usd) FROM usage").Scan(&rows, &usage.Tokens, &usage.MicroUSD)
	if err != nil || rows != 1 || usage != expired.estimate {
		t.Fatalf("recorded usage = %+v in %d rows, %v", usage, rows, err)
	}
	var hostCost int64
	err = s.engine.QueryRowContext(ctx, "SELECT sum(cost_micro_usd) FROM host_budget_day").Scan(&hostCost)
	if err != nil || hostCost != expired.estimate.MicroUSD+fresh.estimate.MicroUSD {
		t.Fatalf("host cost = %d, %v", hostCost, err)
	}
}

func TestReleaseLogsFailedHostHoldCorrection(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	l, s, id := setupLedger(t)
	ctx := t.Context()
	r, err := l.Reserve(ctx, id, "test-model", "chat", "2026-01-01", Amount{MicroUSD: 5}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.engine.ExecContext(ctx, "DELETE FROM host_budget_day"); err != nil {
		t.Fatal(err)
	}
	if err := r.Release(ctx); err == nil {
		t.Fatal("expected a failed host correction")
	}
	got := logs.String()
	if !strings.Contains(got, "host hold correction failed") || !strings.Contains(got, r.Key()) ||
		!strings.Contains(got, "host budget hold missing") {
		t.Fatal(got)
	}
}
