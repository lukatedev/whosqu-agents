package migratev1

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"testing"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
)

// buildLegacy creates a legacy database from the frozen legacy migrations in testdata.
func buildLegacy(t *testing.T, kind string, version int, seed string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), kind+".db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := filepath.Glob(filepath.Join("testdata", "legacy", kind, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatal("no legacy migrations", err)
	}
	sort.Strings(files)
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(string(b)); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if _, err := db.Exec("PRAGMA user_version = " + itoa(version)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(seed); err != nil {
		t.Fatal(err)
	}
	return path
}

func itoa(n int) string {
	return strings.TrimSpace(strings.Repeat(" ", 0) + string(rune('0'+n/10)) + string(rune('0'+n%10)))
}

const agentSeed = `
INSERT INTO contacts (id, display_name, trust, created_at) VALUES
  ('c-owner', 'Owner', 'owner', 1), ('c-guest', 'Guest', 'guest', 2), ('c-unk', 'Unk', 'untrusted', 3);
INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', '570000000001', 'c-guest');
INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at)
  VALUES ('conv1', 'whatsapp', 'acc', 'chat1', 'public', 1, 1);
INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
  VALUES ('m1', 'conv1', 'c-guest', 'user', '[]', 1);
INSERT INTO memories (id, owner_profile, contact_id, content, title, provenance, valid_from, created_at, updated_at)
  VALUES ('mem1', 'public', 'c-guest', 'likes coffee', 'pref', 'guest', 1, 1, 1),
         ('mem2', 'public', NULL, 'open at nine', 'hours', 'owner', 1, 1, 1);
INSERT INTO turns (id, conversation_id, state, started_at) VALUES ('t1', 'conv1', 'waiting_approval', 1);
INSERT INTO approvals (id, turn_id, call_id, tool, args_json, args_hash, requested_by, expires_at, created_at)
  VALUES ('ap1', 't1', 'call1', 'send_file', '{}', 'h', 'c-owner', 9, 1), ('ap2', 't1', 'call2', 'pc_exec', '{}', 'h', 'c-owner', 9, 1);
INSERT INTO audit_log (at, profile_id, principal_id, stage, decision) VALUES (1, 'public', 'c-guest', 'pre_tool', 'allow'), (2, 'public', 'c-guest', 'model', 'deny');
INSERT INTO plan_counters (day, kind, count) VALUES ('2026-01-01', 'ai_requests', 7);
INSERT INTO agent_state (key, value) VALUES ('k', 'v');
`

const engineSeed = `
INSERT INTO agents (id, name, paused, created_at) VALUES ('shop', 'Shop', 0, 1), ('lead', 'Lead', 1, 2);
INSERT INTO admin_tokens (id, name, hash, role, agent_id, created_at) VALUES
  ('t-studio', 'studio', x'01', 'studio', NULL, 1), ('t-client', 'client', x'02', 'client', 'shop', 2), ('t-lead', 'lead', x'03', 'lead', NULL, 3);
INSERT INTO admin_audit (at, token_id, action, target, decision, role) VALUES
  (1, 't-studio', 'config.write', 'PUT /x?token=abcdefghijklmnop1234567890 +573001112233', 'allow', 'studio');
INSERT INTO usage_rollup (agent_id, day, model, requests, cost_micro_usd) VALUES ('shop', '2026-01-01', 'm', 3, 40);
INSERT INTO support_requests (id, agent_id, profile_id, kind, text, created_at, principal_id) VALUES ('s1', 'shop', 'public', 'other', 'help', 1, 'p1');
INSERT INTO engine_state (key, value) VALUES ('paused', '0');
`

func openNew(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func count(t *testing.T, db *sql.DB, q string, args ...any) int {
	t.Helper()
	var n int
	if err := db.QueryRow(q, args...).Scan(&n); err != nil {
		t.Fatal(q, err)
	}
	return n
}

func TestMigrateV1_UpgradesLegacyAgentDBv10AndEngineDBv4(t *testing.T) {
	ctx := context.Background()

	// Agent database v10.
	src := buildLegacy(t, "agent", 10, agentSeed)
	srcBefore, _ := os.ReadFile(src)
	dst := filepath.Join(t.TempDir(), "agent.db")
	rep, err := UpgradeAgentDB(ctx, src, dst)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Rows["contacts"] != 3 || rep.Rows["memories"] != 2 || rep.Rows["audit_log"] != 2 {
		t.Fatalf("report: %v", rep.Rows)
	}
	db := openNew(t, dst)
	if v := count(t, db, "PRAGMA user_version"); v != 11 {
		t.Fatalf("user_version = %d", v)
	}
	// Rows preserved; guest mapped to customer (contacts and provenance).
	if count(t, db, "SELECT count(*) FROM contacts") != 3 || count(t, db, "SELECT count(*) FROM messages") != 1 ||
		count(t, db, "SELECT count(*) FROM approvals") != 2 || count(t, db, "SELECT count(*) FROM approvals WHERE execution = 1 AND tool = 'pc_exec'") != 1 || count(t, db, "SELECT count(*) FROM approvals WHERE execution = 0 AND tool = 'send_file'") != 1 || count(t, db, "SELECT count(*) FROM plan_counters WHERE count = 7") != 1 {
		t.Fatal("rows not preserved")
	}
	if count(t, db, "SELECT count(*) FROM contacts WHERE trust = 'customer' AND id = 'c-guest'") != 1 ||
		count(t, db, "SELECT count(*) FROM contacts WHERE trust = 'guest'") != 0 ||
		count(t, db, "SELECT count(*) FROM memories WHERE provenance = 'customer' AND id = 'mem1'") != 1 ||
		count(t, db, "SELECT count(*) FROM memories WHERE provenance = 'owner' AND id = 'mem2'") != 1 {
		t.Fatal("guest was not mapped to customer")
	}
	// FTS is populated by the v1 triggers.
	if count(t, db, "SELECT count(*) FROM memories_fts WHERE memories_fts MATCH 'coffee'") != 1 {
		t.Fatal("fts not rebuilt")
	}
	// Salts exist and the audit chain verifies.
	if count(t, db, "SELECT count(*) FROM contacts WHERE audit_hmac_salt IS NULL") != 0 {
		t.Fatal("contacts without salt")
	}
	if l, err := audit.New(db, "shop", func(s string) string { return s }); err != nil {
		t.Fatal(err)
	} else if n, err := l.Verify(ctx); err != nil || n != 2 {
		t.Fatalf("audit chain: %d %v", n, err)
	}
	// ON DELETE RESTRICT is enforced: a contact with memories cannot be deleted raw.
	if _, err := db.Exec("DELETE FROM contacts WHERE id = 'c-guest'"); err == nil {
		t.Fatal("DELETE of a contact with memories succeeded (RESTRICT not enforced)")
	}
	if count(t, db, "SELECT count(*) FROM memories WHERE contact_id = 'c-guest'") != 1 {
		t.Fatal("memory contact link was nulled")
	}
	if info, _ := os.Stat(dst); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode %o", info.Mode().Perm())
	}
	// The source was not modified.
	if after, _ := os.ReadFile(src); string(after) != string(srcBefore) {
		t.Fatal("source database changed")
	}
	// An existing destination is never overwritten.
	if _, err := UpgradeAgentDB(ctx, src, dst); err == nil {
		t.Fatal("existing destination overwritten")
	}

	// Engine database v4.
	esrc := buildLegacy(t, "engine", 4, engineSeed)
	edst := filepath.Join(t.TempDir(), "engine.db")
	erep, err := UpgradeEngineDB(ctx, esrc, edst)
	if err != nil {
		t.Fatal(err)
	}
	if erep.Rows["tenants"] != 2 || erep.Rows["admin_tokens"] != 3 {
		t.Fatalf("engine report: %v", erep.Rows)
	}
	edb := openNew(t, edst)
	if count(t, edb, "SELECT count(*) FROM tenants WHERE id IN ('shop','lead') AND timezone = 'UTC'") != 2 ||
		count(t, edb, "SELECT count(*) FROM admin_tokens WHERE id = 't-client' AND scope = 'tenant' AND tenant_id = 'shop'") != 1 ||
		count(t, edb, "SELECT count(*) FROM admin_tokens WHERE id = 't-studio' AND scope = 'unscoped' AND tenant_id IS NULL") != 1 ||
		count(t, edb, "SELECT count(*) FROM usage_rollup WHERE tenant_id = 'shop' AND cost_micro_usd = 40") != 1 ||
		count(t, edb, "SELECT count(*) FROM support_requests WHERE tenant_id = 'shop' AND principal_id = 'p1'") != 1 ||
		count(t, edb, "SELECT count(*) FROM engine_state") != 1 {
		t.Fatal("engine rows not preserved/mapped")
	}
	var target string
	if err := edb.QueryRow("SELECT target_redacted FROM admin_audit").Scan(&target); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(target, "abcdefghijklmnop1234567890") || strings.Contains(target, "3001112233") {
		t.Fatalf("legacy admin target not redacted: %q", target)
	}
	if a, err := audit.NewAdmin(edb, func(s string) string { return s }); err != nil {
		t.Fatal(err)
	} else if n, err := a.Verify(ctx); err != nil || n != 1 {
		t.Fatalf("admin chain: %d %v", n, err)
	}

	// Wrong versions are refused and leave nothing behind.
	odd := buildLegacy(t, "agent", 9, "")
	bad := filepath.Join(t.TempDir(), "bad.db")
	if _, err := UpgradeAgentDB(ctx, odd, bad); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("v9 accepted: %v", err)
	}
	if _, err := os.Stat(bad); err == nil {
		t.Fatal("destination created for an unsupported source")
	}
}

func TestUpgradeHome_ConvertsEngineAndTenantsAndSkipsSymlinks(t *testing.T) {
	ctx := context.Background()
	srcHome := config.Home(t.TempDir())
	dstHome := config.Home(filepath.Join(t.TempDir(), "new"))
	if err := os.MkdirAll(filepath.Join(string(srcHome), "agents", "shop", "files"), 0o700); err != nil {
		t.Fatal(err)
	}
	agentDB := buildLegacy(t, "agent", 10, agentSeed)
	engineDB := buildLegacy(t, "engine", 4, engineSeed)
	mv := func(from, to string) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	mv(agentDB, filepath.Join(string(srcHome), "agents", "shop", "agent.db"))
	mv(engineDB, srcHome.EngineDB())
	if err := os.WriteFile(filepath.Join(string(srcHome), "agents", "shop", "agent.yaml"), []byte(minimalLegacyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(srcHome), "agents", "shop", "files", "a.txt"), []byte("a"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(string(srcHome), "agents", "shop", "link.txt")); err != nil {
		t.Fatal(err)
	}
	reps, err := UpgradeHome(ctx, srcHome, dstHome)
	if err != nil {
		t.Fatal(err)
	}
	if reps["shop"].Rows["contacts"] != 3 || reps["engine"].Rows["tenants"] != 2 {
		t.Fatalf("%v", reps)
	}
	if b, err := os.ReadFile(filepath.Join(string(dstHome), "agents", "shop", "files", "a.txt")); err != nil || string(b) != "a" {
		t.Fatal("files not copied", err)
	}
	if _, err := os.Lstat(filepath.Join(string(dstHome), "agents", "shop", "link.txt")); err == nil {
		t.Fatal("symlink copied")
	}
	if _, err := UpgradeHome(ctx, srcHome, dstHome); err == nil {
		t.Fatal("non-empty destination accepted")
	}
}

func execOn(t *testing.T, path, q string) {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(q); err != nil {
		t.Fatal(q, err)
	}
}

func TestMigrateV1_LegacyTableWithoutDestinationFailsAndLeavesNothing(t *testing.T) {
	src := buildLegacy(t, "agent", 10, agentSeed)
	execOn(t, src, "CREATE TABLE customer_notes (id INTEGER PRIMARY KEY, note TEXT); INSERT INTO customer_notes (note) VALUES ('x');")
	dst := filepath.Join(t.TempDir(), "agent.db")
	_, err := UpgradeAgentDB(context.Background(), src, dst)
	if err == nil || !strings.Contains(err.Error(), "customer_notes") {
		t.Fatalf("silent drop of a legacy table: %v", err)
	}
	if _, statErr := os.Lstat(dst); statErr == nil {
		t.Fatal("destination left behind")
	}
}

func TestMigrateV1_MissingLegacyTableIsAnErrorUnlessNewInV1(t *testing.T) {
	src := buildLegacy(t, "agent", 10, agentSeed)
	execOn(t, src, "DROP TABLE agent_state")
	if _, err := UpgradeAgentDB(context.Background(), src, filepath.Join(t.TempDir(), "agent.db")); err == nil {
		t.Fatal("missing legacy table accepted")
	}
	// outbox_progress is new in v1: its absence in the legacy database is expected.
	ok := buildLegacy(t, "agent", 10, agentSeed)
	rep, err := UpgradeAgentDB(context.Background(), ok, filepath.Join(t.TempDir(), "agent.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, has := rep.Rows["outbox_progress"]; has {
		t.Fatal("new table reported as copied")
	}
}

func TestMigrateV1_LegacyAuditTextIsSanitized(t *testing.T) {
	src := buildLegacy(t, "agent", 10, agentSeed)
	execOn(t, src, "UPDATE audit_log SET reason = 'denied token=abcdefghijklmnop1234567890', error = 'call +573001112233 failed' WHERE at = 1")
	dst := filepath.Join(t.TempDir(), "agent.db")
	if _, err := UpgradeAgentDB(context.Background(), src, dst); err != nil {
		t.Fatal(err)
	}
	db := openNew(t, dst)
	var reason, errText string
	if err := db.QueryRow("SELECT reason, error FROM audit_log WHERE at = 1").Scan(&reason, &errText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(reason, "abcdefghijklmnop1234567890") || strings.Contains(errText, "3001112233") {
		t.Fatalf("legacy audit text not redacted: %q %q", reason, errText)
	}
	l, err := audit.New(db, "shop", func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	if n, err := l.Verify(context.Background()); err != nil || n != 2 {
		t.Fatalf("chain after sanitize: %d %v", n, err)
	}
}

func TestMigrateV1_CorruptSourceIsRejected(t *testing.T) {
	src := buildLegacy(t, "agent", 10, agentSeed)
	db, _ := sql.Open("sqlite", "file:"+src)
	db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	db.Close()
	b, err := os.ReadFile(src)
	if err != nil || len(b) < 4*4096 {
		t.Skip("source too small to corrupt")
	}
	for i := 3 * 4096; i < 4*4096; i++ {
		b[i] = 0xAB
	}
	if err := os.WriteFile(src, b, 0o600); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(t.TempDir(), "agent.db")
	if _, err := UpgradeAgentDB(context.Background(), src, dst); err == nil {
		t.Fatal("corrupt source accepted")
	}
	if _, err := os.Lstat(dst); err == nil {
		t.Fatal("destination left behind")
	}
}

// minimalLegacyYAML is the smallest valid legacy agent.yaml.
const minimalLegacyYAML = "name: Shop\ntimezone: UTC\nprofiles:\n  customer:\n    public: true\n    models: [gemini/gemini-2.5-flash]\n"

func legacyHome(t *testing.T) config.Home {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(home), "agents", "shop", "files"), 0o700); err != nil {
		t.Fatal(err)
	}
	for from, to := range map[string]string{
		buildLegacy(t, "agent", 10, agentSeed):  filepath.Join(string(home), "agents", "shop", "agent.db"),
		buildLegacy(t, "engine", 4, engineSeed): home.EngineDB(),
	} {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(to, b, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(string(home), "agents", "shop", "agent.yaml"), []byte(minimalLegacyYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	return home
}

func TestUpgradeHome_SkipRulesOnlyAtTenantTopLevelAndAreReported(t *testing.T) {
	src := legacyHome(t)
	shop := filepath.Join(string(src), "agents", "shop")
	files := map[string]string{
		"files/report.bak.pdf": "customer pdf",
		"files/agent.db":       "customer file named agent.db",
		"files/sub/export.tmp": "customer tmp",
		"agent.db.v10.1.bak":   "old backup",
		"scratch.tmp":          "temp",
	}
	for rel, body := range files {
		p := filepath.Join(shop, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("/etc/hostname", filepath.Join(shop, "link.txt")); err != nil {
		t.Fatal(err)
	}
	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reps, err := UpgradeHome(context.Background(), src, dst)
	if err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"files/report.bak.pdf", "files/agent.db", "files/sub/export.tmp"} {
		if b, err := os.ReadFile(filepath.Join(string(dst), "agents", "shop", rel)); err != nil || string(b) != files[rel] {
			t.Errorf("customer file %s not copied: %v", rel, err)
		}
	}
	for _, rel := range []string{"agent.db.v10.1.bak", "scratch.tmp", "link.txt"} {
		if _, err := os.Lstat(filepath.Join(string(dst), "agents", "shop", rel)); err == nil {
			t.Errorf("%s should have been skipped", rel)
		}
	}
	got := strings.Join(reps["shop"].Skipped, "\n")
	for _, want := range []string{"agent.db.v10.1.bak", "scratch.tmp", "link.txt"} {
		if !strings.Contains(got, want) {
			t.Errorf("skip of %s not reported: %q", want, got)
		}
	}
}

func TestUpgradeHome_UnexpectedFileTypeFails(t *testing.T) {
	src := legacyHome(t)
	if err := syscall.Mkfifo(filepath.Join(string(src), "agents", "shop", "files", "pipe"), 0o600); err != nil {
		t.Skip("mkfifo:", err)
	}
	_, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "new")))
	if err == nil || !strings.Contains(err.Error(), "unexpected file type") {
		t.Fatalf("fifo accepted: %v", err)
	}
}

func TestUpgradeHome_MissingEngineOrAgentsNeedsOptIn(t *testing.T) {
	src := legacyHome(t)
	if err := os.Remove(src.EngineDB()); err != nil {
		t.Fatal(err)
	}
	if _, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n1"))); err == nil {
		t.Fatal("missing engine.db accepted silently")
	}
	reps, err := UpgradeHomeOpts(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n2")), HomeOptions{AllowMissing: true})
	if err != nil || reps["shop"].Rows["contacts"] != 3 {
		t.Fatalf("opt-in upgrade: %v %v", reps, err)
	}
	empty := config.Home(t.TempDir())
	if _, err := UpgradeHome(context.Background(), empty, config.Home(filepath.Join(t.TempDir(), "n3"))); err == nil {
		t.Fatal("empty source home accepted silently")
	}
}

func TestUpgradeHome_InvalidTenantEntriesAreReported(t *testing.T) {
	src := legacyHome(t)
	if err := os.WriteFile(filepath.Join(string(src), "agents", "stray.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	reps, err := UpgradeHome(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "new")))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(reps[HomeSkipKey].Skipped, ";"); !strings.Contains(got, "stray.txt") {
		t.Fatalf("stray entry not reported: %q", got)
	}
}

// Synthetic legacy rows: tool_calls.effect 'write' (PLAN.md 6.3) and text outbox ids.
const legacyShapedSeed = `
INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at)
  VALUES ('conv1', 'whatsapp', 'acc', 'chat1', 'public', 1, 1);
INSERT INTO turns (id, conversation_id, state, started_at) VALUES ('t1', 'conv1', 'done', 1);
INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at) VALUES
  ('t1', 'c1', 'lookup', 'read', 'h', 'done', 1),
  ('t1', 'c2', 'save_note', 'write', 'h', 'done', 2),
  ('t1', 'c3', 'send_mail', 'external', 'h', 'done', 3);
INSERT INTO outbox (id, idempotency_key, channel, account, chat_id, payload_json, state, created_at) VALUES
  ('b7e0c1de-0000-4000-8000-000000000002', 'k2', 'whatsapp', 'acc', 'chat1', '{}', 'sent', 2),
  ('b7e0c1de-0000-4000-8000-000000000001', 'k1', 'whatsapp', 'acc', 'chat1', '{}', 'dead', 1);
`

func TestMigrateV1_LegacyWriteEffectAndTextOutboxIDs(t *testing.T) {
	src := buildLegacy(t, "agent", 10, legacyShapedSeed)
	dst := filepath.Join(t.TempDir(), "agent.db")
	rep, err := UpgradeAgentDB(context.Background(), src, dst)
	if err != nil {
		t.Fatal(err)
	}
	db := openNew(t, dst)
	if n := count(t, db, "SELECT count(*) FROM tool_calls WHERE call_id = 'c2' AND effect = 'write_sensitive'"); n != 1 {
		t.Fatalf("legacy write not mapped to write_sensitive")
	}
	if n := count(t, db, "SELECT count(*) FROM tool_calls WHERE effect IN ('read', 'external')"); n != 2 {
		t.Fatalf("read/external changed: %d", n)
	}
	if rep.Rows["outbox"] != 2 || count(t, db, "SELECT count(*) FROM outbox") != 2 {
		t.Fatalf("outbox rows: %v", rep.Rows)
	}
	// New ids are integers assigned in legacy rowid order.
	if n := count(t, db, "SELECT count(*) FROM outbox WHERE typeof(id) = 'integer' AND ((id = 1 AND idempotency_key = 'k2') OR (id = 2 AND idempotency_key = 'k1'))"); n != 2 {
		t.Fatalf("outbox ids not integers in legacy order")
	}
	found := false
	for _, s := range rep.Skipped {
		found = found || strings.HasPrefix(s, "column:outbox.id")
	}
	if !found {
		t.Fatalf("outbox id replacement not reported: %v", rep.Skipped)
	}
}

func TestUpgradeHome_DryRunDetectsFailuresAndWritesNothing(t *testing.T) {
	home := legacyHome(t)
	db := filepath.Join(string(home), "agents", "shop", "agent.db")
	// Poison one row so a real run must fail: a legacy enum value with no mapping.
	execOn(t, db, "PRAGMA ignore_check_constraints = 1; INSERT INTO tool_calls (turn_id, call_id, tool, effect, args_hash, state, started_at) VALUES ('t1', 'c1', 'x', 'bogus', 'h', 'done', 1)")
	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reports, err := UpgradeHomeOpts(context.Background(), home, dst, HomeOptions{DryRun: true})
	if err == nil {
		t.Fatalf("dry-run must report the failure, got reports %v", reports)
	}
	if _, statErr := os.Stat(string(dst)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dry-run touched the destination: %v", statErr)
	}
}

func TestUpgradeHome_DryRunSucceedsOnGoodHome(t *testing.T) {
	home := legacyHome(t)
	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reports, err := UpgradeHomeOpts(context.Background(), home, dst, HomeOptions{DryRun: true})
	if err != nil || reports["shop"].Rows["contacts"] != 3 {
		t.Fatalf("dry-run: %v %v", err, reports)
	}
	if _, statErr := os.Stat(string(dst)); !errors.Is(statErr, os.ErrNotExist) {
		t.Fatalf("dry-run touched the destination: %v", statErr)
	}
}

func TestMigrateV1_DeviceTablesAreNewInV1StartEmptyAndLegacyNamesAreNotIgnored(t *testing.T) {
	ctx := context.Background()
	src := buildLegacy(t, "engine", 4, engineSeed)
	dst := filepath.Join(t.TempDir(), "engine.db")
	rep, err := UpgradeEngineDB(ctx, src, dst)
	if err != nil {
		t.Fatal(err)
	}
	db := openNew(t, dst)
	for _, tbl := range []string{"devices", "device_pair_codes", "device_tokens", "device_push"} {
		if _, has := rep.Rows[tbl]; has {
			t.Fatalf("%s reported as copied", tbl)
		}
		if n := count(t, db, "SELECT count(*) FROM "+tbl); n != 0 {
			t.Fatalf("%s holds %d rows, want 0", tbl, n)
		}
	}

	// A legacy table that happens to share a new name must not be dropped silently.
	bad := buildLegacy(t, "engine", 4, engineSeed)
	execOn(t, bad, "CREATE TABLE devices (legacy_note TEXT); INSERT INTO devices VALUES ('x');")
	out := filepath.Join(t.TempDir(), "engine.db")
	if _, err := UpgradeEngineDB(ctx, bad, out); err == nil || !strings.Contains(err.Error(), "devices") {
		t.Fatalf("legacy devices table silently ignored: %v", err)
	}
	if _, statErr := os.Lstat(out); statErr == nil {
		t.Fatal("destination left behind")
	}
}
