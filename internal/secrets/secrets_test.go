package secrets

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func newVaults(t *testing.T, tenants ...core.TenantID) (*Vaults, config.Home) {
	t.Helper()
	home := config.Home(filepath.Join(t.TempDir(), "home"))
	if err := os.MkdirAll(string(home), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	for _, id := range tenants {
		if err := home.InitTenant(id); err != nil {
			t.Fatal(err)
		}
	}
	keyPath := filepath.Join(t.TempDir(), "master.key") // outside the home
	if err := GenerateMasterKeyFile(keyPath); err != nil {
		t.Fatal(err)
	}
	key, err := LoadMasterKey(keyPath, home)
	if err != nil {
		t.Fatal(err)
	}
	v, err := New(home, key)
	if err != nil {
		t.Fatal(err)
	}
	return v, home
}

// Security Test #1.
func TestTenantSecretsIsolation_CannotReadForeignOrOperatorSecret(t *testing.T) {
	ctx := context.Background()
	v, home := newVaults(t, "tenant-a", "tenant-b")
	const (
		aKey       = "a-provider-key-0001"
		bKey       = "b-provider-key-0002"
		opKey      = "operator-key-0003"
		sharedName = "PROVIDER_KEY"
	)
	must(t, v.Set(ctx, "tenant-a", "A_ONLY", aKey))
	must(t, v.Set(ctx, "tenant-b", "B_ONLY", bKey))
	must(t, v.Set(ctx, "tenant-b", sharedName, bKey))
	must(t, v.SetOperator(ctx, "OPERATOR_GEMINI", opKey))

	// A cannot read B's ref, under any purpose.
	for _, p := range []ext.SecretPurpose{ext.PurposeProviderBuiltin, ext.PurposeProviderCustom, ext.PurposeChannel, ext.PurposeMCP} {
		if got, err := v.SecretFor(ctx, "tenant-a", p, "B_ONLY"); !errors.Is(err, ErrNotFound) || got != "" {
			t.Errorf("tenant-a reads B_ONLY (%s): %q, %v", p, got, err)
		}
		if got, err := v.SecretFor(ctx, "tenant-a", p, sharedName); !errors.Is(err, ErrNotFound) || got != "" {
			t.Errorf("tenant-a reads B's %s (%s): %q, %v", sharedName, p, got, err)
		}
	}
	// Operator secrets: only for built-in providers (custom base_url, channels, MCP get nothing).
	if got, err := v.SecretFor(ctx, "tenant-a", ext.PurposeProviderBuiltin, "OPERATOR_GEMINI"); err != nil || got != opKey {
		t.Fatalf("builtin operator secret: %q, %v", got, err)
	}
	for _, p := range []ext.SecretPurpose{ext.PurposeProviderCustom, ext.PurposeChannel, ext.PurposeMCP} {
		if got, err := v.SecretFor(ctx, "tenant-a", p, "OPERATOR_GEMINI"); !errors.Is(err, ErrNotFound) || got != "" {
			t.Errorf("operator secret leaked to purpose %s: %q, %v", p, got, err)
		}
	}
	// A tenant's own secret shadows the operator one for the same name.
	must(t, v.Set(ctx, "tenant-a", "OPERATOR_GEMINI", aKey))
	if got, _ := v.SecretFor(ctx, "tenant-a", ext.PurposeProviderBuiltin, "OPERATOR_GEMINI"); got != aKey {
		t.Fatalf("tenant secret did not take precedence: %q", got)
	}
	if got, err := v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "A_ONLY"); err != nil || got != aKey {
		t.Fatalf("own secret: %q, %v", got, err)
	}
	if _, err := v.SecretFor(ctx, "tenant-a", "bogus", "A_ONLY"); !errors.Is(err, ErrForbidden) {
		t.Fatalf("unknown purpose: %v", err)
	}
	if _, err := v.SecretFor(ctx, "../tenant-b", ext.PurposeMCP, "B_ONLY"); err == nil {
		t.Fatal("invalid tenant id accepted")
	}
	if _, err := v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "../../etc/passwd"); err == nil {
		t.Fatal("invalid ref accepted")
	}

	// Moving B's vault into A's directory fails the tenant-bound verification.
	bVault, _ := home.TenantVault("tenant-b")
	aVault, _ := home.TenantVault("tenant-a")
	data, err := os.ReadFile(bVault)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(aVault, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "B_ONLY"); !errors.Is(err, ErrVault) || got != "" {
		t.Fatalf("transplanted vault opened: %q, %v", got, err)
	}
	if _, err := v.Refs(ctx, "tenant-a"); !errors.Is(err, ErrVault) {
		t.Fatalf("Refs on transplanted vault: %v", err)
	}

	// Values never reach disk in plaintext.
	for _, p := range []string{aVault, bVault, home.OperatorVault()} {
		raw, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, secret := range []string{aKey, bKey, opKey} {
			if bytes.Contains(raw, []byte(secret)) {
				t.Errorf("%s holds a plaintext secret", p)
			}
		}
		if info, _ := os.Stat(p); info.Mode().Perm() != 0o600 {
			t.Errorf("%s mode %o", p, info.Mode().Perm())
		}
	}
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func TestVault_WrongMasterKeyAndSymlinkedVaultFailClosed(t *testing.T) {
	ctx := context.Background()
	v, home := newVaults(t, "tenant-a")
	must(t, v.Set(ctx, "tenant-a", "K", "value-123456"))

	other := filepath.Join(t.TempDir(), "other.key")
	must(t, GenerateMasterKeyFile(other))
	key2, err := LoadMasterKey(other, home)
	must(t, err)
	v2, _ := New(home, key2)
	if _, err := v2.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "K"); !errors.Is(err, ErrVault) {
		t.Fatalf("wrong master key: %v", err)
	}

	// A symlink at secrets.age pointing outside the tenant directory is refused.
	vault, _ := home.TenantVault("tenant-a")
	outside := filepath.Join(t.TempDir(), "elsewhere.age")
	data, _ := os.ReadFile(vault)
	must(t, os.WriteFile(outside, data, 0o600))
	must(t, os.Remove(vault))
	must(t, os.Symlink(outside, vault))
	if _, err := v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "K"); !errors.Is(err, ErrVault) {
		t.Fatalf("symlinked vault: %v", err)
	}
	// A vault with loose permissions is refused.
	must(t, os.Remove(vault))
	must(t, os.WriteFile(vault, data, 0o644))
	if _, err := v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "K"); !errors.Is(err, ErrVault) {
		t.Fatalf("world-readable vault: %v", err)
	}
}

func TestMasterKey_RejectsLooseModesInsideHomeAndGarbage(t *testing.T) {
	home := config.Home(t.TempDir())
	dir := t.TempDir()

	inside := filepath.Join(string(home), "master.key")
	must(t, GenerateMasterKeyFile(inside))
	if _, err := LoadMasterKey(inside, home); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("key inside the home accepted: %v", err)
	}
	if _, err := LoadMasterKey(inside, ""); err != nil {
		t.Fatalf("key without a home check: %v", err)
	}
	// A symlink from outside into the home is still "inside".
	link := filepath.Join(dir, "link.key")
	must(t, os.Symlink(inside, link))
	if _, err := LoadMasterKey(link, home); err == nil {
		t.Fatal("symlinked key accepted")
	}

	loose := filepath.Join(dir, "loose.key")
	must(t, os.WriteFile(loose, []byte(strings.Repeat("ab", 32)), 0o644))
	if _, err := LoadMasterKey(loose, home); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("0644 key accepted: %v", err)
	}
	short := filepath.Join(dir, "short.key")
	must(t, os.WriteFile(short, []byte("abcd"), 0o600))
	if _, err := LoadMasterKey(short, home); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("short key accepted: %v", err)
	}
	if _, err := LoadMasterKey(filepath.Join(dir, "missing"), home); !errors.Is(err, ErrInvalidKey) {
		t.Fatalf("missing key: %v", err)
	}
	if err := GenerateMasterKeyFile(inside); err == nil {
		t.Fatal("existing key file overwritten")
	}
	t.Setenv("WHOSQU_MASTER_KEY_FILE", "")
	t.Setenv("CREDENTIALS_DIRECTORY", "/run/creds")
	if got := MasterKeyPath(); got != "/run/creds/whosqu-master-key" {
		t.Fatal(got)
	}
	t.Setenv("WHOSQU_MASTER_KEY_FILE", "/etc/key")
	if got := MasterKeyPath(); got != "/etc/key" {
		t.Fatal(got)
	}
}

func TestRedactor_OnlyRegisteredValuesOfThatTenant(t *testing.T) {
	ctx := context.Background()
	v, _ := newVaults(t, "tenant-a", "tenant-b")
	must(t, v.Set(ctx, "tenant-a", "K", "alpha-secret-value"))
	must(t, v.Set(ctx, "tenant-b", "K", "bravo-secret-value"))
	redA, redB := v.Redactor("tenant-a"), v.Redactor("tenant-b")
	text := "x alpha-secret-value y bravo-secret-value z"
	if got := redA(text); strings.Contains(got, "alpha-secret") || !strings.Contains(got, "bravo-secret-value") {
		t.Fatalf("tenant-a redactor: %q", got)
	}
	if got := redB(text); strings.Contains(got, "bravo-secret") || !strings.Contains(got, "alpha-secret-value") {
		t.Fatalf("tenant-b redactor: %q", got)
	}
	// A failed lookup registers nothing.
	_, _ = v.SecretFor(ctx, "tenant-a", ext.PurposeMCP, "B_MISSING")
	if got := redA("plain text 123456"); got != "plain text 123456" {
		t.Fatal(got)
	}
}

func TestVault_ConcurrentWritersDoNotLoseUpdates(t *testing.T) {
	ctx := context.Background()
	v, _ := newVaults(t, "tenant-a")
	var wg sync.WaitGroup
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := v.Set(ctx, "tenant-a", fmt.Sprintf("KEY_%d", i), fmt.Sprintf("value-%06d", i)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	wg.Wait()
	refs, err := v.Refs(ctx, "tenant-a")
	must(t, err)
	if len(refs) != 12 {
		t.Fatalf("lost updates: %v", refs)
	}
	must(t, v.Delete(ctx, "tenant-a", "KEY_0"))
	must(t, v.Delete(ctx, "tenant-a", "NOPE"))
	if refs, _ = v.Refs(ctx, "tenant-a"); len(refs) != 11 {
		t.Fatalf("delete: %v", refs)
	}
	if err := v.Set(ctx, "tenant-a", "bad name", "x"); err == nil {
		t.Fatal("invalid ref name stored")
	}
	if err := v.Set(ctx, "missing-tenant", "K", "value-123456"); err == nil {
		t.Fatal("secret stored for a tenant without a directory")
	}
	entries, _ := os.ReadDir(filepath.Join(string(v.home), "agents", "tenant-a"))
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".tmp") {
			t.Errorf("leftover temp file %s", e.Name())
		}
	}
}

func TestCause_NeverNil(t *testing.T) {
	if cause(errors.New("plain")) == nil {
		t.Fatal("cause of a plain error is nil")
	}
	_, err := os.Open(filepath.Join(t.TempDir(), "missing"))
	if c := cause(err); c == nil || !errors.Is(c, fs.ErrNotExist) || strings.Contains(c.Error(), "missing") {
		t.Fatalf("cause = %v", c)
	}
}

func TestLock_BoundedByContext(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	unlock, err := lock(context.Background(), root, "x.age")
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err = lock(ctx, root, "x.age")
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, ErrVault) {
		t.Fatalf("second lock: %v", err)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("lock ignored the context")
	}
}

func TestGenerateMasterKeyFile_RefusesExistingAndKeepsIt(t *testing.T) {
	p := filepath.Join(t.TempDir(), "k")
	if err := GenerateMasterKeyFile(p); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(p)
	if err := GenerateMasterKeyFile(p); err == nil {
		t.Fatal("overwrote existing key")
	}
	if after, _ := os.ReadFile(p); string(after) != string(before) {
		t.Fatal("existing key changed")
	}
}
