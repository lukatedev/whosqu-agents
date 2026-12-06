package skills

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

func TestSkills_P6_HotReloadAndProfileConfinement(t *testing.T) {
	home := config.Home(t.TempDir())
	const tenant = "skills-test"
	if err := home.InitTenant(tenant, "first", "second"); err != nil {
		t.Fatal(err)
	}
	profile, err := home.ProfileDir(tenant, "first")
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(profile, "skills", "greet")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "SKILL.md")
	write := func(description, body string) {
		t.Helper()
		if err := os.WriteFile(file, []byte("---\nname: greet\ndescription: "+description+"\n---\n"+body+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	library := New(home, tenant)
	for _, version := range []struct{ description, body string }{{"Initial description", "Initial instructions"}, {"Revised description", "Revised instructions"}} {
		write(version.description, version.body)
		index, err := library.Index("first")
		if err != nil || len(index) != 1 || index[0].Description != version.description || index[0].Body != "" {
			t.Fatalf("index did not reload: %+v %v", index, err)
		}
		loaded, err := library.Load("first", "greet")
		if err != nil || loaded.Body != version.body {
			t.Fatalf("body did not reload: %+v %v", loaded, err)
		}
	}
	other, err := home.ProfileDir(tenant, "second")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(dir, filepath.Join(other, "skills", "greet")); err != nil {
		t.Fatal(err)
	}
	if _, err := library.Load("second", "greet"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("profile could load another profile's skill: %v", err)
	}
	if err := os.Remove(file); err != nil {
		t.Fatal(err)
	}
	if _, err := library.Load("first", "greet"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed skill is still available: %v", err)
	}
}
