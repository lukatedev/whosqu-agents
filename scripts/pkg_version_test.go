package scripts

import (
	"os/exec"
	"strings"
	"testing"
)

func TestPackageVersionSemVerMapping(t *testing.T) {
	cases := []struct{ version, format, want string }{
		{"v0.0.2-alpha.1", "deb", "0.0.2~alpha.1"},
		{"v0.0.2-alpha.1", "rpm", "0.0.2~alpha.1"},
		{"v0.0.2-alpha.1", "archlinux", "0.0.2alpha1"},
		{"1.2.3+build.7", "deb", "1.2.3"},
		{"1.2.3-rc.2+build.7", "rpm", "1.2.3~rc.2"},
		{"1.2.3", "archlinux", "1.2.3"},
	}
	for _, tc := range cases {
		t.Run(tc.version+"/"+tc.format, func(t *testing.T) {
			out, err := exec.Command("./pkg-version.sh", tc.version, tc.format).CombinedOutput()
			if err != nil || strings.TrimSpace(string(out)) != tc.want {
				t.Fatalf("got %q, %v; want %q", out, err, tc.want)
			}
		})
	}
}

func TestPackageVersionRejectsInvalidInput(t *testing.T) {
	for _, args := range [][]string{{}, {"1.2.3", "unknown"}, {"1.2", "deb"}, {"01.2.3", "deb"}, {"1.2.3-01", "rpm"}, {"1.2.3-", "archlinux"}, {"1.2.3", "deb", "extra"}} {
		if out, err := exec.Command("./pkg-version.sh", args...).CombinedOutput(); err == nil {
			t.Fatalf("accepted %q: %s", args, out)
		}
	}
}
