package secrets

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func writeEnv(t *testing.T, content string, mode os.FileMode) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "op.env")
	if err := os.WriteFile(p, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(p, mode); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestOperatorEnvFile_AllowlistsOnlyKnownKeys(t *testing.T) {
	p := writeEnv(t, "# c\nexport GOOGLE_API_KEY='google-fixture-1'\nGEMINI_API_KEY=\"gemini-fixture-2\"\nOTHER_SECRET=nope-fixture\n", 0o600)
	m, err := LoadEnvFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || m["OPERATOR_GEMINI"] != "gemini-fixture-2" {
		t.Fatalf("got %d entries; want only OPERATOR_GEMINI from GEMINI_API_KEY", len(m))
	}
}

func TestOperatorEnvFile_RejectsUnsafeFilesWithoutLeakingContent(t *testing.T) {
	secret := "leak-fixture-value"
	if _, err := LoadEnvFile(writeEnv(t, "GEMINI_API_KEY="+secret+"\n", 0o640)); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("group-readable file must be rejected without content: %v", err)
	}
	if _, err := LoadEnvFile(writeEnv(t, "GEMINI_API_KEY="+secret+"\n", 0o644)); err == nil {
		t.Fatal("world-readable file accepted")
	}
	good := writeEnv(t, "GEMINI_API_KEY="+secret+"\n", 0o600)
	link := filepath.Join(t.TempDir(), "link.env")
	if err := os.Symlink(good, link); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadEnvFile(link); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("symlink must be rejected: %v", err)
	}
	if _, err := LoadEnvFile(t.TempDir()); err == nil {
		t.Fatal("directory accepted")
	}
	if _, err := LoadEnvFile(writeEnv(t, "not a pair "+secret+"\n", 0o600)); err == nil || strings.Contains(err.Error(), secret) {
		t.Fatalf("malformed line: %v", err)
	}
}

func TestOperatorEnvFile_FallbackIsReadOnlyBuiltinOnlyAndVaultWins(t *testing.T) {
	v, _ := newVaults(t, "shop")
	ctx := context.Background()
	v.SetOperatorFallback(map[string]string{"OPERATOR_GEMINI": "fallback-fixture"})
	got, err := v.SecretFor(ctx, "shop", ext.PurposeProviderBuiltin, "OPERATOR_GEMINI")
	if err != nil || got != "fallback-fixture" {
		t.Fatalf("fallback not used: %v", err)
	}
	if _, err := v.SecretFor(ctx, "shop", ext.PurposeChannel, "OPERATOR_GEMINI"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("fallback leaked to another purpose: %v", err)
	}
	if refs, _ := v.OperatorRefs(ctx); len(refs) != 0 {
		t.Fatalf("fallback was written to the vault: %v", refs)
	}
	if err := v.SetOperator(ctx, "OPERATOR_GEMINI", "vault-fixture-1"); err != nil {
		t.Fatal(err)
	}
	got, _ = v.SecretFor(ctx, "shop", ext.PurposeProviderBuiltin, "OPERATOR_GEMINI")
	if got != "vault-fixture-1" {
		t.Fatal("vault must win over the fallback")
	}
	if out := v.Redactor("shop")("x " + got); strings.Contains(out, got) {
		t.Fatal("not redacted")
	}
}

func TestOperatorEnvFile_NotExportedToProcessEnvironment(t *testing.T) {
	p := writeEnv(t, "GEMINI_API_KEY=env-fixture-xyz\n", 0o600)
	if _, err := LoadEnvFile(p); err != nil {
		t.Fatal(err)
	}
	for _, e := range os.Environ() {
		if strings.Contains(e, "env-fixture-xyz") {
			t.Fatal("value exported to the process environment")
		}
	}
}
