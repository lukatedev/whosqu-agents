package channels

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestOutbound_RejectsImageOver5MiB(t *testing.T) {
	testOutboundSizeLimit(t, "image/png", "\x89PNG\r\n\x1a\n", 5)
}

func TestOutbound_RejectsAudioOver16MiB(t *testing.T) {
	testOutboundSizeLimit(t, "audio/mpeg", "ID3", 16)
}

func TestOutbound_RejectsVideoOver16MiB(t *testing.T) {
	testOutboundSizeLimit(t, "video/mp4", "\x00\x00\x00\x18ftypmp42", 16)
}

func TestOutbound_RejectsDocumentOver50MiB(t *testing.T) {
	testOutboundSizeLimit(t, "application/pdf", "%PDF-1.4", 50)
}

func testOutboundSizeLimit(t *testing.T, mime, head string, limitMiB int64) {
	t.Helper()
	g, root := guardFor(t)
	p := filepath.Join(root, "attachment")
	write(t, p, []byte(head))
	att := core.Attachment{Path: p, MIME: mime}
	limit := limitMiB << 20
	if err := os.Truncate(p, limit); err != nil {
		t.Fatal(err)
	}
	var err error
	att.HandleToken, err = g.Sign(att)
	if err != nil {
		t.Fatalf("sign at limit: %v", err)
	}
	f, err := g.OpenOutbound(att)
	if err != nil {
		t.Fatalf("open at limit: %v", err)
	}
	f.Close()

	if err := os.Truncate(p, limit+1); err != nil {
		t.Fatal(err)
	}
	check := func(operation string, err error) {
		t.Helper()
		if !errors.Is(err, ErrPermanent) || !strings.Contains(err.Error(), "exceeds") || !strings.Contains(err.Error(), mime) {
			t.Errorf("%s one byte over limit: want permanent size error for %s, got %v", operation, mime, err)
		}
	}
	_, err = g.Sign(att)
	check("sign", err)
	f, err = g.OpenOutbound(att)
	if f != nil {
		f.Close()
	}
	check("open", err)
}

func guardFor(t *testing.T) (OutboundGuard, string) {
	t.Helper()
	root := t.TempDir()
	return OutboundGuard{Root: root, Key: bytes.Repeat([]byte{7}, 32), Tenant: "t1"}, root
}

func write(t *testing.T, p string, b []byte) {
	t.Helper()
	if err := os.WriteFile(p, b, 0o600); err != nil {
		t.Fatal(err)
	}
}

// 2.8, #5: QuickTime/ISO ftyp files and headerless MP3 are accepted; opaque
// binaries labelled audio/mp4 are not.
func TestOpenOutbound_Sniff28(t *testing.T) {
	g, root := guardFor(t)
	mov := append([]byte{0, 0, 0, 20, 'f', 't', 'y', 'p', 'q', 't', ' ', ' ', 0, 0, 0, 0, 'q', 't', ' ', ' '}, make([]byte, 64)...)
	mp3 := append([]byte{0xFF, 0xFB, 0x90, 0x64}, make([]byte, 200)...)
	sqlite := append([]byte("SQLite format 3\x00"), make([]byte, 100)...)
	cases := []struct {
		name, mime string
		data       []byte
		ok         bool
	}{
		{"a.mov", "video/mp4", mov, true},
		{"b.m4a", "audio/mp4", mov, true},
		{"c.mp3", "audio/mpeg", mp3, true},
		{"d.m4a", "audio/mp4", sqlite, false},
		{"e.mp3", "audio/mpeg", sqlite, false},
		{"f.pdf", "application/pdf", []byte("%PDF-1.4 test"), true},
		{"g.pdf", "application/pdf", sqlite, false},
	}
	for _, c := range cases {
		p := filepath.Join(root, c.name)
		write(t, p, c.data)
		att := core.Attachment{Path: p, MIME: c.mime}
		tok, err := g.Sign(att)
		if c.ok != (err == nil) {
			t.Fatalf("%s: sign err=%v", c.name, err)
		}
		att.HandleToken = tok
		f, err := g.OpenOutbound(att)
		if c.ok != (err == nil) {
			t.Fatalf("%s: open err=%v", c.name, err)
		}
		if err != nil && !errors.Is(err, ErrPermanent) {
			t.Fatalf("%s: not permanent", c.name)
		}
		if f != nil {
			f.Close()
		}
	}
}

// #5: symlinks, escapes, stale and missing tokens, and an unconfigured guard fail closed.
func TestOpenOutbound_RefusesSymlinkEscapeAndBadToken(t *testing.T) {
	g, root := guardFor(t)
	outside := t.TempDir()
	secret := filepath.Join(outside, "agent.db")
	write(t, secret, []byte("%PDF-1.4 secret"))
	link := filepath.Join(root, "link.pdf")
	if err := os.Symlink(secret, link); err != nil {
		t.Fatal(err)
	}
	if _, err := g.OpenOutbound(core.Attachment{Path: link, MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) {
		t.Fatal("symlink accepted", err)
	}
	if _, err := g.OpenOutbound(core.Attachment{Path: secret, MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) {
		t.Fatal("absolute path outside accepted", err)
	}
	if _, err := g.OpenOutbound(core.Attachment{Path: "../x.pdf", MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) {
		t.Fatal("dotdot accepted", err)
	}
	dirLink := filepath.Join(root, "dir")
	if err := os.Symlink(outside, dirLink); err != nil {
		t.Fatal(err)
	}
	if _, err := g.OpenOutbound(core.Attachment{Path: filepath.Join(dirLink, "agent.db"), MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) {
		t.Fatal("symlinked directory accepted", err)
	}
	p := filepath.Join(root, "ok.pdf")
	write(t, p, []byte("%PDF-1.4 ok"))
	att := core.Attachment{Path: p, MIME: "application/pdf"}
	if _, err := g.OpenOutbound(att); !errors.Is(err, ErrPermanent) {
		t.Fatal("missing token accepted", err)
	}
	att.HandleToken, _ = g.Sign(att)
	write(t, p, []byte("%PDF-1.4 swapped"))
	if _, err := g.OpenOutbound(att); !errors.Is(err, ErrPermanent) {
		t.Fatal("stale token accepted", err)
	}
	other := g
	other.Tenant = "t2"
	write(t, p, []byte("%PDF-1.4 ok"))
	if _, err := other.OpenOutbound(att); !errors.Is(err, ErrPermanent) {
		t.Fatal("token valid for another tenant", err)
	}
	if _, err := (OutboundGuard{}).OpenOutbound(att); !errors.Is(err, ErrPermanent) {
		t.Fatal("zero guard accepted", err)
	}
	f, err := g.OpenOutbound(att)
	if err != nil {
		t.Fatal(err)
	}
	f.Close()
}
