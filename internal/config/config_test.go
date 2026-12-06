package config_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const agentYAML = `name: Tienda
timezone: America/Bogota
plan: basic
profiles:
  public:
    kind: public
    tools: [memory_search]
    models: [gemini/flash]
  owner:
    kind: owner
    tools: [memory_save, "mcp:crm:read"]
    approvers: ["owner-1"]
    thinking: low
`

func write(t *testing.T, path, body string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func newHome(t *testing.T, tenants ...core.TenantID) config.Home {
	t.Helper()
	h := config.Home(t.TempDir())
	if err := h.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range tenants {
		if err := h.InitTenant(id, "public", "owner"); err != nil {
			t.Fatal(err)
		}
		dir, _ := h.TenantDir(id)
		write(t, filepath.Join(dir, "agent.yaml"), agentYAML)
	}
	return h
}

// Security Test #3.
func TestTenantPathConfinement_SymlinkAndTraversalBlocked(t *testing.T) {
	h := newHome(t, "tenant-a", "tenant-b")
	a, _ := h.TenantDir("tenant-a")
	b, _ := h.TenantDir("tenant-b")
	write(t, filepath.Join(b, "agent.yaml"), strings.Replace(agentYAML, "Tienda", "Foreign", 1))
	write(t, filepath.Join(b, "profiles", "public", "persona.md"), "foreign persona")
	write(t, filepath.Join(string(h), "vault.age"), "operator vault")
	write(t, filepath.Join(b, "files", "x.txt"), "x")

	// Symlinks inside tenant-a pointing at tenant-b and at the home.
	for _, l := range []struct{ name, target string }{
		{"agent.yaml", "../tenant-b/agent.yaml"},
		{"rules.md", "../../vault.age"},
		{"profiles/public/persona.md", "../../../tenant-b/profiles/public/persona.md"},
		{"business.json", "/etc/hostname"},
	} {
		p := filepath.Join(a, l.name)
		_ = os.Remove(p)
		if err := os.Symlink(l.target, p); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.LoadAgent("tenant-a"); err == nil {
		t.Error("LoadAgent followed a symlink out of the tenant directory")
	}
	if _, err := h.Instructions("tenant-a", "public"); err == nil {
		t.Error("Instructions followed a symlink out of the tenant directory")
	}
	if _, err := h.Business("tenant-a"); err == nil || !errors.Is(err, config.ErrPathEscape) {
		t.Errorf("Business followed a symlink: %v", err)
	}
	// Traversal and absolute paths, for files and for directories (outbound.files.dirs style).
	for _, rel := range []string{"../tenant-b/agent.yaml", "../../vault.age", "/etc/passwd", "files/../../tenant-b/files", "", "a\x00b"} {
		if _, err := h.ReadTenantFile("tenant-a", rel); !errors.Is(err, config.ErrPathEscape) {
			t.Errorf("ReadTenantFile(%q) = %v, want ErrPathEscape", rel, err)
		}
	}
	for _, rel := range []string{"../tenant-b/files", "/etc", ".."} {
		if r, err := h.TenantSubRoot("tenant-a", rel); err == nil {
			r.Close()
			t.Errorf("TenantSubRoot(%q) succeeded", rel)
		}
	}
	// A symlinked directory leading to tenant-b fails closed.
	if err := os.Symlink("../tenant-b/files", filepath.Join(a, "shared")); err != nil {
		t.Fatal(err)
	}
	if r, err := h.TenantSubRoot("tenant-a", "shared"); err == nil {
		r.Close()
		t.Error("TenantSubRoot followed a symlink to another tenant")
	}
	// A legitimate subdirectory works and cannot be escaped through the returned root.
	r, err := h.TenantSubRoot("tenant-a", "files")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err := r.Open("../../tenant-b/files/x.txt"); err == nil {
		t.Error("sub root allows traversal")
	}
	// A symlinked tenant directory is refused outright.
	if err := os.Symlink(b, filepath.Join(string(h), "agents", "evil")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.OpenTenantRoot("evil"); err == nil {
		t.Error("symlinked tenant directory accepted")
	}
	if _, err := h.TenantDir("../tenant-b"); !errors.Is(err, config.ErrInvalidID) {
		t.Errorf("TenantDir traversal: %v", err)
	}
	// store.Open refuses a symlinked agent.db.
	real := filepath.Join(b, "agent.db")
	write(t, real, "")
	if err := os.Symlink("../tenant-b/agent.db", filepath.Join(a, "agent.db")); err != nil {
		t.Fatal(err)
	}
	if db, err := store.Open(context.Background(), filepath.Join(a, "agent.db"), migrations.KindAgent); err == nil {
		db.Close()
		t.Error("store.Open followed a symlinked agent.db")
	}
}

func TestParseAgent_StrictValidation(t *testing.T) {
	a, err := config.ParseAgent("shop", []byte(agentYAML))
	if err != nil {
		t.Fatal(err)
	}
	if len(a.Profiles) != 2 || a.Profiles[0].ID != "owner" || a.Profiles[1].Kind != core.ProfilePublic {
		t.Fatalf("%+v", a.Profiles)
	}
	if a.Profiles[1].OwnerReservePercent != 25 || a.Profiles[0].Thinking != "low" || a.Tenant.Timezone != "America/Bogota" {
		t.Fatalf("defaults wrong: %+v", a)
	}
	for name, bad := range map[string]string{
		"unknown field":  agentYAML + "bogus: 1\n",
		"bad kind":       strings.Replace(agentYAML, "kind: public", "kind: god", 1),
		"bad zone":       strings.Replace(agentYAML, "America/Bogota", "Mars/Base", 1),
		"bad model":      strings.Replace(agentYAML, "gemini/flash", "not a model", 1),
		"bad tool":       strings.Replace(agentYAML, "memory_search", "Bad Tool", 1),
		"bad thinking":   strings.Replace(agentYAML, "thinking: low", "thinking: max", 1),
		"bidi":           strings.Replace(agentYAML, "Tienda", "Tien\u202eda", 1),
		"no profiles":    "name: x\n",
		"two docs":       agentYAML + "---\nname: y\n",
		"bad profile id": strings.Replace(agentYAML, "  owner:", "  Own..er:", 1),
	} {
		if _, err := config.ParseAgent("shop", []byte(bad)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := config.ParseAgent("Bad Id", []byte(agentYAML)); err == nil {
		t.Error("bad tenant id accepted")
	}
}

func TestCheckTextAndBusinessNeutralization(t *testing.T) {
	for _, bad := range []string{"a\u202eb", "a\u2028b", "a\u0085b", "a\u2066b", "a\x00b", "a\xffb", "a\ufeffb"} {
		if err := config.CheckText(bad); !errors.Is(err, config.ErrHostileText) {
			t.Errorf("CheckText(%q) = %v", bad, err)
		}
	}
	if err := config.CheckText("línea uno\nlínea dos\t😀"); err != nil {
		t.Error(err)
	}
	b := config.DefaultBusiness()
	b.Name = "Tienda"
	b.Description = "hola\u202e"
	if err := b.Validate(); err == nil {
		t.Error("BiDi in description accepted")
	}
	b.Description = "# Titulo falso\n- item\n1. uno\n```code"
	if err := b.Validate(); err != nil {
		t.Fatal(err)
	}
	md := b.Markdown()
	for _, forged := range []string{"\n# Titulo", "\n- item", "\n1. uno", "\n```"} {
		if strings.Contains(md, forged) {
			t.Errorf("markdown structure forged: %q", forged)
		}
	}
}

// Feature: hot reload of profiles and prompts.
func TestConfigHotReload_SwapsProfilesAndPromptsAtomically(t *testing.T) {
	h := newHome(t, "tenant-a", "tenant-b")
	a, _ := h.TenantDir("tenant-a")
	b, _ := h.TenantDir("tenant-b")
	write(t, filepath.Join(a, "profiles", "public", "persona.md"), "persona v1")
	write(t, filepath.Join(string(h), "global", "rules.md"), "global v1")

	l, err := config.NewLoader(h)
	if err != nil {
		t.Fatal(err)
	}
	s1 := l.Current()
	pc, ok := s1.Profile("tenant-a", "public")
	if !ok || pc.Instructions.Persona != "persona v1" || pc.Instructions.GlobalRules != "global v1" {
		t.Fatalf("v1: %+v %v", pc, ok)
	}
	pc.Profile.Tools[0] = "mutated" // callers get copies
	if again, _ := s1.Profile("tenant-a", "public"); again.Profile.Tools[0] != "memory_search" {
		t.Fatal("snapshot was mutated through a returned profile")
	}

	// New profiles and prompts for tenant-a; a broken file for tenant-b.
	write(t, filepath.Join(a, "agent.yaml"), strings.Replace(agentYAML, "tools: [memory_search]", "tools: [memory_search, kb_read]", 1))
	write(t, filepath.Join(a, "profiles", "public", "persona.md"), "persona v2")
	write(t, filepath.Join(b, "agent.yaml"), "name: [broken")
	s2, err := l.Reload(context.Background())
	if err == nil || !strings.Contains(err.Error(), "tenant-b") {
		t.Fatalf("reload error = %v, want tenant-b failure", err)
	}
	if s2 == s1 || s2.Version <= s1.Version || l.Current() != s2 {
		t.Fatal("snapshot not swapped")
	}
	pa, _ := s2.Profile("tenant-a", "public")
	if pa.Instructions.Persona != "persona v2" || len(pa.Profile.Tools) != 2 {
		t.Fatalf("tenant-a not reloaded together: %+v", pa)
	}
	if pb, ok := s2.Profile("tenant-b", "public"); !ok || pb.Profile.Tools[0] != "memory_search" {
		t.Fatalf("tenant-b must keep its last good config: %+v %v", pb, ok)
	}
	// The old snapshot a reader still holds is untouched.
	if old, _ := s1.Profile("tenant-a", "public"); old.Instructions.Persona != "persona v1" || len(old.Profile.Tools) != 1 {
		t.Fatalf("old snapshot changed: %+v", old)
	}
	// A bad persona (BiDi) keeps the previous version of that tenant: profiles and prompt stay a pair.
	write(t, filepath.Join(a, "profiles", "public", "persona.md"), "evil\u202e")
	write(t, filepath.Join(a, "agent.yaml"), strings.Replace(agentYAML, "tools: [memory_search]", "tools: [other_tool]", 1))
	s3, err := l.Reload(context.Background())
	if err == nil {
		t.Fatal("hostile persona accepted")
	}
	if p3, _ := s3.Profile("tenant-a", "public"); p3.Instructions.Persona != "persona v2" || len(p3.Profile.Tools) != 2 {
		t.Fatalf("partial swap: %+v", p3)
	}
	// Removing a tenant directory removes it from the next snapshot.
	if err := os.RemoveAll(b); err != nil {
		t.Fatal(err)
	}
	s4, _ := l.Reload(context.Background())
	if _, ok := s4.Tenants["tenant-b"]; ok {
		t.Fatal("removed tenant still served")
	}
}

func TestConfigHotReload_SIGHUP(t *testing.T) {
	h := newHome(t, "tenant-a")
	l, err := config.NewLoader(h)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan *config.Snapshot, 1)
	l.OnReload = func(s *config.Snapshot, err error) { done <- s }
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	l.Watch(ctx) // handler is registered when Watch returns: a single SIGHUP is enough
	a, _ := h.TenantDir("tenant-a")
	write(t, filepath.Join(a, "profiles", "owner", "persona.md"), "after hup")
	if err := syscall.Kill(os.Getpid(), syscall.SIGHUP); err != nil {
		t.Fatal(err)
	}
	select {
	case s := <-done:
		if pc, _ := s.Profile("tenant-a", "owner"); pc.Instructions.Persona != "after hup" {
			t.Fatalf("persona = %q", pc.Instructions.Persona)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SIGHUP did not reload")
	}
}

func TestReload_MissingAgentsDirAfterLoadKeepsSnapshot(t *testing.T) {
	h := newHome(t, "tenant-a")
	l, err := config.NewLoader(h)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(string(h), "agents")); err != nil {
		t.Fatal(err)
	}
	snap, err := l.Reload(context.Background())
	if err == nil {
		t.Fatal("missing agents dir after a good load must be an error")
	}
	if _, ok := snap.Tenants["tenant-a"]; !ok || len(l.Current().Tenants) != 1 {
		t.Fatal("previous snapshot must be kept")
	}
}

func TestReload_FailedTenantMarkedStale(t *testing.T) {
	h := newHome(t, "tenant-a")
	l, err := config.NewLoader(h)
	if err != nil {
		t.Fatal(err)
	}
	a, _ := h.TenantDir("tenant-a")
	write(t, filepath.Join(a, "profiles", "owner", "persona.md"), "evil\u202e")
	snap, err := l.Reload(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	tc := snap.Tenants["tenant-a"]
	if !tc.Stale || tc.LoadErr == "" {
		t.Fatalf("stale marker missing: %+v", tc)
	}
	write(t, filepath.Join(a, "profiles", "owner", "persona.md"), "fine")
	snap, err = l.Reload(context.Background())
	if err != nil || snap.Tenants["tenant-a"].Stale {
		t.Fatalf("stale marker must clear after a good reload: %v", err)
	}
}
