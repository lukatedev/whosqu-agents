package main

import (
	"bytes"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func buildLegacyFixtureDB(t *testing.T, kind string, version int, seed string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), kind+".db")
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=foreign_keys(1)&_pragma=journal_mode(WAL)")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, err := filepath.Glob(filepath.Join("..", "..", "internal", "migratev1", "testdata", "legacy", kind, "*.sql"))
	if err != nil || len(files) == 0 {
		t.Fatalf("legacy %s migrations not found: %v", kind, err)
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
	if _, err := db.Exec(fmt.Sprintf("PRAGMA user_version = %d", version)); err != nil {
		t.Fatal(err)
	}
	if seed != "" {
		if _, err := db.Exec(seed); err != nil {
			t.Fatal(err)
		}
	}
	return path
}

func TestCLIMigrateV1_FlagsAndDoctorSecurity(t *testing.T) {
	ctx := t.Context()
	src := filepath.Join(t.TempDir(), "legacy-home")
	for _, id := range []string{"acme", "demo-motos"} {
		if err := os.MkdirAll(filepath.Join(src, "agents", id), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	engSeed := `INSERT INTO agents (id, name, paused, created_at) VALUES ('acme', 'Acme', 0, 1), ('demo-motos', 'Demo Motos', 0, 2);`
	engSrc := buildLegacyFixtureDB(t, "engine", 4, engSeed)
	b, err := os.ReadFile(engSrc)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "engine.db"), b, 0o600); err != nil {
		t.Fatal(err)
	}

	acmeDBSeed := `
INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('c1', 'Synthetic', 'guest', 1);
INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at)
  VALUES ('conv-b', 'whatsapp', 'main', '573000000010', 'staff-b', 1, 1);
INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
  VALUES ('msg-b', 'conv-b', 'c1', 'user', '[{"text":"hello"}]', 1);
`
	for id, seed := range map[string]string{"acme": acmeDBSeed, "demo-motos": ""} {
		dbSrc := buildLegacyFixtureDB(t, "agent", 10, seed)
		raw, err := os.ReadFile(dbSrc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(src, "agents", id, "agent.db"), raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}

	acmeYAML := `name: Acme
timezone: America/Bogota
profiles:
  owner:
    public: false
    tools: [memory_search, send_file, pc_exec, claude_code_task, claude_message]
    models: [gemini/gemini-2.5-flash]
  customer:
    public: true
    tools: [kb_search, send_file]
    models: [gemini/gemini-2.5-flash]
  staff-b:
    public: false
    tools: [memory_search]
routes:
  - {match: sender, value: "573000000010", profile: staff-b}
  - {match: default, profile: customer}
consent:
  enabled: true
  version: v1
  notice: Synthetic notice
  opt_out: [parar]
  opt_in: [seguir]
handoff:
  enabled: true
  keywords: [asesor]
prices:
  gemini/gemini-2.5-flash: {input: 0.4, cached: 0.04, output: 2.0}
retention_days: 90
`
	motosYAML := `name: Demo Motos
timezone: America/Bogota
profiles:
  customer:
    public: true
    tools: [kb_search, send_file]
    models: [gemini/gemini-2.5-flash]
`
	if err := os.WriteFile(filepath.Join(src, "agents", "acme", "agent.yaml"), []byte(acmeYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(src, "agents", "demo-motos", "agent.yaml"), []byte(motosYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	dst := filepath.Join(t.TempDir(), "new-home")
	var out bytes.Buffer
	err = execute(ctx, []string{
		"--home", dst,
		"migrate", "v1",
		"--src", src,
		"--plan", "acme=development",
		"--plan", "demo-motos=development",
		"--drop-profile", "acme/staff-b",
	}, strings.NewReader(""), &out)
	if err != nil {
		t.Fatalf("whosqu migrate v1 failed: %v\noutput:\n%s", err, out.String())
	}

	// Verify converted config and runtime for acme.
	home := config.Home(dst)
	ag, err := home.LoadAgent("acme")
	if err != nil {
		t.Fatal(err)
	}
	if ag.Tenant.Plan != "development" || len(ag.Profiles) != 2 {
		t.Fatalf("acme agent: %+v", ag)
	}
	rt, err := engine.LoadRuntime(home, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if rt.RetentionDays != 90 || !rt.Handoff.Enabled || len(rt.Prices) != 1 || len(rt.Consent.OptOut) != 1 {
		t.Fatalf("acme runtime: %+v", rt)
	}

	// Verify doctor --security passes on the migrated home!
	rep := RunDoctor(ctx, home, true)
	if rep.HasFailures() {
		t.Fatalf("doctor --security failed on migrated home: %+v", rep.Findings)
	}
}

func TestCLIPrivacyApply_ReplaysOptOutAndOptIn(t *testing.T) {
	ctx := t.Context()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "customer"); err != nil {
		t.Fatal(err)
	}
	dbPath, _ := home.TenantDB("shop")
	db, err := store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('c-bob', 'Bob', 'customer', ?)`, now.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if err := ledger.Append(home, ledger.New(ledger.OptOut, core.TenantID("shop"), "c-bob", nil, now.Add(time.Second))); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	if err := c.cmdPrivacy(ctx, []string{"apply"}); err != nil {
		t.Fatal(err)
	}

	db, err = store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	var optOut sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT opt_out_at FROM contacts WHERE id = 'c-bob'`).Scan(&optOut); err != nil || !optOut.Valid {
		t.Fatalf("opt_out was not replayed: valid=%v err=%v", optOut.Valid, err)
	}
	_ = db.Close()

	// Newer opt-in clears opt_out_at.
	if err := ledger.Append(home, ledger.New(ledger.OptIn, core.TenantID("shop"), "c-bob", nil, now.Add(2*time.Second))); err != nil {
		t.Fatal(err)
	}
	if err := c.cmdPrivacy(ctx, []string{"apply"}); err != nil {
		t.Fatal(err)
	}
	db, err = store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRowContext(ctx, `SELECT opt_out_at FROM contacts WHERE id = 'c-bob'`).Scan(&optOut); err != nil || optOut.Valid {
		t.Fatalf("opt_in was not replayed: valid=%v err=%v", optOut.Valid, err)
	}
}

// Regression for Finding #12: privacy apply skips opt-out entries for absent
// tenants and enforces created_at <= entry.At on identity-based matches.
func TestCLIPrivacyApply_SkipsAbsentTenantOptOutAndChecksCreatedAt(t *testing.T) {
	ctx := t.Context()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "customer"); err != nil {
		t.Fatal(err)
	}
	dbPath, _ := home.TenantDB("shop")
	db, err := store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.UnixMilli(1700000000000)
	// c-old existed before the ledger entry; c-new was recreated AFTER the entry with the same identity.
	if _, err := db.ExecContext(ctx, `
		INSERT INTO contacts (id, display_name, trust, created_at) VALUES
		  ('c-old', 'Old', 'customer', ?),
		  ('c-new', 'New', 'customer', ?);
		INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES
		  ('whatsapp', 'phone', '573000000010', 'c-old'),
		  ('whatsapp', 'phone', '573000000020', 'c-new');
	`, t0.Add(-10*time.Second).UnixMilli(), t0.Add(10*time.Second).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	// 1. Entry for a removed/absent tenant (OptOut) must be skipped without error.
	if err := ledger.Append(home, ledger.New(ledger.OptOut, core.TenantID("removed-tenant"), "c-gone", nil, t0)); err != nil {
		t.Fatal(err)
	}
	// 2. Identity-matching OptOut at t0 for c-old (created before t0 -> SHOULD apply).
	if err := ledger.Append(home, ledger.New(ledger.OptOut, core.TenantID("shop"), "other-id-1", []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "573000000010"}}, t0)); err != nil {
		t.Fatal(err)
	}
	// 3. Identity-matching OptOut at t0 for c-new (created AFTER t0 -> must NOT apply by identity).
	if err := ledger.Append(home, ledger.New(ledger.OptOut, core.TenantID("shop"), "other-id-2", []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "573000000020"}}, t0)); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(string(home), ledger.Pending)
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}

	var out bytes.Buffer
	c := cliApp{home: home, out: &out}
	if err := c.cmdPrivacy(ctx, []string{"apply"}); err != nil {
		t.Fatalf("privacy apply failed: %v", err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf(".restore-pending not cleared: %v", err)
	}

	db, err = store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var oldOut, newOut sql.NullInt64
	if err := db.QueryRowContext(ctx, `SELECT opt_out_at FROM contacts WHERE id = 'c-old'`).Scan(&oldOut); err != nil || !oldOut.Valid {
		t.Fatalf("c-old (created before entry.At) should be opted out: valid=%v err=%v", oldOut.Valid, err)
	}
	if err := db.QueryRowContext(ctx, `SELECT opt_out_at FROM contacts WHERE id = 'c-new'`).Scan(&newOut); err != nil || newOut.Valid {
		t.Fatalf("c-new (created after entry.At) should NOT be matched by identity: valid=%v err=%v", newOut.Valid, err)
	}
}
