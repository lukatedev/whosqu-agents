package audit

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func openDB(t *testing.T, kind migrations.Kind) *sql.DB {
	t.Helper()
	db, err := store.Open(context.Background(), filepath.Join(t.TempDir(), string(kind)+".db"), kind)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func identity(tenant core.TenantID, principal core.PrincipalID) core.Identity {
	return core.Identity{Tenant: tenant, Profile: "p", Principal: principal, Turn: "t1"}
}

func literal(secret string) func(string) string {
	return func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") }
}

// Security Test #27.
func TestAudit_MandatoryRedactorAndAdminTargetRedacted(t *testing.T) {
	ctx := context.Background()
	agentDB := openDB(t, migrations.KindAgent)
	engineDB := openDB(t, migrations.KindEngine)

	if l, err := New(agentDB, "a", nil); !errors.Is(err, ErrNoRedactor) || l != nil {
		t.Fatalf("New(nil redactor) = %v, %v; want ErrNoRedactor", l, err)
	}
	if l, err := NewAdmin(engineDB, nil); !errors.Is(err, ErrNoRedactor) || l != nil {
		t.Fatalf("NewAdmin(nil redactor) = %v, %v; want ErrNoRedactor", l, err)
	}

	const secret = "correct-horse-battery-staple"
	const phone = "+573001234567"
	admin, err := NewAdmin(engineDB, literal(secret))
	if err != nil {
		t.Fatal(err)
	}
	bad := "PUT /agents/a/config?note=" + secret + " phone " + phone + " mail ana@example.test \xff\xfe " + strings.Repeat("é", 400)
	if err := admin.Record(ctx, AdminEvent{TokenID: "tok1", Role: "studio", Action: "config.write", Target: bad, Decision: "allow"}); err != nil {
		t.Fatal(err)
	}
	if err := admin.Record(ctx, AdminEvent{Action: "login", Target: "token=" + secret, Decision: "deny"}); err != nil {
		t.Fatal(err)
	}
	rows, err := engineDB.Query("SELECT target_redacted FROM admin_audit")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var n int
	for rows.Next() {
		var target string
		if err := rows.Scan(&target); err != nil {
			t.Fatal(err)
		}
		n++
		for _, leak := range []string{secret, "3001234567", "example.test"} {
			if strings.Contains(target, leak) {
				t.Errorf("admin_audit target leaks %q: %q", leak, target)
			}
		}
		if !utf8.ValidString(target) || len(target) > maxText+3 {
			t.Errorf("target not UTF-8 safe or too long (%d)", len(target))
		}
	}
	if n != 2 {
		t.Fatalf("rows = %d", n)
	}

	// Event free text of the tenant log is redacted the same way.
	l, err := New(agentDB, "a", literal(secret))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record(ctx, Event{Identity: identity("a", "job:nightly"), Stage: "model", Decision: core.Allow,
		Reason: "call " + phone, Error: "provider said " + secret + " for ana@example.test"}); err != nil {
		t.Fatal(err)
	}
	var reason, errText string
	if err := agentDB.QueryRow("SELECT reason, error FROM audit_log").Scan(&reason, &errText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(reason+errText, secret) || strings.Contains(reason+errText, "3001234567") || strings.Contains(errText, "example.test") {
		t.Fatalf("audit_log leaks: %q %q", reason, errText)
	}
}

func TestAudit_HashChainDetectsTampering(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	l, err := New(db, "a", literal("zzz-secret"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 5; i++ {
		if err := l.Record(ctx, Event{Identity: identity("a", "job:x"), Stage: "pre_tool", Tool: "t", Decision: core.Allow}); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := l.Verify(ctx); err != nil || n != 5 {
		t.Fatalf("clean chain: n=%d err=%v", n, err)
	}

	// Editing a field breaks the row hash.
	if _, err := db.Exec("UPDATE audit_log SET decision = 'deny' WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Verify(ctx); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("edit not detected: %v", err)
	}
	if _, err := db.Exec("UPDATE audit_log SET decision = 'allow' WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Verify(ctx); err != nil {
		t.Fatalf("restored chain: %v", err)
	}

	// Deleting a middle row breaks the link.
	if _, err := db.Exec("DELETE FROM audit_log WHERE id = 3"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Verify(ctx); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("deleted row not detected: %v", err)
	}
}

func TestAudit_AdminChainAndPurgeKeepVerifiable(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindEngine)
	a, err := NewAdmin(db, literal("zzz-secret"))
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-100 * 24 * time.Hour)
	for i := 0; i < 3; i++ {
		if err := a.Record(ctx, AdminEvent{At: old, Action: "x", Decision: "allow"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := 0; i < 3; i++ {
		if err := a.Record(ctx, AdminEvent{Action: "y", Decision: "deny", Role: "client", TokenID: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Record(ctx, AdminEvent{Action: "y", Decision: "maybe"}); err == nil {
		t.Fatal("invalid decision accepted")
	}
	if err := a.Record(ctx, AdminEvent{Action: "y", Decision: "allow", Role: "root"}); err == nil {
		t.Fatal("invalid role accepted")
	}
	n, err := a.Purge(ctx, time.Now().Add(-90*24*time.Hour))
	if err != nil || n != 3 {
		t.Fatalf("purge = %d, %v", n, err)
	}
	if got, err := a.Verify(ctx); err != nil || got != 3 {
		t.Fatalf("after purge: %d, %v", got, err)
	}
	if _, err := db.Exec("UPDATE admin_audit SET action = 'forged' WHERE id = 5"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Verify(ctx); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("tamper not detected: %v", err)
	}
}

func TestAudit_PrincipalPseudonymizedAndErasureKeepsChain(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	if _, err := db.Exec("INSERT INTO contacts (id, created_at) VALUES ('c1', 1)"); err != nil {
		t.Fatal(err)
	}
	l, err := New(db, "a", literal("zzz-secret"))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.Record(ctx, Event{Identity: identity("a", "c1"), Stage: "pre_inbound", Decision: core.Allow}); err != nil {
		t.Fatal(err)
	}
	var pid, mac string
	if err := db.QueryRow("SELECT principal_id, principal_hmac FROM audit_log").Scan(&pid, &mac); err != nil {
		t.Fatal(err)
	}
	if pid != "" || len(mac) != 64 {
		t.Fatalf("principal stored raw or hmac missing: %q %q", pid, mac)
	}
	if _, err := db.Exec("UPDATE contacts SET audit_hmac_salt = NULL WHERE id = 'c1'"); err != nil {
		t.Fatal(err)
	}
	if _, err := l.Verify(ctx); err != nil {
		t.Fatalf("erasing the salt must not break the chain: %v", err)
	}
	if err := l.Record(ctx, Event{Identity: identity("b", "c1"), Stage: "s"}); err == nil {
		t.Fatal("foreign tenant identity accepted")
	}
	if err := l.Record(ctx, Event{Identity: identity("a", "c1")}); err == nil {
		t.Fatal("empty stage accepted")
	}
}

func TestAudit_ConcurrentWritersKeepOneChain(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	l, err := New(db, "a", literal("zzz-secret"))
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				if err := l.Record(ctx, Event{Identity: identity("a", "job:x"), Stage: "s", Decision: core.Deny}); err != nil {
					t.Error(err)
				}
			}
		}()
	}
	wg.Wait()
	if n, err := l.Verify(ctx); err != nil || n != 80 {
		t.Fatalf("n=%d err=%v", n, err)
	}
}

func TestAudit_RechainLegacyRows(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	for i := 0; i < 3; i++ {
		if _, err := db.Exec("INSERT INTO audit_log (at, stage, decision) VALUES (?, 'legacy', 'allow')", i+1); err != nil {
			t.Fatal(err)
		}
	}
	l, _ := New(db, "a", literal("zzz-secret"))
	if _, err := l.Verify(ctx); !errors.Is(err, ErrChainBroken) {
		t.Fatalf("unchained rows verified: %v", err)
	}
	if err := RechainAgentLog(ctx, db); err != nil {
		t.Fatal(err)
	}
	if n, err := l.Verify(ctx); err != nil || n != 3 {
		t.Fatalf("after rechain: %d %v", n, err)
	}
}

func TestAudit_ZeroLengthSaltIsReplacedAndStable(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	if _, err := db.Exec("INSERT INTO contacts (id, created_at, audit_hmac_salt) VALUES ('c1', 1, x'')"); err != nil {
		t.Fatal(err)
	}
	l, err := New(db, "a", literal("zzz-secret"))
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		if err := l.Record(ctx, Event{Identity: identity("a", "c1"), Stage: "s", Decision: core.Allow}); err != nil {
			t.Fatal(err)
		}
	}
	var n int
	if err := db.QueryRow("SELECT length(audit_hmac_salt) FROM contacts WHERE id = 'c1'").Scan(&n); err != nil || n == 0 {
		t.Fatalf("salt not stored: %d %v", n, err)
	}
	var distinct int
	if err := db.QueryRow("SELECT COUNT(DISTINCT principal_hmac) FROM audit_log").Scan(&distinct); err != nil || distinct != 1 {
		t.Fatalf("principal hmac not stable: %d %v", distinct, err)
	}
}

func TestAudit_RechainTxIsAtomicWithCaller(t *testing.T) {
	ctx := context.Background()
	db := openDB(t, migrations.KindAgent)
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec("INSERT INTO audit_log (at, profile_id, stage, decision, prev_hash, row_hash) VALUES (1, 'p', 's', 'allow', '', '')"); err != nil {
		t.Fatal(err)
	}
	if err := RechainAgentLogTx(ctx, tx); err != nil {
		t.Fatal(err)
	}
	tx.Rollback()
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM audit_log").Scan(&n); err != nil || n != 0 {
		t.Fatalf("rollback left rows: %d %v", n, err)
	}
}
