package outbound_test

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestOrderPDF_WriteConfinedToTenantFilesDirAndRejectsSymlinks(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	const tid core.TenantID = "tenant-pdf"
	if err := home.InitTenant(tid); err != nil {
		t.Fatal(err)
	}
	tDir, err := home.TenantDir(tid)
	if err != nil {
		t.Fatal(err)
	}
	guard := channels.OutboundGuard{Root: tDir, Key: bytes.Repeat([]byte{7}, 32), Tenant: tid}
	pdfBytes := []byte("%PDF-1.4\n1 0 obj\n<<>>\nendobj\ntrailer\n<<>>\n%%EOF\n")

	// Valid write inside files/orders succeeds and produces a sealed attachment.
	att, err := outbound.WriteTenantFile(home, tid, guard, "files/orders", "order_1.pdf", pdfBytes)
	if err != nil {
		t.Fatalf("WriteTenantFile: %v", err)
	}
	filesDir := filepath.Join(tDir, "files")
	if !strings.HasPrefix(att.Path, filesDir+string(filepath.Separator)) {
		t.Fatalf("attachment path %q escaped %q", att.Path, filesDir)
	}
	if att.MIME != "application/pdf" || att.HandleToken == "" {
		t.Fatalf("bad attachment: %+v", att)
	}
	f, err := guard.OpenOutbound(att)
	if err != nil {
		t.Fatalf("guard.OpenOutbound: %v", err)
	}
	f.Close()

	// Rejects non-files subdirs, traversal, and non-PDF content.
	for _, tc := range []struct {
		sub, name string
		data      []byte
	}{
		{"other", "a.pdf", pdfBytes},
		{"files/../other", "a.pdf", pdfBytes},
		{"files/orders", "../escape.pdf", pdfBytes},
		{"files/orders", "sub/nested.pdf", pdfBytes},
		{"files/orders", "notpdf.pdf", []byte("plain text not a pdf")},
	} {
		if _, err := outbound.WriteTenantFile(home, tid, guard, tc.sub, tc.name, tc.data); err == nil {
			t.Errorf("WriteTenantFile(%q, %q) succeeded, want error", tc.sub, tc.name)
		}
	}

	// Rejects symlinked subdirectory inside files/.
	outside := t.TempDir()
	linkDir := filepath.Join(tDir, "files", "linkdir")
	if err := os.Symlink(outside, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := outbound.WriteTenantFile(home, tid, guard, "files/linkdir", "escape.pdf", pdfBytes); !errors.Is(err, outbound.ErrDenied) {
		t.Fatalf("symlink dir: got %v, want ErrDenied", err)
	}
}

func TestOrderPDF_UniqueWritePerSendKeepsEarlierContentIntact(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	const tid core.TenantID = "tenant-uniq"
	if err := home.InitTenant(tid); err != nil {
		t.Fatal(err)
	}
	tDir, _ := home.TenantDir(tid)
	guard := channels.OutboundGuard{Root: tDir, Key: bytes.Repeat([]byte{7}, 32), Tenant: tid}
	one := []byte("%PDF-1.4\nfirst send content\n%%EOF\n")
	two := []byte("%PDF-1.4\nsecond\n%%EOF\n")
	a1, err := outbound.WriteUniqueTenantFile(home, tid, guard, "files/orders", "ord_1", ".pdf", one)
	if err != nil {
		t.Fatal(err)
	}
	a2, err := outbound.WriteUniqueTenantFile(home, tid, guard, "files/orders", "ord_1", ".pdf", two)
	if err != nil {
		t.Fatal(err)
	}
	if a1.Path == a2.Path {
		t.Fatalf("two sends share a path: %s", a1.Path)
	}
	for _, c := range []struct {
		p    string
		want []byte
	}{{a1.Path, one}, {a2.Path, two}} {
		got, err := os.ReadFile(c.p)
		if err != nil || !bytes.Equal(got, c.want) {
			t.Fatalf("%s content damaged: %v", c.p, err)
		}
	}
	if _, err := outbound.WriteUniqueTenantFile(home, tid, guard, "files/orders", "../x", ".pdf", one); err == nil {
		t.Fatal("prefix with path separator must be denied")
	}
}
