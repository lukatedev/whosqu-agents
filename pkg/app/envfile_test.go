package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestApp_OperatorEnvFileIsReadOnlyFallbackAndUnsafeFileFailsClosed(t *testing.T) {
	tmp := t.TempDir()
	home := config.Home(filepath.Join(tmp, "home"))
	keyFile := filepath.Join(tmp, "master.key")
	if err := secrets.GenerateMasterKeyFile(keyFile); err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	envPath := filepath.Join(tmp, "op.env")
	if err := os.WriteFile(envPath, []byte("GEMINI_API_KEY=app-fixture-key\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var got ext.TenantSecretResolver
	inst, err := New(WithHome(home), WithMasterKeyPath(keyFile), WithOffline(true), WithEnvFile(envPath),
		WithExtension(func(_ context.Context, s ext.Services) (ext.Parts, error) {
			got = s.Secrets
			return ext.Parts{}, nil
		})).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err := home.InitTenant("shop", "customer"); err != nil {
		t.Fatal(err)
	}
	v, err := got.SecretFor(t.Context(), core.TenantID("shop"), ext.PurposeProviderBuiltin, "OPERATOR_GEMINI")
	if err != nil || v != "app-fixture-key" {
		t.Fatalf("fallback not wired: %v", err)
	}
	inst.Close()
	if err := os.Chmod(envPath, 0o644); err != nil {
		t.Fatal(err)
	}
	inst2, err := New(WithHome(home), WithMasterKeyPath(keyFile), WithOffline(true), WithEnvFile(envPath)).Build(t.Context())
	if err == nil {
		inst2.Close()
		t.Fatal("unsafe env file accepted")
	}
	if strings.Contains(err.Error(), "lock") {
		t.Fatalf("failed for the wrong reason: %v", err)
	}
	if strings.Contains(err.Error(), "app-fixture-key") {
		t.Fatal("error leaks the value")
	}
}
