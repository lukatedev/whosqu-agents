package migratev1

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestMigrateV1_ParseFlags(t *testing.T) {
	if tid, plan, err := ParsePlanFlag("acme=development"); err != nil || tid != "acme" || plan != "development" {
		t.Fatalf("ParsePlanFlag valid: %q %q %v", tid, plan, err)
	}
	for _, bad := range []string{"", "acme", "=development", "acme=", "BAD_ID=development", "acme=BAD PLAN"} {
		if _, _, err := ParsePlanFlag(bad); err == nil {
			t.Errorf("ParsePlanFlag(%q) accepted", bad)
		}
	}

	if tid, prof, err := ParseDropProfileFlag("acme/staff-b"); err != nil || tid != "acme" || prof != "staff-b" {
		t.Fatalf("ParseDropProfileFlag valid: %q %q %v", tid, prof, err)
	}
	for _, bad := range []string{"", "acme", "/staff-b", "acme/", "acme/a/b", "BAD/staff-b", "acme/BAD"} {
		if _, _, err := ParseDropProfileFlag(bad); err == nil {
			t.Errorf("ParseDropProfileFlag(%q) accepted", bad)
		}
	}
}

func TestMigrateV1_PlanOverrideDefaultAndEngineDBSync(t *testing.T) {
	ctx := context.Background()
	src := config.Home(t.TempDir())
	for _, id := range []string{"acme", "demo-motos", "shop"} {
		if err := os.MkdirAll(filepath.Join(string(src), "agents", id), 0o700); err != nil {
			t.Fatal(err)
		}
		dbBytes, err := os.ReadFile(buildLegacy(t, "agent", 10, agentSeed))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(string(src), "agents", id, "agent.db"), dbBytes, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	engSeed := `
INSERT INTO agents (id, name, paused, created_at) VALUES
  ('acme', 'Acme', 0, 1),
  ('demo-motos', 'Demo Motos', 0, 2),
  ('shop', 'Shop', 0, 3);
`
	engBytes, err := os.ReadFile(buildLegacy(t, "engine", 4, engSeed))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src.EngineDB(), engBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	acmeYAML := "name: Acme\ntimezone: America/Bogota\nlead: true\nprofiles:\n  owner:\n    public: false\n"
	motosYAML := "name: Demo Motos\ntimezone: America/Bogota\nplan: starter\nprofiles:\n  customer:\n    public: true\n"
	shopYAML := "name: Shop\ntimezone: America/Mexico_City\nprofiles:\n  customer:\n    public: true\n"
	for id, y := range map[string]string{"acme": acmeYAML, "demo-motos": motosYAML, "shop": shopYAML} {
		if err := os.WriteFile(filepath.Join(string(src), "agents", id, "agent.yaml"), []byte(y), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reps, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{
		Plans: map[core.TenantID]string{
			"acme":       "development",
			"demo-motos": "development",
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	for id, want := range map[core.TenantID]struct {
		plan, tz string
		lead     bool
	}{
		"acme":       {"development", "America/Bogota", true},
		"demo-motos": {"development", "America/Bogota", false},
		"shop":       {"development", "America/Mexico_City", false},
	} {
		ag, err := dst.LoadAgent(id)
		if err != nil {
			t.Fatalf("LoadAgent(%s): %v", id, err)
		}
		if ag.Tenant.Plan != want.plan || ag.Tenant.Timezone != want.tz || ag.Tenant.Lead != want.lead {
			t.Errorf("agent %s = %+v, want %+v", id, ag.Tenant, want)
		}
		if !hasPrefixIn(reps[string(id)].Converted, "engine.db tenants row synced") {
			t.Errorf("tenant %s missing engine.db sync report: %v", id, reps[string(id)].Converted)
		}
	}

	// Verify engine.db tenants rows were synced with plan, timezone, and lead.
	edb := openNew(t, dst.EngineDB())
	for id, want := range map[string]struct {
		plan, tz string
		lead     int
	}{
		"acme":       {"development", "America/Bogota", 1},
		"demo-motos": {"development", "America/Bogota", 0},
		"shop":       {"development", "America/Mexico_City", 0},
	} {
		var plan, tz string
		var lead int
		if err := edb.QueryRow("SELECT plan, timezone, lead FROM tenants WHERE id = ?", id).Scan(&plan, &tz, &lead); err != nil {
			t.Fatalf("tenants row %s: %v", id, err)
		}
		if plan != want.plan || tz != want.tz || lead != want.lead {
			t.Errorf("engine.db tenant %s = (%q,%q,%d), want (%q,%q,%d)", id, plan, tz, lead, want.plan, want.tz, want.lead)
		}
	}

	// Unknown tenant in --plan must fail loudly.
	if _, err := UpgradeHomeOpts(ctx, src, config.Home(filepath.Join(t.TempDir(), "bad")), HomeOptions{
		Plans: map[core.TenantID]string{"ghost": "development"},
	}); err == nil || !strings.Contains(err.Error(), "unknown tenant") {
		t.Fatalf("unknown tenant in Plans accepted: %v", err)
	}
}

func TestMigrateV1_DropProfileRemovesConfigKeepsDBRows(t *testing.T) {
	ctx := context.Background()
	src := legacyHome(t)
	shopDir := filepath.Join(string(src), "agents", "shop")

	// Seed extra rows belonging to profile "staff-b" in legacy agent.db.
	execOn(t, filepath.Join(shopDir, "agent.db"), `
INSERT INTO conversations (id, channel, account, chat_id, profile_id, created_at, last_activity_at)
  VALUES ('conv-staff-b', 'whatsapp', 'acc', 'chat-b', 'staff-b', 1, 1);
INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
  VALUES ('m-staff-b', 'conv-staff-b', 'c-guest', 'user', '[{"text":"hi"}]', 1);
INSERT INTO memories (id, owner_profile, contact_id, content, title, provenance, valid_from, created_at, updated_at)
  VALUES ('mem-staff-b', 'staff-b', 'c-guest', 'kept memory', 'note', 'guest', 1, 1, 1);
`)

	legacyYAML := `name: Synthetic Tenant
timezone: America/Bogota
profiles:
  owner:
    public: false
    tools: [memory_search]
  customer:
    public: true
    tools: [kb_search]
  staff-b:
    public: false
    tools: [memory_search]
routes:
  - {match: sender, value: "573000000000", profile: owner}
  - {match: sender, value: "573000000099", profile: staff-b}
  - {match: default, profile: customer}
jobs:
  - name: owner-daily
    cron: "0 8 * * *"
    profile: owner
    prompt: "owner digest"
  - name: staff-b-daily
    cron: "0 9 * * *"
    profile: staff-b
    prompt: "staff-b digest"
`
	if err := os.WriteFile(filepath.Join(shopDir, "agent.yaml"), []byte(legacyYAML), 0o600); err != nil {
		t.Fatal(err)
	}

	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reps, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{
		DropProfiles: map[core.TenantID][]string{"shop": {"staff-b"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	ag, err := dst.LoadAgent("shop")
	if err != nil {
		t.Fatal(err)
	}
	var pids []core.ProfileID
	for _, p := range ag.Profiles {
		pids = append(pids, p.ID)
	}
	if !slices.Equal(pids, []core.ProfileID{"customer", "owner"}) {
		t.Fatalf("profiles after drop: %v", pids)
	}

	rt, err := engine.LoadRuntime(dst, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.Routes) != 2 {
		t.Fatalf("expected 2 remaining routes, got %+v", rt.Routes)
	}
	for _, r := range rt.Routes {
		if r.Profile == "staff-b" {
			t.Fatalf("dropped profile still referenced in routes: %+v", rt.Routes)
		}
	}
	if len(rt.Jobs) != 1 || rt.Jobs[0].Name != "owner-daily" {
		t.Fatalf("expected only owner-daily job, got %+v", rt.Jobs)
	}

	// Database rows belonging to staff-b MUST be preserved.
	adb := openNew(t, filepath.Join(string(dst), "agents", "shop", "agent.db"))
	if count(t, adb, "SELECT count(*) FROM conversations WHERE profile_id = 'staff-b'") != 1 ||
		count(t, adb, "SELECT count(*) FROM messages WHERE id = 'm-staff-b'") != 1 ||
		count(t, adb, "SELECT count(*) FROM memories WHERE owner_profile = 'staff-b'") != 1 {
		t.Fatal("staff-b database rows were not kept")
	}

	if !hasPrefixIn(reps["shop"].Converted, "profile staff-b: dropped from config") {
		t.Fatalf("drop not reported: %v", reps["shop"].Converted)
	}

	// Unknown profile or dropping all profiles must fail loudly.
	if _, err := UpgradeHomeOpts(ctx, src, config.Home(filepath.Join(t.TempDir(), "bad1")), HomeOptions{
		DropProfiles: map[core.TenantID][]string{"shop": {"nonexistent"}},
	}); err == nil || !strings.Contains(err.Error(), "no profile") {
		t.Fatalf("unknown dropped profile accepted: %v", err)
	}
	if _, err := UpgradeHomeOpts(ctx, src, config.Home(filepath.Join(t.TempDir(), "bad2")), HomeOptions{
		DropProfiles: map[core.TenantID][]string{"shop": {"owner", "customer", "staff-b"}},
	}); err == nil || !strings.Contains(err.Error(), "cannot drop all profiles") {
		t.Fatalf("dropping all profiles accepted: %v", err)
	}
}

func TestMigrateV1_SecurityNormalisation(t *testing.T) {
	legacyYAML := `name: Client Tenant
timezone: America/Bogota
profiles:
  customer:
    public: true
    tools: [kb_search, send_file, pc_exec, claude_code_task]
  owner:
    public: false
    tools: [memory_search, send_file, pc_exec, claude_code_task, claude_message]
`
	res, err := convertAgentConfig("client", []byte(legacyYAML), nil)
	if err != nil {
		t.Fatal(err)
	}
	ag, err := config.ParseAgent("client", res.agentYAML)
	if err != nil {
		t.Fatal(err)
	}
	byID := map[core.ProfileID]core.Profile{}
	for _, p := range ag.Profiles {
		byID[p.ID] = p
	}

	if !slices.Equal(byID["customer"].Tools, []string{"kb_search"}) {
		t.Fatalf("customer tools not normalised: %v", byID["customer"].Tools)
	}
	if !slices.Equal(byID["owner"].Tools, []string{"memory_search", "send_file"}) {
		t.Fatalf("owner tools not normalised (send_file kept, host-exec removed): %v", byID["owner"].Tools)
	}

	for _, want := range []string{
		"profile customer: removed tool send_file from public profile",
		"profile customer: removed host-exec tool pc_exec",
		"profile customer: removed host-exec tool claude_code_task",
		"profile owner: removed host-exec tool pc_exec",
		"profile owner: removed host-exec tool claude_code_task",
		"profile owner: removed host-exec tool claude_message",
	} {
		if !hasPrefixIn(res.info, want) {
			t.Errorf("missing security normalisation report %q in %v", want, res.info)
		}
	}
}

// Regression for Finding #1: UpgradeHomeOpts must validate --plan/--drop-profile
// upfront, roll back completely on any failure, and never create an empty engine.db
// when UpgradeEngineDB fails.
func TestMigrateV1_RollbackOnFailureAndNoEmptyEngineDB(t *testing.T) {
	ctx := context.Background()

	t.Run("unknown plan tenant rejected before touching dstHome", func(t *testing.T) {
		src := legacyHome(t)
		parent := t.TempDir()
		dst := config.Home(filepath.Join(parent, "new"))
		_, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{
			Plans: map[core.TenantID]string{"ghost": "development"},
		})
		if err == nil || !strings.Contains(err.Error(), "unknown tenant") {
			t.Fatalf("expected unknown tenant error, got %v", err)
		}
		if _, statErr := os.Lstat(string(dst)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dstHome must not exist after upfront failure: %v", statErr)
		}
		if entries, _ := os.ReadDir(parent); len(entries) != 0 {
			t.Fatalf("staging dirs left behind: %v", entries)
		}
	})

	t.Run("failed UpgradeEngineDB does not run syncEngineTenants or leave dstHome", func(t *testing.T) {
		src := legacyHome(t)
		// Replace engine.db with an unsupported version (v3) so UpgradeEngineDB fails.
		badEng := buildLegacy(t, "engine", 3, "")
		raw, err := os.ReadFile(badEng)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(src.EngineDB(), raw, 0o600); err != nil {
			t.Fatal(err)
		}
		parent := t.TempDir()
		dst := config.Home(filepath.Join(parent, "new"))
		reps, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{})
		if err == nil || !strings.Contains(err.Error(), "engine.db") {
			t.Fatalf("expected engine.db failure, got %v", err)
		}
		if hasPrefixIn(reps["shop"].Converted, "engine.db tenants row synced") {
			t.Fatalf("syncEngineTenants ran despite failed UpgradeEngineDB: %v", reps["shop"].Converted)
		}
		if _, statErr := os.Lstat(string(dst)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("dstHome left behind on engine.db failure: %v", statErr)
		}
		if entries, _ := os.ReadDir(parent); len(entries) != 0 {
			t.Fatalf("staging dirs left behind: %v", entries)
		}
	})

	t.Run("partial tenant failure rolls back entire dstHome", func(t *testing.T) {
		src := legacyHome(t)
		badTenantDir := filepath.Join(string(src), "agents", "broken")
		if err := os.MkdirAll(badTenantDir, 0o700); err != nil {
			t.Fatal(err)
		}
		dbBytes, _ := os.ReadFile(buildLegacy(t, "agent", 10, agentSeed))
		if err := os.WriteFile(filepath.Join(badTenantDir, "agent.db"), dbBytes, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(badTenantDir, "agent.yaml"), []byte("unknown_field: true\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		parent := t.TempDir()
		dst := config.Home(filepath.Join(parent, "new"))
		if _, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{}); err == nil {
			t.Fatal("expected broken tenant failure")
		}
		if _, statErr := os.Lstat(string(dst)); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("half-migrated dstHome left behind: %v", statErr)
		}
		if entries, _ := os.ReadDir(parent); len(entries) != 0 {
			t.Fatalf("staging dirs left behind: %v", entries)
		}
	})
}

// Regression for Finding #2: UpgradeHome migrates privacy-ledger.jsonl ("agent" -> "tenant"),
// copies global/rules.md and plans.yaml, and reports other top-level files in HomeSkipKey.
func TestMigrateV1_MigratesHomeLedgerGlobalRulesPlansAndReportsRest(t *testing.T) {
	ctx := context.Background()
	src := legacyHome(t)

	// Write legacy privacy-ledger.jsonl using legacy "agent" field.
	sample := ledger.New(ledger.OptOut, "shop", "c-guest", []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "570000000001"}}, time.UnixMilli(1700000000000))
	rawMap := map[string]any{
		"v":          sample.Version,
		"at":         sample.At,
		"kind":       sample.Kind,
		"agent":      string(sample.Tenant),
		"salt":       sample.Salt,
		"contact":    sample.Contact,
		"identities": sample.Identities,
	}
	line, err := json.Marshal(rawMap)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(src), ledger.Name), append(line, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(string(src), "global"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(src), "global", "rules.md"), []byte("# Global rules\nBe polite.\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(string(src), "plans.yaml"), []byte("plans:\n  custom: {}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{
		"vault.age":              "synthetic-vault-placeholder",
		"customer-keys.identity": "synthetic-identity-placeholder",
		"notes.txt":              "stray top-level note",
	} {
		if err := os.WriteFile(filepath.Join(string(src), name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	reps, err := UpgradeHome(ctx, src, dst)
	if err != nil {
		t.Fatalf("UpgradeHome: %v", err)
	}

	// Verify privacy-ledger.jsonl migrated with mode 0600 and tenant field.
	dstLedger := ledger.Path(dst)
	info, err := os.Stat(dstLedger)
	if err != nil {
		t.Fatalf("migrated ledger missing: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger mode = %o, want 0600", info.Mode().Perm())
	}
	gotEntries, err := ledger.Read(dstLedger)
	if err != nil || len(gotEntries) != 1 || gotEntries[0].Tenant != "shop" {
		t.Fatalf("migrated ledger entries: %+v err=%v", gotEntries, err)
	}
	if !gotEntries[0].Matches("c-guest", []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "570000000001"}}) {
		t.Fatal("migrated ledger entry no longer matches contact")
	}

	// Verify global/rules.md and plans.yaml copied.
	if b, err := os.ReadFile(filepath.Join(string(dst), "global", "rules.md")); err != nil || string(b) != "# Global rules\nBe polite.\n" {
		t.Fatalf("global/rules.md: %q err=%v", string(b), err)
	}
	if b, err := os.ReadFile(dst.PlansFile()); err != nil || string(b) != "plans:\n  custom: {}\n" {
		t.Fatalf("plans.yaml: %q err=%v", string(b), err)
	}

	// Verify unmigrated top-level files were NOT copied and ARE reported in HomeSkipKey.
	homeSkipped := strings.Join(reps[HomeSkipKey].Skipped, "\n")
	for _, name := range []string{"vault.age", "customer-keys.identity", "notes.txt"} {
		if _, err := os.Lstat(filepath.Join(string(dst), name)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s should not be copied to dstHome", name)
		}
		if !strings.Contains(homeSkipped, name) {
			t.Errorf("%s not reported in HomeSkipKey.Skipped: %q", name, homeSkipped)
		}
	}
}

// Regression for Finding #3: whatsmeow -> wa-bridge across DB tables and pending
// inbox/outbox payload_json, plus conversations.principal_id backfill.
func TestMigrateV1_WhatsmeowChannelMappingAndPrincipalBackfill(t *testing.T) {
	ctx := context.Background()
	seed := `
INSERT INTO contacts (id, display_name, trust, created_at) VALUES
  ('c-msg', 'FromMsg', 'guest', 1),
  ('c-id', 'FromIdent', 'guest', 2);
INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES
  ('whatsapp', 'phone', '573000000088', 'c-id');
INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, created_at, last_activity_at) VALUES
  ('conv-direct-msg', 'whatsmeow', 'main', '573000000011@s.whatsapp.net', '', 'customer', 1, 1),
  ('conv-direct-id', 'whatsmeow', 'main', '573000000088@s.whatsapp.net', '', 'customer', 1, 1),
  ('conv-group', 'whatsmeow', 'main', '1203630001@g.us', '1203630001@g.us', 'customer', 1, 1);
INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES
  ('m-direct', 'conv-direct-msg', 'c-msg', 'user', '[{"text":"hi"}]', 1);
INSERT INTO handoffs (conversation_id, cause, started_at) VALUES
  ('conv-direct-msg', 'request', 10);
INSERT INTO inbox (id, channel, account, platform_id, payload_json, state, received_at) VALUES
  ('in-pend', 'whatsmeow', 'main', 'p1', '{"Channel":"whatsmeow","Account":"main","ChatID":"573000000011@s.whatsapp.net","Text":"hola"}', 'pending', 10);
INSERT INTO outbox (id, idempotency_key, channel, account, chat_id, payload_json, state, created_at) VALUES
  ('out-uuid-1', 'k-pend', 'whatsmeow', 'main', '573000000011@s.whatsapp.net', '{"Channel":"whatsmeow","Account":"main","ChatID":"573000000011@s.whatsapp.net","Text":"reply"}', 'pending', 10);
INSERT INTO proactive_sends (id, created_at, profile_id, principal_id, channel, account, chat_id, text_sha, state) VALUES
  ('ps1', 10, 'customer', 'c-msg', 'whatsmeow', 'main', '573000000011@s.whatsapp.net', 'abc', 'queued');
`
	src := buildLegacy(t, "agent", 10, seed)
	dst := filepath.Join(t.TempDir(), "agent.db")
	if _, err := UpgradeAgentDB(ctx, src, dst); err != nil {
		t.Fatalf("UpgradeAgentDB: %v", err)
	}
	db := openNew(t, dst)

	// No legacy 'whatsmeow' channel remains in any table.
	for _, tbl := range []string{"conversations", "inbox", "outbox", "proactive_sends"} {
		if n := count(t, db, "SELECT count(*) FROM "+tbl+" WHERE channel = 'whatsmeow'"); n != 0 {
			t.Errorf("%s still has %d whatsmeow rows", tbl, n)
		}
		if n := count(t, db, "SELECT count(*) FROM "+tbl+" WHERE channel = 'wa-bridge'"); n == 0 {
			t.Errorf("%s missing migrated wa-bridge rows", tbl)
		}
	}

	// Active handoff stays attached to the wa-bridge conversation.
	if n := count(t, db, "SELECT count(*) FROM handoffs h JOIN conversations c ON c.id = h.conversation_id WHERE c.channel = 'wa-bridge' AND c.id = 'conv-direct-msg'"); n != 1 {
		t.Fatal("handoff not preserved on wa-bridge conversation")
	}

	// Pending inbox/outbox JSON payloads have Channel rewritten to wa-bridge.
	for _, q := range []string{
		"SELECT payload_json FROM inbox WHERE id = 'in-pend'",
		"SELECT payload_json FROM outbox WHERE idempotency_key = 'k-pend'",
	} {
		var raw string
		if err := db.QueryRow(q).Scan(&raw); err != nil {
			t.Fatal(q, err)
		}
		var doc map[string]any
		if err := json.Unmarshal([]byte(raw), &doc); err != nil {
			t.Fatal(err)
		}
		if doc["Channel"] != "wa-bridge" {
			t.Errorf("%s payload Channel = %v, want wa-bridge", q, doc["Channel"])
		}
	}

	// conversations.principal_id backfilled for direct chats, left empty for group chat.
	for id, want := range map[string]string{
		"conv-direct-msg": "c-msg",
		"conv-direct-id":  "c-id",
		"conv-group":      "",
	} {
		var got string
		if err := db.QueryRow("SELECT principal_id FROM conversations WHERE id = ?", id).Scan(&got); err != nil {
			t.Fatal(id, err)
		}
		if got != want {
			t.Errorf("conversation %s principal_id = %q, want %q", id, got, want)
		}
	}
}

// Regression for Finding #10 & #15: consent-notice-only reported loudly, job
// profile/target validation, and NaN/Inf USD budget rejection.
func TestMigrateV1_EnableConsent(t *testing.T) {
	const base = `name: Consent Shop
timezone: UTC
profiles:
  customer:
    public: true
    models: [gemini/gemini-2.5-flash]
`
	t.Run("enables consent and reports it", func(t *testing.T) {
		y := base + `consent:
  version: v1
  notice: Legacy notice text
  enabled: false
`
		res, err := convertAgentConfigOpts("cs", []byte(y), nil, convertOptions{EnableConsent: true})
		if err != nil {
			t.Fatal(err)
		}
		rt, err := engine.ParseRuntime(res.runtimeYAML)
		if err != nil {
			t.Fatal(err)
		}
		if !rt.Consent.Enabled {
			t.Fatal("consent.enabled not set")
		}
		if !hasPrefixIn(res.info, "consent: enabled false -> true") {
			t.Fatalf("not reported: %v", res.info)
		}
		if hasPrefixIn(res.skipped, "consent: version") {
			t.Fatalf("should not be skipped: %v", res.skipped)
		}
	})
	t.Run("without flag consent stays disabled", func(t *testing.T) {
		y := base + `consent:
  version: v1
  notice: Legacy notice text
  enabled: false
`
		res, err := convertAgentConfig("cs", []byte(y), nil)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := engine.ParseRuntime(res.runtimeYAML)
		if err != nil {
			t.Fatal(err)
		}
		if rt.Consent.Enabled {
			t.Fatal("consent enabled without flag")
		}
	})
	t.Run("defaults missing version or notice", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			yaml        string
			wantVersion string
			wantNotice  string
		}{
			{"neither set", "", defaultConsentVersion, defaultConsentNotice},
			{"only version", "consent:\n  version: v1\n", "v1", defaultConsentNotice},
			{"only notice", "consent:\n  notice: Custom notice\n", defaultConsentVersion, "Custom notice"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				res, err := convertAgentConfigOpts("cs", []byte(base+tc.yaml), nil, convertOptions{EnableConsent: true})
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				rt, err := engine.ParseRuntime(res.runtimeYAML)
				if err != nil {
					t.Fatal(err)
				}
				if !rt.Consent.Enabled {
					t.Fatal("consent.enabled not set")
				}
				if rt.Consent.Version != tc.wantVersion {
					t.Fatalf("version = %q, want %q", rt.Consent.Version, tc.wantVersion)
				}
				if rt.Consent.NoticeFile != noticeFileName {
					t.Fatalf("notice_file = %q, want %q", rt.Consent.NoticeFile, noticeFileName)
				}
				if res.notice != tc.wantNotice {
					t.Fatalf("notice = %q, want %q", res.notice, tc.wantNotice)
				}
			})
		}
	})
	t.Run("parse flag and unknown tenant", func(t *testing.T) {
		if tid, err := ParseEnableConsentFlag("acme"); err != nil || tid != "acme" {
			t.Fatalf("%q %v", tid, err)
		}
		for _, bad := range []string{"", "BAD_ID"} {
			if _, err := ParseEnableConsentFlag(bad); err == nil {
				t.Errorf("accepted %q", bad)
			}
		}
		src := legacyHome(t)
		if _, err := UpgradeHomeOpts(context.Background(), src, config.Home(filepath.Join(t.TempDir(), "n")), HomeOptions{
			EnableConsent: map[core.TenantID]bool{"ghost": true},
		}); err == nil || !strings.Contains(err.Error(), "unknown tenant") {
			t.Fatalf("unknown tenant accepted: %v", err)
		}
	})
}

func TestMigrateV1_ConsentNoticeOnlyJobValidationAndBudgetNaNInf(t *testing.T) {
	t.Run("consent version without enabled is reported in skipped", func(t *testing.T) {
		y := `name: Notice Shop
timezone: UTC
profiles:
  customer:
    public: true
    models: [gemini/gemini-2.5-flash]
consent:
  version: v1
  notice: Legacy notice text
  enabled: false
`
		res, err := convertAgentConfig("notice", []byte(y), nil)
		if err != nil {
			t.Fatal(err)
		}
		if !hasPrefixIn(res.skipped, "consent: version") {
			t.Fatalf("consent notice-only disablement not reported: %v", res.skipped)
		}
	})

	t.Run("job with unknown profile fails", func(t *testing.T) {
		y := `name: Job Shop
timezone: UTC
profiles:
  owner:
    public: false
    models: [gemini/gemini-2.5-flash]
jobs:
  - name: bad
    cron: "0 8 * * *"
    profile: ghost
    prompt: "hello"
`
		if _, err := convertAgentConfig("jobshop", []byte(y), nil); err == nil || !strings.Contains(err.Error(), "unknown profile") {
			t.Fatalf("unknown job profile accepted: %v", err)
		}
	})

	t.Run("job whose deliver_to becomes empty after removed channels is dropped and reported", func(t *testing.T) {
		y := `name: Job Shop
timezone: UTC
profiles:
  owner:
    public: false
    models: [gemini/gemini-2.5-flash]
jobs:
  - name: tg-only
    cron: "0 8 * * *"
    profile: owner
    prompt: "hello"
    deliver_to:
      - {channel: telegram, account: bot, chat: "123"}
`
		res, err := convertAgentConfig("jobshop", []byte(y), nil)
		if err != nil {
			t.Fatal(err)
		}
		rt, err := engine.ParseRuntime(res.runtimeYAML)
		if err != nil {
			t.Fatal(err)
		}
		if len(rt.Jobs) != 0 {
			t.Fatalf("expected telegram-only job to be dropped, got %+v", rt.Jobs)
		}
		if !hasPrefixIn(res.skipped, "all deliver_to targets used removed channel kinds") {
			t.Fatalf("dropped job not reported: %v", res.skipped)
		}
	})

	t.Run("NaN and Inf USD ceilings rejected", func(t *testing.T) {
		for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1), 1e12} {
			val := v
			if _, err := ceilingUSD("daily_usd", &val, 1.0); err == nil {
				t.Errorf("ceilingUSD(%v) accepted", v)
			}
		}
	})
}

// Regression for Finding #11, #13, #14: dry-run parity with copyTree, unmapped
// legacy column rejection, and symlink -wal rejection.
func TestMigrateV1_DryRunCopyTreeUnmappedColAndSymlinkWAL(t *testing.T) {
	ctx := context.Background()

	t.Run("dry-run reports skipped files and rejects FIFO", func(t *testing.T) {
		src := legacyHome(t)
		shop := filepath.Join(string(src), "agents", "shop")
		if err := os.Symlink("/etc/hostname", filepath.Join(shop, "link.txt")); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(shop, "old.bak"), []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		dst := config.Home(filepath.Join(t.TempDir(), "dry"))
		reps, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{DryRun: true})
		if err != nil {
			t.Fatalf("dry-run failed: %v", err)
		}
		joined := strings.Join(reps["shop"].Skipped, "\n")
		if !strings.Contains(joined, "link.txt") || !strings.Contains(joined, "old.bak") {
			t.Fatalf("dry-run omitted skipped entries: %q", joined)
		}
		if err := syscall.Mkfifo(filepath.Join(shop, "files", "pipe"), 0o600); err != nil {
			t.Skip("mkfifo:", err)
		}
		if _, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{DryRun: true}); err == nil || !strings.Contains(err.Error(), "unexpected file type") {
			t.Fatalf("dry-run accepted FIFO: %v", err)
		}
	})

	t.Run("unmapped legacy source column fails loudly", func(t *testing.T) {
		src := buildLegacy(t, "agent", 10, agentSeed)
		execOn(t, src, "ALTER TABLE agent_state ADD COLUMN extra_legacy TEXT")
		dst := filepath.Join(t.TempDir(), "agent.db")
		if _, err := UpgradeAgentDB(ctx, src, dst); err == nil || !strings.Contains(err.Error(), "extra_legacy") {
			t.Fatalf("unmapped column accepted: %v", err)
		}
		if _, statErr := os.Lstat(dst); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("destination left behind after unmapped column error")
		}
	})

	t.Run("symlink -wal rejected", func(t *testing.T) {
		src := buildLegacy(t, "agent", 10, agentSeed)
		_ = os.Remove(src + "-wal")
		if err := os.Symlink("/etc/hostname", src+"-wal"); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(t.TempDir(), "agent.db")
		if _, err := UpgradeAgentDB(ctx, src, dst); err == nil {
			t.Fatal("symlink -wal accepted")
		}
	})
}

func TestMigrateV1_RejectsEmptyAndNestedDestinationBeforeStaging(t *testing.T) {
	ctx := context.Background()

	assertNoStaging := func(t *testing.T, dir string) {
		t.Helper()
		entries, err := os.ReadDir(dir)
		if err != nil {
			t.Fatalf("readdir %s: %v", dir, err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".whosqu-migratev1-stage-") {
				t.Fatalf("staging directory %q created in %s", e.Name(), dir)
			}
		}
	}

	t.Run("empty dstHome rejected before staging", func(t *testing.T) {
		src := legacyHome(t)
		for _, bad := range []config.Home{"", "   "} {
			if _, err := UpgradeHomeOpts(ctx, src, bad, HomeOptions{}); err == nil || !strings.Contains(err.Error(), "destination home is required") {
				t.Fatalf("empty dstHome %q accepted: %v", bad, err)
			}
		}
		assertNoStaging(t, string(src))
	})

	t.Run("dstHome equal to srcHome rejected even when srcHome is empty", func(t *testing.T) {
		parent := t.TempDir()
		emptySrc := config.Home(filepath.Join(parent, "empty-src"))
		if err := os.MkdirAll(string(emptySrc), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := UpgradeHomeOpts(ctx, emptySrc, emptySrc, HomeOptions{AllowMissing: true}); err == nil || !strings.Contains(err.Error(), "equal to or inside source home") {
			t.Fatalf("dstHome == srcHome accepted: %v", err)
		}
		assertNoStaging(t, parent)
		assertNoStaging(t, string(emptySrc))
	})

	t.Run("dstHome nested under srcHome rejected before staging", func(t *testing.T) {
		src := legacyHome(t)
		nested := config.Home(filepath.Join(string(src), "sub", "v1"))
		if _, err := UpgradeHomeOpts(ctx, src, nested, HomeOptions{}); err == nil || !strings.Contains(err.Error(), "equal to or inside source home") {
			t.Fatalf("nested dstHome accepted: %v", err)
		}
		if _, statErr := os.Lstat(filepath.Join(string(src), "sub")); !errors.Is(statErr, os.ErrNotExist) {
			t.Fatalf("parent directory inside srcHome was created before rejection: %v", statErr)
		}
		assertNoStaging(t, string(src))

		// Symlinked alias resolving inside srcHome must also be rejected.
		link := filepath.Join(t.TempDir(), "src-alias")
		if err := os.Symlink(string(src), link); err != nil {
			t.Fatal(err)
		}
		if _, err := UpgradeHomeOpts(ctx, src, config.Home(filepath.Join(link, "v1")), HomeOptions{}); err == nil || !strings.Contains(err.Error(), "equal to or inside source home") {
			t.Fatalf("symlink-nested dstHome accepted: %v", err)
		}
		assertNoStaging(t, string(src))
	})

	t.Run("sibling dstHome sharing prefix is allowed", func(t *testing.T) {
		src := legacyHome(t)
		dst := config.Home(string(src) + "-v1")
		t.Cleanup(func() { _ = os.RemoveAll(string(dst)) })
		if _, err := UpgradeHomeOpts(ctx, src, dst, HomeOptions{}); err != nil {
			t.Fatalf("sibling dstHome rejected: %v", err)
		}
	})
}

func TestMigrateV1_PendingOutboxPayloadGetsTenantIDForClaim(t *testing.T) {
	ctx := context.Background()
	src := legacyHome(t)
	shopDB := filepath.Join(string(src), "agents", "shop", "agent.db")
	execOn(t, shopDB, `
INSERT INTO outbox (id, idempotency_key, channel, account, chat_id, payload_json, state, created_at) VALUES
  ('legacy-1', 'k-wa', 'whatsmeow', 'main', '573000000011@s.whatsapp.net',
   '{"IdempotencyKey":"k-wa","Channel":"whatsmeow","Account":"main","ChatID":"573000000011@s.whatsapp.net","Text":"synthetic wa"}', 'pending', 10),
  ('legacy-2', 'k-cloud', 'cloudapi', 'main', '573000000022',
   '{"IdempotencyKey":"k-cloud","Channel":"cloudapi","Account":"main","ChatID":"573000000022","Text":"synthetic cloud"}', 'pending', 20),
  ('legacy-3', 'k-claimed', 'cloudapi', 'main', '573000000033',
   '{"IdempotencyKey":"k-claimed","TenantID":"","Channel":"cloudapi","Account":"main","ChatID":"573000000033","Text":"synthetic claimed"}', 'claimed', 30),
  ('legacy-4', 'k-foreign', 'cloudapi', 'main', '573000000044',
   '{"IdempotencyKey":"k-foreign","TenantID":"other-tenant","Channel":"cloudapi","Account":"main","ChatID":"573000000044","Text":"foreign"}', 'pending', 40),
  ('legacy-5', 'k-sent', 'cloudapi', 'main', '573000000055',
   '{"IdempotencyKey":"k-sent","Channel":"cloudapi","Account":"main","ChatID":"573000000055","Text":"already sent"}', 'sent', 50);
`)

	dst := config.Home(filepath.Join(t.TempDir(), "new"))
	if _, err := UpgradeHome(ctx, src, dst); err != nil {
		t.Fatalf("UpgradeHome: %v", err)
	}

	db := openNew(t, filepath.Join(string(dst), "agents", "shop", "agent.db"))
	ob, err := outbox.New(db, "shop")
	if err != nil {
		t.Fatal(err)
	}
	if err := ob.Recover(ctx); err != nil {
		t.Fatalf("outbox.Recover: %v", err)
	}
	items, err := ob.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("outbox.Claim: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("claimed %d items, want 3: %+v", len(items), items)
	}
	byKey := map[string]core.OutboundMessage{}
	for _, it := range items {
		byKey[it.Message.IdempotencyKey] = it.Message
	}
	for key, wantChan := range map[string]string{
		"k-wa":      "wa-bridge",
		"k-cloud":   "cloudapi",
		"k-claimed": "cloudapi",
	} {
		msg, ok := byKey[key]
		if !ok {
			t.Fatalf("expected %s to be claimed, got keys %+v", key, byKey)
		}
		if msg.TenantID != "shop" {
			t.Errorf("%s TenantID = %q, want shop", key, msg.TenantID)
		}
		if msg.Channel != wantChan {
			t.Errorf("%s Channel = %q, want %q", key, msg.Channel, wantChan)
		}
	}

	// Foreign-tenant payload must NOT be hijacked into shop and must be dead-lettered on Claim.
	if n := count(t, db, "SELECT count(*) FROM outbox WHERE idempotency_key = 'k-foreign' AND state = 'dead'"); n != 1 {
		t.Fatalf("foreign-tenant outbox row should be dead-lettered, count=%d", n)
	}
	// Terminal sent row remains untouched without TenantID backfill.
	var sentPayload string
	if err := db.QueryRow("SELECT payload_json FROM outbox WHERE idempotency_key = 'k-sent' AND state = 'sent'").Scan(&sentPayload); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sentPayload, "TenantID") {
		t.Fatalf("sent outbox row should not have been rewritten: %s", sentPayload)
	}
}

func TestNormalizeMessagePartsTrust(t *testing.T) {
	raw := `[{"kind":"text","text":"hola","trust":1},{"kind":"tool_result","trust":4,"tool_result":{"call_id":"c1","content":"ok","trust":0}},{"kind":"text","text":"bad","trust":99}]`
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	var parts []map[string]any
	if err := dec.Decode(&parts); err != nil {
		t.Fatal(err)
	}
	if !normalizeTrustInSlice(parts) {
		t.Fatal("expected normalization change")
	}
	encoded, err := json.Marshal(parts)
	if err != nil {
		t.Fatal(err)
	}
	var got []core.Part
	if err := json.Unmarshal(encoded, &got); err != nil {
		t.Fatalf("unmarshal []core.Part failed: %v (json=%s)", err, string(encoded))
	}
	if got[0].Trust != core.TrustCustomer {
		t.Fatalf("part[0].Trust = %v, want customer", got[0].Trust)
	}
	if got[1].Trust != core.TrustSystem || got[1].ToolResult == nil || got[1].ToolResult.Trust != core.TrustUntrusted {
		t.Fatalf("part[1] = %+v, want system + untrusted tool_result", got[1])
	}
	if got[2].Trust != core.TrustUntrusted {
		t.Fatalf("part[2].Trust = %v, want untrusted (fail-closed)", got[2].Trust)
	}
}
