package catmedia

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestCatMedia_P6_RejectsSymlinkAndUnknownIndexFields(t *testing.T) {
	home := config.Home(t.TempDir())
	const tenant = "catalog-test"
	if err := home.InitTenant(tenant); err != nil {
		t.Fatal(err)
	}
	base, err := home.TenantDir(tenant)
	if err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(base, Dir)
	if err := os.Mkdir(media, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "synthetic-index.yaml")
	if err := os.WriteFile(target, []byte("items: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	index := filepath.Join(media, IndexFile)
	if err := os.Symlink(target, index); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(home, tenant); !errors.Is(err, ErrIndex) {
		t.Fatalf("accepted an index symlink: %v", err)
	}
	if err := os.Remove(index); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(index, []byte("items: []\nmisspelled_field: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(home, tenant); !errors.Is(err, ErrIndex) {
		t.Fatalf("accepted an unknown field: %v", err)
	}
}

func TestCatMedia_P6_RemoveDoesNotFollowSymlinkTarget(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "owner", TenantID: "catalog-test", Kind: core.ProfileOwner}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "owner", core.TrustOwner, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	base, err := home.TenantDir(p.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(base, "keep.pdf")
	if err := os.WriteFile(target, []byte("%PDF-1.4\nSynthetic test data"), 0o600); err != nil {
		t.Fatal(err)
	}
	media := filepath.Join(base, Dir)
	if err := os.Mkdir(media, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(media, "linked.pdf")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(media, IndexFile), []byte("items:\n- id: synthetic\n  product: Example\n  kind: pdf\n  file: linked.pdf\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := Remove(home, id, "synthetic"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(link); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("catalog link was not removed: %v", err)
	}
	if _, err := os.Stat(target); err != nil {
		t.Fatalf("catalog link target was affected: %v", err)
	}
}
