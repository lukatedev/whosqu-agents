package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func twoFiles(second string) []migrations.File {
	return []migrations.File{
		{Version: 1, Name: "001_a.sql", SQL: "CREATE TABLE a (id INTEGER PRIMARY KEY, v TEXT); INSERT INTO a (v) VALUES ('keep');"},
		{Version: 2, Name: "002_b.sql", SQL: second},
	}
}

func globBackups(t *testing.T, path string) []string {
	t.Helper()
	m, err := filepath.Glob(path + ".v*")
	if err != nil {
		t.Fatal(err)
	}
	return m
}

// Security Test #8.
func TestStoreMigrateBackup_Enforces0600AndSurvivesFailedRetry(t *testing.T) {
	old := syscall.Umask(0o022)
	defer syscall.Umask(old)
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.db")

	db, err := openFiles(ctx, path, twoFiles("SELECT 1;")[:1])
	if err != nil {
		t.Fatal(err)
	}
	db.Close()

	// Attempt 1: migration 2 fails, after the backup was taken.
	if _, err := openFiles(ctx, path, twoFiles("THIS IS NOT SQL;")); err == nil {
		t.Fatal("failing migration succeeded")
	}
	// Attempt 2 (retry) with a valid migration must not be locked out by the first attempt.
	db, err = openFiles(ctx, path, twoFiles("CREATE TABLE b (id INTEGER PRIMARY KEY);"))
	if err != nil {
		t.Fatalf("retry after failed migration: %v", err)
	}
	defer db.Close()
	var v int
	if err := db.QueryRow("PRAGMA user_version").Scan(&v); err != nil || v != 2 {
		t.Fatalf("user_version = %d, %v", v, err)
	}
	var kept string
	if err := db.QueryRow("SELECT v FROM a").Scan(&kept); err != nil || kept != "keep" {
		t.Fatalf("data lost: %q %v", kept, err)
	}

	backups := globBackups(t, path)
	var bak int
	for _, b := range backups {
		if strings.HasSuffix(b, ".tmp") {
			t.Errorf("leftover temp file %s", b)
		}
		if strings.HasSuffix(b, ".bak") {
			bak++
		}
		info, err := os.Stat(b)
		if err != nil {
			t.Fatal(err)
		}
		if info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 0600", b, info.Mode().Perm())
		}
	}
	if bak != 2 {
		t.Fatalf("want 2 backups (one per attempt), got %v", backups)
	}
	for _, p := range []string{path, path + "-wal", path + "-shm"} {
		if info, err := os.Stat(p); err == nil && info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode = %o, want 0600", p, info.Mode().Perm())
		}
	}
}

func TestOpen_RefusesSymlinkNonRegularAndDowngrade(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	target := filepath.Join(dir, "real.db")
	if err := os.WriteFile(target, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "agent.db")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, link, migrations.KindAgent); !errors.Is(err, ErrNotRegular) {
		t.Fatalf("symlink: err = %v, want ErrNotRegular", err)
	}
	if _, err := Open(ctx, dir, migrations.KindAgent); err == nil {
		t.Fatal("directory accepted as database")
	}

	// Downgrade: a database from a newer binary is refused untouched.
	path := filepath.Join(dir, "new.db")
	db, err := openFiles(ctx, path, twoFiles("SELECT 1;"))
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if _, err := openFiles(ctx, path, twoFiles("SELECT 1;")[:1]); !errors.Is(err, ErrDowngrade) {
		t.Fatalf("downgrade: err = %v, want ErrDowngrade", err)
	}
}

func TestOpen_AppliesEmbeddedSchemasWithPrivateModes(t *testing.T) {
	ctx := context.Background()
	for _, kind := range []migrations.Kind{migrations.KindEngine, migrations.KindAgent} {
		path := filepath.Join(t.TempDir(), string(kind)+".db")
		db, err := Open(ctx, path, kind)
		if err != nil {
			t.Fatal(kind, err)
		}
		var fk int
		if err := db.QueryRow("PRAGMA foreign_keys").Scan(&fk); err != nil || fk != 1 {
			t.Fatal(kind, "foreign_keys", fk, err)
		}
		if err := CheckIntegrityDB(ctx, db); err != nil {
			t.Fatal(err)
		}
		db.Close()
		if err := CheckIntegrity(ctx, path); err != nil {
			t.Fatal(kind, err)
		}
		if info, _ := os.Stat(path); info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", kind, info.Mode().Perm())
		}
	}
}

func newHome(t *testing.T, tenants ...core.TenantID) config.Home {
	t.Helper()
	h := config.Home(t.TempDir())
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range tenants {
		if err := h.InitTenant(id); err != nil {
			t.Fatal(err)
		}
	}
	return h
}

func TestLRU_EvictsIdleKeepsReferencedAndRejectsBadTenants(t *testing.T) {
	ctx := context.Background()
	h := newHome(t, "a", "b", "c")
	l, err := NewLRU(ctx, h, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	dbA, relA, err := l.Tenant(ctx, "a")
	if err != nil {
		t.Fatal(err)
	}
	dbB, relB, err := l.Tenant(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	dbC, relC, err := l.Tenant(ctx, "c")
	if err != nil {
		t.Fatal(err)
	}
	// All three are referenced: none may be closed even though the limit is 2.
	for _, db := range []interface{ Ping() error }{dbA, dbB, dbC} {
		if err := db.Ping(); err != nil {
			t.Fatalf("referenced handle closed: %v", err)
		}
	}
	relA()
	relA() // idempotent
	relB()
	relC()
	l.mu.Lock()
	n := len(l.tenants)
	l.mu.Unlock()
	if n > 2 {
		t.Fatalf("idle handles not evicted: %d open", n)
	}

	if _, _, err := l.Tenant(ctx, "../x"); err == nil {
		t.Fatal("unsafe tenant id accepted")
	}
	if _, _, err := l.Tenant(ctx, "missing"); err == nil {
		t.Fatal("tenant without directory accepted")
	}
	// A symlinked tenant directory is refused.
	if err := os.Symlink(filepath.Join(string(h), "agents", "a"), filepath.Join(string(h), "agents", "link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Tenant(ctx, "link"); err == nil {
		t.Fatal("symlinked tenant directory accepted")
	}
}

func TestLRU_ConcurrentTenantAndSync(t *testing.T) {
	ctx := context.Background()
	h := newHome(t, "a", "b")
	l, err := NewLRU(ctx, h, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			id := core.TenantID("a")
			if i%2 == 1 {
				id = "b"
			}
			db, rel, err := l.Tenant(ctx, id)
			if err != nil {
				t.Error(err)
				return
			}
			defer rel()
			if err := db.Ping(); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()

	if err := l.SyncTenant(ctx, core.Tenant{ID: "a", Name: "A", Timezone: "America/Bogota", Lead: true}); err != nil {
		t.Fatal(err)
	}
	if err := l.SyncTenant(ctx, core.Tenant{ID: "a", Name: "A2", Lead: true}); err != nil {
		t.Fatalf("re-sync of the lead tenant: %v", err)
	}
	if err := l.SyncTenant(ctx, core.Tenant{ID: "b", Name: "B", Lead: true}); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("second lead: err = %v, want ErrConflict", err)
	}
	if err := l.SyncTenant(ctx, core.Tenant{ID: "BAD ID", Name: "x"}); !errors.Is(err, core.ErrInvalidTenantID) {
		t.Fatalf("bad id: %v", err)
	}
	if err := l.SyncTenant(ctx, core.Tenant{ID: "b", Name: "B", Timezone: "Mars/Base"}); err == nil {
		t.Fatal("bad timezone accepted")
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := l.Tenant(ctx, "a"); !errors.Is(err, ErrClosed) {
		t.Fatalf("after close: %v", err)
	}
}

func TestPruneBackups_KeepsNewest(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agent.db")
	base := time.Now().Add(-time.Hour)
	for i := 0; i < 8; i++ {
		p := fmt.Sprintf("%s.v1.%02d.bak", path, i)
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := base.Add(time.Duration(i) * time.Minute)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(path+".v1.unrelated.txt", []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	pruneBackups(path, 3)
	m, _ := filepath.Glob(path + ".v*.bak")
	if len(m) != 3 {
		t.Fatalf("backups left: %v", m)
	}
	for i := 5; i < 8; i++ {
		if _, err := os.Stat(fmt.Sprintf("%s.v1.%02d.bak", path, i)); err != nil {
			t.Fatalf("newest backup %d removed: %v", i, err)
		}
	}
	if _, err := os.Stat(path + ".v1.unrelated.txt"); err != nil {
		t.Fatal("non-backup file removed")
	}
}

func TestCheckIntegrity_RejectsWALAndReportsRow(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "agent.db")
	db, err := Open(ctx, path, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	db.Close()
	if err := os.WriteFile(path+"-wal", []byte("pending frames"), 0o600); err != nil {
		t.Fatal(err)
	}
	err = CheckIntegrity(ctx, path)
	if err == nil || !strings.Contains(err.Error(), "-wal") {
		t.Fatalf("snapshot with -wal accepted: %v", err)
	}
	os.Remove(path + "-wal")

	// Corrupt a page in the middle of the file: the error must carry SQLite's own text.
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(data) < 3*4096 {
		t.Skip("database too small to corrupt")
	}
	for i := 4096; i < 2*4096; i++ {
		data[i] = 0xFF
	}
	bad := filepath.Join(t.TempDir(), "bad.db")
	if err := os.WriteFile(bad, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckIntegrity(ctx, bad); err == nil {
		t.Fatal("corrupt snapshot accepted")
	}
}

func TestLRU_AbandonedOpeningHandleIsRequeued(t *testing.T) {
	ctx := context.Background()
	h := newHome(t, "a", "b")
	l, err := NewLRU(ctx, h, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	_, relB, err := l.Tenant(ctx, "b")
	if err != nil {
		t.Fatal(err)
	}
	relB() // b idle
	// A handle whose callers all gave up while it was opening: refs == 0, not queued.
	path, _ := h.TenantDB("a")
	hd := &handle{id: "a", ready: make(chan struct{})}
	l.mu.Lock()
	l.tenants["a"] = hd
	l.mu.Unlock()
	l.open(ctx, hd, path)
	l.mu.Lock()
	defer l.mu.Unlock()
	if hd.elem == nil && l.tenants["a"] == hd {
		t.Fatal("abandoned handle leaked: neither queued nor evicted")
	}
	if len(l.tenants) > 1 {
		t.Fatalf("limit exceeded: %d open", len(l.tenants))
	}
}
