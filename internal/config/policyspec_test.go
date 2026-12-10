package config_test

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

func TestPolicySpec_InvalidFileFailsClosedOnReload(t *testing.T) {
	h := newHome(t, "tenant-a")
	a, _ := h.TenantDir("tenant-a")
	pf := filepath.Join(a, "profiles", "public", "policy.yaml")

	l, err := config.NewLoader(h)
	if err != nil {
		t.Fatal(err)
	}
	if pc, _ := l.Current().Profile("tenant-a", "public"); pc.Policy != nil || pc.PolicyErr != "" {
		t.Fatalf("absent file must be the permissive default: %+v", pc)
	}

	write(t, pf, "version: 2\ndefault_decision: deny\n")
	snap, err := l.Reload(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pc, _ := snap.Profile("tenant-a", "public"); pc.Policy == nil || pc.PolicyErr != "" {
		t.Fatalf("valid file not loaded: %+v", pc)
	}

	// Unknown field: the reload reports it and the profile is deny-all, not the previous spec.
	write(t, pf, "version: 2\ndefault_decision: allow\nsurprise: true\n")
	snap, err = l.Reload(context.Background())
	if err == nil {
		t.Fatal("invalid policy.yaml must be surfaced by Reload")
	}
	pc, ok := snap.Profile("tenant-a", "public")
	if !ok || pc.Policy != nil || pc.PolicyErr == "" {
		t.Fatalf("invalid file must mark the profile deny-all: %+v", pc)
	}
	if snap.Tenants["tenant-a"].Stale {
		t.Fatal("tenant must not be served stale (that could keep a permissive spec)")
	}
	if other, _ := snap.Profile("tenant-a", "owner"); other.PolicyErr != "" {
		t.Fatal("other profiles are unaffected")
	}
	if _, err := h.LoadPolicy("tenant-a", "public"); err == nil {
		t.Fatal("LoadPolicy (doctor) must report the error")
	}

	write(t, pf, "version: 2\n")
	snap, err = l.Reload(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if pc, _ := snap.Profile("tenant-a", "public"); pc.PolicyErr != "" || pc.Policy == nil {
		t.Fatalf("error must clear after a fix: %+v", pc)
	}
}
