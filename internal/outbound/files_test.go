package outbound_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type okGuard struct{}

func (okGuard) Sign(core.Attachment) (string, error)             { return "token", nil }
func (okGuard) OpenOutbound(a core.Attachment) (*os.File, error) { return os.Open(a.Path) }

var pngHead = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDRsynthetic")

type fixture struct {
	files *outbound.Files
	dir   string // absolute allowed directory
	base  string // tenant directory
}

func newFixture(t *testing.T, maxBytes int64) fixture {
	t.Helper()
	const tenant = "outbound-test"
	home := config.Home(t.TempDir())
	if err := home.InitTenant(tenant); err != nil {
		t.Fatal(err)
	}
	base, err := home.TenantDir(tenant)
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(base, "files", "out")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	files, err := outbound.NewFiles(home, tenant, []string{"files/out"}, maxBytes, okGuard{})
	if err != nil {
		t.Fatal(err)
	}
	return fixture{files, dir, base}
}

func (f fixture) write(t *testing.T, name string, data []byte) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFiles_ResolvesRegularAllowedFile(t *testing.T) {
	f := newFixture(t, 1<<20)
	f.write(t, "photo.png", pngHead)
	att, err := f.files.Resolve("photo.png")
	if err != nil || att.MIME != "image/png" || att.HandleToken == "" || !strings.HasSuffix(att.Path, "files/out/photo.png") {
		t.Fatalf("regular file was not resolved and sealed: %+v %v", att, err)
	}
}

func TestFiles_RefusesSymlinkComponentFifoOversizeMIMEAndOutsidePaths(t *testing.T) {
	f := newFixture(t, 64)
	secret := filepath.Join(f.base, "secret.png")
	if err := os.WriteFile(secret, pngHead, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(secret, filepath.Join(f.dir, "link.png")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(f.base, filepath.Join(f.dir, "dirlink")); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Mkfifo(filepath.Join(f.dir, "pipe.png"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.write(t, "big.png", append(append([]byte{}, pngHead...), make([]byte, 200)...))
	f.write(t, "notes.txt", []byte("plain text, not an allowed type"))
	f.write(t, "empty.png", nil)

	cases := []struct {
		name, file string
		want       error
	}{
		{"symlink file", "link.png", outbound.ErrDenied},
		{"symlink directory component", "dirlink/secret.png", outbound.ErrDenied},
		{"fifo", "pipe.png", outbound.ErrDenied},
		{"oversize", "big.png", outbound.ErrTooLarge},
		{"empty", "empty.png", outbound.ErrTooLarge},
		{"mime not allowed", "notes.txt", outbound.ErrType},
		{"absolute outside the directories", secret, outbound.ErrDenied},
		{"absolute system file", "/etc/passwd", outbound.ErrDenied},
		{"parent traversal", "../secret.png", outbound.ErrDenied},
		{"missing", "nope.png", outbound.ErrNotFound},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if att, err := f.files.Resolve(c.file); !errors.Is(err, c.want) {
				t.Fatalf("Resolve(%q) = %+v, %v; want %v", c.file, att, err, c.want)
			}
		})
	}
}

func TestFiles_ResolveInRefusesOtherSendersAndAbsolutePaths(t *testing.T) {
	f := newFixture(t, 1<<20)
	for _, sub := range []string{"mine", "other"} {
		if err := os.MkdirAll(filepath.Join(f.dir, sub), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(f.dir, sub, "a.png"), pngHead, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.files.ResolveIn("mine", "a.png"); err != nil {
		t.Fatalf("own file refused: %v", err)
	}
	for _, name := range []string{"../other/a.png", "other/a.png", filepath.Join(f.dir, "other", "a.png")} {
		if _, err := f.files.ResolveIn("mine", name); err == nil {
			t.Fatalf("ResolveIn leaked a foreign file through %q", name)
		}
	}
}

func TestNewFiles_RejectsAbsoluteAndEscapingDirectories(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.InitTenant("outbound-test"); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"/etc", "../x", "a/../../b", ""} {
		if _, err := outbound.NewFiles(home, "outbound-test", []string{dir}, 10, okGuard{}); !errors.Is(err, outbound.ErrDenied) {
			t.Fatalf("directory %q was accepted: %v", dir, err)
		}
	}
	if _, err := outbound.NewFiles(home, "outbound-test", nil, 10, nil); !errors.Is(err, outbound.ErrDenied) {
		t.Fatal("a nil guard was accepted")
	}
}
