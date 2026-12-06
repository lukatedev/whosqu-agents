//go:build e2e

package e2e

import (
	"database/sql"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/lukatedev/whosqu-agents/internal/engine"
)

func TestRunSecurityChecks_BuildFailureAndSliceImmutability(t *testing.T) {
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "go.mod"), []byte("module example.invalid/broken\n\ngo 1.25\n"))
	writeFile(t, filepath.Join(dir, "broken_test.go"), []byte("package broken\n\nimport \"testing\"\n\nfunc TestBroken(t *testing.T) { _ = undefinedBuildSymbol }\n"))

	names := []string{"TestBroken.Case"}
	_, err := runSecurityChecks(t, dir, nil, names, []string{"."})
	if names[0] != "TestBroken.Case" {
		t.Fatalf("caller names slice mutated: got %q, want %q", names[0], "TestBroken.Case")
	}
	if err == nil {
		t.Fatal("expected build error from broken package")
	}
	if !strings.Contains(err.Error(), "undefinedBuildSymbol") {
		t.Fatalf("expected build-output compiler error in diagnostic, got:\n%v", err)
	}
}

func setupTempScrubRepo(t *testing.T) (repoDir, binDir, marker string) {
	t.Helper()
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	scriptBytes, err := os.ReadFile(filepath.Join(repoRoot, "scripts", "verify-scrub.sh"))
	if err != nil {
		t.Fatal(err)
	}

	repoDir = t.TempDir()
	scriptPath := filepath.Join(repoDir, "scripts", "verify-scrub.sh")
	writeFile(t, scriptPath, scriptBytes)
	if err := os.Chmod(scriptPath, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(repoDir, "go.mod"), []byte("module example.invalid/clean\n\ngo 1.25\n"))
	writeFile(t, filepath.Join(repoDir, "main.go"), []byte("package main\n\nfunc main() {}\n"))

	gitInit := exec.Command("git", "init", "-q")
	gitInit.Dir = repoDir
	if out, err := gitInit.CombinedOutput(); err != nil {
		t.Fatalf("git init: %v\n%s", err, out)
	}
	gitAdd := exec.Command("git", "add", "go.mod", "main.go", "scripts/verify-scrub.sh")
	gitAdd.Dir = repoDir
	if out, err := gitAdd.CombinedOutput(); err != nil {
		t.Fatalf("git add: %v\n%s", err, out)
	}

	binDir = t.TempDir()
	marker = filepath.Join(t.TempDir(), "govulncheck-ran")
	stub := "#!/usr/bin/env bash\nset -euo pipefail\ntouch " + marker + "\nif [[ ${FAKE_GOVULN_FAIL:-0} == 1 ]]; then exit 1; fi\n"
	stubPath := filepath.Join(binDir, "govulncheck")
	writeFile(t, stubPath, []byte(stub))
	if err := os.Chmod(stubPath, 0o755); err != nil {
		t.Fatal(err)
	}
	return repoDir, binDir, marker
}

func runScrubScript(repoDir, binDir string, extraEnv ...string) (string, error) {
	cmd := exec.Command(filepath.Join(repoDir, "scripts", "verify-scrub.sh"))
	cmd.Dir = repoDir
	env := make([]string, 0, len(os.Environ())+len(extraEnv)+2)
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "GOVULNDB=") || strings.HasPrefix(kv, "WHOSQU_SCRUB_VULN_DONE=") || strings.HasPrefix(kv, "PATH=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "PATH="+binDir+":"+os.Getenv("PATH"), "GOCACHE=/tmp/whosqu-go-cache")
	env = append(env, extraEnv...)
	cmd.Env = env
	out, err := cmd.CombinedOutput()
	return string(out), err
}

func TestVerifyScrub_DefaultGovulncheckAndOptOut(t *testing.T) {
	repoDir, binDir, marker := setupTempScrubRepo(t)

	if out, err := runScrubScript(repoDir, binDir); err != nil {
		t.Fatalf("clean repo should pass with default govulncheck: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("expected govulncheck to run by default, marker missing: %v", err)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if out, err := runScrubScript(repoDir, binDir, "FAKE_GOVULN_FAIL=1"); err == nil {
		t.Fatalf("expected verify-scrub to fail when govulncheck fails:\n%s", out)
	}

	if err := os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	if out, err := runScrubScript(repoDir, binDir, "WHOSQU_SCRUB_VULN_DONE=1"); err != nil {
		t.Fatalf("expected verify-scrub to pass when WHOSQU_SCRUB_VULN_DONE=1: %v\n%s", err, out)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("expected govulncheck to be skipped when WHOSQU_SCRUB_VULN_DONE=1")
	}

	if _, err := runScrubScript(repoDir, binDir, "GOVULNDB="); err == nil {
		t.Fatal("expected empty GOVULNDB to fail closed")
	}
	if _, err := runScrubScript(repoDir, binDir, "GOVULNDB=file:///nonexistent-vulndb-path"); err == nil {
		t.Fatal("expected missing GOVULNDB file:// directory to fail closed")
	}
}

func TestVerifyScrub_DetectsOwnerSecretAndSidecarBlindSpots(t *testing.T) {
	secret32 := strings.Repeat("A1b2C3d4", 4)
	owner := "lu" + "is"
	cases := []struct {
		name      string
		relPath   string
		content   string
		gitignore bool
	}{
		{name: "owner_underscore_suffix", relPath: "sample.txt", content: owner + "_dev\n"},
		{name: "owner_underscore_prefix", relPath: "sample.txt", content: "owner_" + owner + "\n"},
		{name: "owner_digits", relPath: "sample.txt", content: owner + "2026\n"},
		{name: "google_key_trailing_hyphen", relPath: "sample.txt", content: "key = \"AIza" + strings.Repeat("a", 34) + "-\"\n"},
		{name: "slack_token_trailing_hyphen", relPath: "sample.txt", content: "tok = 'xoxb-" + strings.Repeat("a", 19) + "-'\n"},
		{name: "pgp_private_key_block", relPath: "sample.txt", content: "-----BEGIN PGP " + "PRIVATE KEY BLOCK-----\n"},
		{name: "inline_json_admin_token", relPath: "cfg.json", content: `{"admin_` + `token":"` + secret32 + `","ok":true}` + "\n"},
		{name: "inline_yaml_master_key_comment", relPath: "cfg.yaml", content: "master_" + "key: " + secret32 + " # inline comment\n"},
		{name: "inline_go_bearer_token", relPath: "cfg.go", content: "package main\nvar x = map[string]string{\"bearer_" + "token\": \"" + secret32 + "\"}\n"},
		{name: "inline_go_short_assign_api_key", relPath: "cfg.go", content: "package main\nfunc f() { api_" + "key := \"" + secret32 + "\"; _ = api_" + "key }\n"},
		{name: "gitignored_db_journal", relPath: "data.db-journal", content: "x", gitignore: true},
		{name: "gitignored_sqlite_journal", relPath: "data.sqlite-journal", content: "x", gitignore: true},
		{name: "gitignored_sqlite3_wal", relPath: "data.sqlite3-wal", content: "x", gitignore: true},
		{name: "gitignored_sqlite3_shm", relPath: "data.sqlite3-shm", content: "x", gitignore: true},
		{name: "gitignored_sqlite3_journal", relPath: "data.sqlite3-journal", content: "x", gitignore: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			repoDir, binDir, _ := setupTempScrubRepo(t)
			if tc.gitignore {
				writeFile(t, filepath.Join(repoDir, ".gitignore"), []byte(tc.relPath+"\n"))
			}
			writeFile(t, filepath.Join(repoDir, tc.relPath), []byte(tc.content))
			out, err := runScrubScript(repoDir, binDir, "WHOSQU_SCRUB_VULN_DONE=1")
			if err == nil {
				t.Fatalf("expected verify-scrub to reject %s, but it passed:\n%s", tc.name, out)
			}
		})
	}
}

func TestMakefile_NoPrivateObfuscationAndPredeployPassesVulnDone(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(repoRoot, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "WHOSQU_EDITION_ROOT") || strings.Contains(text, "addprefix") {
		t.Fatal("Makefile must not hardcode or obfuscate WHOSQU_EDITION_ROOT")
	}
	if !strings.Contains(text, "WHOSQU_SCRUB_VULN_DONE=1 $(MAKE) verify-scrub") {
		t.Fatal("Makefile predeploy must invoke verify-scrub with WHOSQU_SCRUB_VULN_DONE=1 after prereqs")
	}
}

func createShadowTestDB(t *testing.T, path string, withOutbox bool) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(`CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT NOT NULL); INSERT INTO meta VALUES ('ok', '1');`); err != nil {
		t.Fatal(err)
	}
	if withOutbox {
		_, err := db.Exec(`
			CREATE TABLE outbox (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				state TEXT NOT NULL,
				next_attempt_at INTEGER NOT NULL DEFAULT 0,
				lease_until INTEGER,
				error TEXT,
				dead_at INTEGER
			);
			INSERT INTO outbox (state, next_attempt_at, lease_until, error, dead_at) VALUES
				('pending', 999999, NULL, NULL, NULL),
				('claimed', 888888, 777777, 'in flight', NULL),
				('sent', 0, NULL, NULL, NULL);
		`)
		if err != nil {
			t.Fatal(err)
		}
	}
}

func initShadowWorkspace(t *testing.T, repoRoot string) string {
	t.Helper()
	out, err := exec.Command(filepath.Join(repoRoot, "scripts", "shadow-cutover.sh"), "init").CombinedOutput()
	if err != nil {
		t.Fatalf("shadow-cutover init: %v\n%s", err, out)
	}
	ws := strings.TrimSpace(string(out))
	t.Cleanup(func() { _ = os.RemoveAll(ws) })
	return ws
}

func TestShadowHome_QuiesceOutboxLedgerAndRollback(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	ws := initShadowWorkspace(t, repoRoot)

	// Seed synthetic legacy cold copy inside ws/source (never a real home).
	srcHome := filepath.Join(ws, "source")
	createShadowTestDB(t, filepath.Join(srcHome, "engine.db"), false)
	createShadowTestDB(t, filepath.Join(srcHome, "agents", "shop", "agent.db"), true)
	writeFile(t, filepath.Join(srcHome, "agents", "shop", "agent.yaml"), []byte(publicAgent))

	legacyLedger := "\n" +
		`{"v":1,"at":1700000001000,"kind":"erase","agent":"shop","salt":"aaaa","contact":"bbbb","identities":["cccc"]}` + "\n" +
		"   \n"
	writeFile(t, filepath.Join(srcHome, "privacy-ledger.jsonl"), []byte(legacyLedger))

	richRuntime := `paused: false
channels:
  - type: cloudapi
    account: main
    options:
      phone_number_id: "123456"
  - type: wa-bridge
    account: secondary
    disabled: false
  - type: fake
    account: probe
routes:
  - match: default
    profile: customer
owners:
  - platform: fake
    id: owner-1
budget:
  daily_usd: 5.5
alerts:
  destinations:
    - channel: cloudapi
      account: main
      chat: "ops"
  quiet_start: 22:00
  quiet_end: 07:00
mcp:
  docs:
    url: https://mcp.example.invalid
outbound:
  files:
    dirs: [catalog]
    max_mb: 10
  per_hour: 12
price_guard:
  sources: [catalog/prices.md]
`

	// Stub edition binary that simulates migrate v1, privacy apply, and doctor --security.
	editionStub := `#!/usr/bin/python3
import json, os, shutil, sys
from pathlib import Path

args = sys.argv[1:]
home = Path(args[args.index("--home") + 1])
idx = args.index("--admin") + 2
cmd = args[idx:]

if cmd[:2] == ["migrate", "v1"]:
    src = Path(cmd[cmd.index("--src") + 1])
    if "--dry-run" in cmd:
        sys.exit(0)
    shutil.copytree(src, home, dirs_exist_ok=True)
    (home / "agents" / "shop" / "runtime.yaml").write_text(` + "`" + `'''` + richRuntime + `'''` + "`" + `)
    sys.exit(0)

if cmd[:2] == ["privacy", "apply"]:
    ledger = home / "privacy-ledger.jsonl"
    if ledger.is_file():
        for line in ledger.read_text().splitlines():
            if not line.strip():
                continue
            row = json.loads(line)
            if "tenant" not in row:
                sys.exit("expected tenant key in v1 privacy ledger")
    pending = home / ".restore-pending"
    if pending.exists():
        pending.unlink()
    sys.exit(0)

if cmd[:2] == ["doctor", "--security"]:
    rt = (home / "agents" / "shop" / "runtime.yaml").read_text()
    log = Path(os.environ["HOME"]) / "doctor-seen-runtime.yaml"
    log.write_text(rt)
    sys.exit(0)

sys.exit(f"unexpected stub command: {cmd}")
`
	// Remove backticks used only for Go string concatenation clarity.
	editionStub = strings.ReplaceAll(editionStub, "`", "")

	editionPath := filepath.Join(ws, "bin", "edition")
	corePath := filepath.Join(ws, "bin", "core")
	writeFile(t, editionPath, []byte(editionStub))
	writeFile(t, corePath, []byte("#!/usr/bin/env bash\nexit 0\n"))
	if err := os.Chmod(editionPath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(corePath, 0o700); err != nil {
		t.Fatal(err)
	}

	beforeMs := time.Now().UnixMilli()
	if out, err := exec.Command(filepath.Join(repoRoot, "scripts", "shadow-cutover.sh"), "prepare", ws).CombinedOutput(); err != nil {
		t.Fatalf("shadow-cutover prepare: %v\n%s", err, out)
	}
	afterMs := time.Now().UnixMilli()

	// Verify runtime.yaml was NOT wiped and doctor --security saw real config.
	for _, label := range []string{"shadow", "doctor"} {
		path := filepath.Join(ws, "shadow", "agents", "shop", "runtime.yaml")
		if label == "doctor" {
			path = filepath.Join(ws, "doctor-seen-runtime.yaml")
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s runtime.yaml: %v", label, err)
		}
		cfg, err := engine.ParseRuntime(raw)
		if err != nil {
			t.Fatalf("ParseRuntime(%s): %v\n%s", label, err, raw)
		}
		if cfg.Paused {
			t.Fatalf("%s: expected paused=false, got true", label)
		}
		if len(cfg.Routes) != 1 || cfg.Routes[0].Profile != "customer" {
			t.Fatalf("%s: routes lost: %+v", label, cfg.Routes)
		}
		if _, ok := cfg.MCP["docs"]; !ok {
			t.Fatalf("%s: mcp config lost (doctor --security would be blinded)", label)
		}
		if len(cfg.PriceGuard.Sources) != 1 || cfg.PriceGuard.Sources[0] != "catalog/prices.md" {
			t.Fatalf("%s: price_guard lost: %+v", label, cfg.PriceGuard)
		}
		if len(cfg.Outbound.Files.Dirs) != 1 || cfg.Outbound.Files.Dirs[0] != "catalog" {
			t.Fatalf("%s: outbound.files.dirs lost: %+v", label, cfg.Outbound)
		}
		if cfg.Alerts == nil || cfg.Alerts.QuietStart != "22:00" || cfg.Alerts.QuietEnd != "07:00" {
			t.Fatalf("%s: alerts quiet hours corrupted: %+v", label, cfg.Alerts)
		}
		disabledByType := map[string]bool{}
		for _, ch := range cfg.Channels {
			disabledByType[ch.Type] = ch.Disabled
		}
		if !disabledByType["cloudapi"] || !disabledByType["wa-bridge"] {
			t.Fatalf("%s: external channels must be disabled, got %+v", label, disabledByType)
		}
		if disabledByType["fake"] {
			t.Fatalf("%s: fake channel should remain enabled, got %+v", label, disabledByType)
		}
	}

	// Verify outbox quiesce used Unix milliseconds, next_attempt_at=0, and expected error.
	assertOutboxQuiesced := func(t *testing.T, dbPath string, loMs, hiMs int64) {
		t.Helper()
		db, err := sql.Open("sqlite", dbPath)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		rows, err := db.Query("SELECT id, state, next_attempt_at, lease_until, error, dead_at FROM outbox ORDER BY id")
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var count int
		for rows.Next() {
			var id int
			var state string
			var nextAttempt int64
			var lease, deadAt sql.NullInt64
			var errMsg sql.NullString
			if err := rows.Scan(&id, &state, &nextAttempt, &lease, &errMsg, &deadAt); err != nil {
				t.Fatal(err)
			}
			count++
			if id <= 2 {
				if state != "dead" || nextAttempt != 0 || lease.Valid || errMsg.String != "Held on restore to prevent replay" {
					t.Fatalf("row %d not quiesced properly: state=%q next=%d lease=%v err=%q", id, state, nextAttempt, lease, errMsg.String)
				}
				if !deadAt.Valid || deadAt.Int64 < loMs || deadAt.Int64 > hiMs {
					t.Fatalf("row %d dead_at=%v not in Unix ms range [%d, %d]", id, deadAt, loMs, hiMs)
				}
			} else if state != "sent" || deadAt.Valid {
				t.Fatalf("sent row %d unexpectedly modified: state=%q dead_at=%v", id, state, deadAt)
			}
		}
		if count != 3 {
			t.Fatalf("expected 3 outbox rows, got %d", count)
		}
	}
	assertOutboxQuiesced(t, filepath.Join(ws, "shadow", "agents", "shop", "agent.db"), beforeMs, afterMs)

	// Run restore drill on shadow copy.
	if out, err := exec.Command(filepath.Join(repoRoot, "scripts", "restore-shadow.sh"), "drill", ws).CombinedOutput(); err != nil {
		t.Fatalf("restore-shadow drill: %v\n%s", err, out)
	}
	if _, err := os.Stat(filepath.Join(ws, "restored", "agents", "shop", "runtime.yaml")); err != nil {
		t.Fatalf("restored runtime.yaml missing: %v", err)
	}

	// Add a v1 shadow ledger entry + blank lines + duplicate of the legacy entry (using "tenant").
	shadowLedger := "\n" +
		`{"v":1,"at":1700000001000,"kind":"erase","tenant":"shop","salt":"aaaa","contact":"bbbb","identities":["cccc"]}` + "\n\n" +
		`{"v":1,"at":1700000002000,"kind":"opt_out","tenant":"shop","salt":"dddd","contact":"eeee"}` + "\n"
	writeFile(t, filepath.Join(ws, "shadow", "privacy-ledger.jsonl"), []byte(shadowLedger))

	rbBeforeMs := time.Now().UnixMilli()
	if out, err := exec.Command(filepath.Join(repoRoot, "scripts", "restore-shadow.sh"), "rollback", ws).CombinedOutput(); err != nil {
		t.Fatalf("restore-shadow rollback: %v\n%s", err, out)
	}
	rbAfterMs := time.Now().UnixMilli()

	// Rollback must NOT create a v1 runtime.yaml in the legacy v0 copy.
	if _, err := os.Stat(filepath.Join(ws, "rollback-copy", "agents", "shop", "runtime.yaml")); !os.IsNotExist(err) {
		t.Fatalf("rollback must not write v1 runtime.yaml into legacy v0 copy, stat err=%v", err)
	}
	// Rollback must quiesce outbox in milliseconds.
	assertOutboxQuiesced(t, filepath.Join(ws, "rollback-copy", "agents", "shop", "agent.db"), rbBeforeMs, rbAfterMs)
	// Rollback must merge, deduplicate, skip blank lines, and emit legacy v0 "agent" key.
	mergedBytes, err := os.ReadFile(filepath.Join(ws, "rollback-copy", "privacy-ledger.jsonl"))
	if err != nil {
		t.Fatalf("read rollback ledger: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(mergedBytes)), "\n")
	if len(lines) != 2 {
		t.Fatalf("expected 2 deduplicated rollback ledger entries, got %d:\n%s", len(lines), mergedBytes)
	}
	for i, line := range lines {
		var row map[string]any
		if err := json.Unmarshal([]byte(line), &row); err != nil {
			t.Fatalf("line %d invalid JSON: %v", i, err)
		}
		if row["agent"] != "shop" {
			t.Fatalf("line %d expected legacy agent='shop', got %+v", i, row)
		}
		if _, hasTenant := row["tenant"]; hasTenant {
			t.Fatalf("line %d should translate tenant to agent for v0 rollback: %+v", i, row)
		}
	}
}

func TestShadowHome_RejectsInvalidRollbackLedgerAndSymlink(t *testing.T) {
	repoRoot, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}

	badLedgers := []struct {
		name string
		line string
	}{
		{"zero_timestamp", `{"v":1,"at":0,"kind":"erase","tenant":"shop","salt":"a","contact":"b"}`},
		{"negative_timestamp", `{"v":1,"at":-5,"kind":"erase","tenant":"shop","salt":"a","contact":"b"}`},
		{"unknown_kind", `{"v":1,"at":1700000001000,"kind":"delete_all","tenant":"shop","salt":"a","contact":"b"}`},
		{"conflicting_agent_tenant", `{"v":1,"at":1700000001000,"kind":"erase","agent":"shop","tenant":"other","salt":"a","contact":"b"}`},
		{"invalid_tenant_id", `{"v":1,"at":1700000001000,"kind":"erase","tenant":"Bad_Tenant","salt":"a","contact":"b"}`},
	}

	for _, tc := range badLedgers {
		t.Run(tc.name, func(t *testing.T) {
			ws := initShadowWorkspace(t, repoRoot)
			createShadowTestDB(t, filepath.Join(ws, "legacy-snapshot", "engine.db"), false)
			createShadowTestDB(t, filepath.Join(ws, "legacy-snapshot", "agents", "shop", "agent.db"), true)
			writeFile(t, filepath.Join(ws, "shadow", "privacy-ledger.jsonl"), []byte(tc.line+"\n"))

			out, err := exec.Command(filepath.Join(repoRoot, "scripts", "restore-shadow.sh"), "rollback", ws).CombinedOutput()
			if err == nil {
				t.Fatalf("expected rollback to reject %s, but it succeeded:\n%s", tc.name, out)
			}
		})
	}

	t.Run("rejects_symlink", func(t *testing.T) {
		ws := initShadowWorkspace(t, repoRoot)
		if err := os.Symlink("/etc/hostname", filepath.Join(ws, "escape-link")); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command(filepath.Join(repoRoot, "scripts", "restore-shadow.sh"), "rollback", ws).CombinedOutput(); err == nil {
			t.Fatalf("expected symlink in shadow workspace to be rejected:\n%s", out)
		}
	})
}
