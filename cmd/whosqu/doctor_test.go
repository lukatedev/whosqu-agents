package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func setupHardenedHome(t *testing.T, agentYAML string) config.Home {
	t.Helper()
	home := config.Home(filepath.Join(t.TempDir(), "whosqu-home"))
	if err := os.MkdirAll(string(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "customer"); err != nil {
		t.Fatal(err)
	}
	dir, _ := home.TenantDir("shop")
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(agentYAML), 0o600); err != nil {
		t.Fatal(err)
	}
	// Create hardened engine.db and agent.db with 0600.
	edb, err := store.Open(t.Context(), home.EngineDB(), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	_ = edb.Close()
	adbPath, _ := home.TenantDB("shop")
	adb, err := store.Open(t.Context(), adbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	_ = adb.Close()
	return home
}

// Named acceptance test: whosqu doctor --security passes on a clean hardened
// home and FAILS on unsafe public tools, missing plan, loose permissions, and
// Rule-of-Two UnattendedSearch violations.
func TestDoctorSecurity_FailsOnUnsafePublicToolsMissingPlanOrLoosePerms(t *testing.T) {
	safeYAML := `name: Safe Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    tools: [kb_search, kb_read, find_media, send_media, escalate_human]
`
	t.Run("clean hardened home passes", func(t *testing.T) {
		home := setupHardenedHome(t, safeYAML)
		rep := RunDoctor(t.Context(), home, true)
		if rep.HasFailures() {
			t.Fatalf("expected clean hardened home to pass doctor --security, got failures: %+v", rep.Findings)
		}
	})

	t.Run("unsafe public tools fail", func(t *testing.T) {
		for _, badTool := range []string{"pc_exec", "send_message", "history_recent", "lead_pause", "web_fetch"} {
			badYAML := strings.Replace(safeYAML, "escalate_human", badTool, 1)
			home := setupHardenedHome(t, badYAML)
			rep := RunDoctor(t.Context(), home, true)
			if !rep.HasFailures() {
				t.Errorf("expected doctor --security to fail on public tool %q", badTool)
			}
		}
	})

	t.Run("missing plan fails", func(t *testing.T) {
		noPlanYAML := strings.Replace(safeYAML, "plan: starter\n", "", 1)
		home := setupHardenedHome(t, noPlanYAML)
		rep := RunDoctor(t.Context(), home, true)
		if !rep.HasFailures() {
			t.Fatal("expected doctor --security to fail when tenant plan is missing")
		}
	})

	t.Run("unknown plan fails", func(t *testing.T) {
		home := setupHardenedHome(t, strings.Replace(safeYAML, "plan: starter", "plan: no-such-plan", 1))
		rep := RunDoctor(t.Context(), home, true)
		if !rep.HasFailures() {
			t.Fatal("expected doctor --security to fail on an unknown plan")
		}
	})

	t.Run("invalid provider config fails", func(t *testing.T) {
		for name, rt := range map[string]string{
			"empty secret ref": "providers:\n  opencode-go: {kind: opencode-go, secretref: \"\"}\n",
			"empty kind":       "providers:\n  x: {kind: \"\", secretref: OPERATOR_X}\n",
		} {
			home := setupHardenedHome(t, safeYAML)
			dir, _ := home.TenantDir("shop")
			if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(rt), 0o600); err != nil {
				t.Fatal(err)
			}
			rep := RunDoctor(t.Context(), home, true)
			if !rep.HasFailures() {
				t.Errorf("%s: expected doctor --security to fail on invalid provider config", name)
			}
		}
		home := setupHardenedHome(t, safeYAML)
		dir, _ := home.TenantDir("shop")
		ok := "providers:\n  opencode-go: {kind: opencode-go, secretref: OPERATOR_OPENCODE_GO}\n"
		if err := os.WriteFile(filepath.Join(dir, "runtime.yaml"), []byte(ok), 0o600); err != nil {
			t.Fatal(err)
		}
		if rep := RunDoctor(t.Context(), home, true); rep.HasFailures() {
			t.Fatalf("valid built-in provider rejected: %+v", rep.Findings)
		}
	})

	t.Run("loose permissions fail", func(t *testing.T) {
		home := setupHardenedHome(t, safeYAML)
		dbPath, _ := home.TenantDB("shop")
		if err := os.Chmod(dbPath, 0o644); err != nil {
			t.Fatal(err)
		}
		rep := RunDoctor(t.Context(), home, true)
		if !rep.HasFailures() {
			t.Fatal("expected doctor --security to fail on 0644 agent.db")
		}
	})

	t.Run("unattended_search with sensitive tool fails", func(t *testing.T) {
		r2YAML := `name: Unsafe Search
timezone: UTC
plan: starter
profiles:
  staff:
    kind: staff
    tools: [memory_search, web_search]
    unattended_search: true
`
		home := setupHardenedHome(t, r2YAML)
		rep := RunDoctor(t.Context(), home, true)
		if !rep.HasFailures() {
			t.Fatal("expected doctor --security to fail on unattended_search + sensitive tool")
		}
	})

	t.Run("owner profile is exempt from rule of two with INFO line", func(t *testing.T) {
		ownerYAML := `name: Owner Search
timezone: UTC
plan: starter
profiles:
  owner:
    kind: owner
    tools: [memory_search, web_search]
    unattended_search: true
`
		home := setupHardenedHome(t, ownerYAML)
		rep := RunDoctor(t.Context(), home, true)
		for _, f := range rep.Findings {
			if f.Area == "rule_of_two" && f.Level == "fail" {
				t.Fatalf("owner profile must be exempt, got %+v", f)
			}
		}
		found := false
		for _, f := range rep.Findings {
			if f.Area == "rule_of_two" && f.Level == "info" && strings.Contains(f.Message, "shop/owner") {
				found = true
			}
		}
		if !found {
			t.Fatalf("missing INFO line naming exempted owner profile: %+v", rep.Findings)
		}
	})

	t.Run("opencode-go catalog model passes and unpriced model fails", func(t *testing.T) {
		okYAML := `name: Priced Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    models: [opencode-go/kimi-k3]
`
		home := setupHardenedHome(t, okYAML)
		if rep := RunDoctor(t.Context(), home, true); rep.HasFailures() {
			t.Fatalf("expected opencode-go/kimi-k3 to pass doctor --security, got %+v", rep.Findings)
		}
		badYAML := `name: Unpriced Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    models: [openai/nonexistent-unpriced-model]
`
		home2 := setupHardenedHome(t, badYAML)
		if rep := RunDoctor(t.Context(), home2, true); !rep.HasFailures() {
			t.Fatal("expected doctor --security to fail on unpriced model")
		}
	})
}
