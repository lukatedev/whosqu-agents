package app

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestApp_BuildsWithExtensionsTemplatesAndBranding(t *testing.T) {
	tmp := t.TempDir()
	home := config.Home(filepath.Join(tmp, "home"))
	keyFile := filepath.Join(tmp, "master.key")
	if err := secrets.GenerateMasterKeyFile(keyFile); err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "customer"); err != nil {
		t.Fatal(err)
	}
	dir, _ := home.TenantDir("shop")
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte("name: Shop\ntimezone: UTC\nplan: starter\nprofiles:\n  customer:\n    kind: public\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	extCalled := false
	inst, err := New(
		WithHome(home),
		WithMasterKeyPath(keyFile),
		WithOffline(true),
		WithExtension(func(_ context.Context, s ext.Services) (ext.Parts, error) {
			extCalled = true
			if s.Store == nil || s.Secrets == nil || s.Branding == nil || s.Plans == nil {
				t.Error("expected all core services wired in ext.Services")
			}
			return ext.Parts{}, nil
		}),
	).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer inst.Close()

	if !extCalled {
		t.Fatal("extension was not invoked")
	}
	if _, ok := inst.Templates().Get("shop-general"); !ok {
		t.Fatal("expected embedded community template shop-general to load")
	}
	if got := inst.Engine().ListTenants(); len(got) != 1 || got[0] != core.TenantID("shop") {
		t.Fatalf("loaded tenants = %v, want [shop]", got)
	}
}
