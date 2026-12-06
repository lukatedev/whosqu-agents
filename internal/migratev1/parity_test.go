package migratev1

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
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
