package ownermedia

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
)

var jpegHead = []byte("\xff\xd8\xff\xe0\x00\x10JFIF\x00synthetic-poster")

func TestOwnerMedia_PosterFrameRunsConfinedAndReturnsJPEG(t *testing.T) {
	work := t.TempDir()
	video := []byte("\x00\x00\x00\x18ftypmp42synthetic-video")
	run := func(_ context.Context, executable string, args []string, in, workspace string) ([]byte, error) {
		data, err := os.ReadFile(in)
		if executable != "ffmpeg" || err != nil || !bytes.Equal(data, video) || filepath.Dir(filepath.Dir(in)) != filepath.Dir(workspace) ||
			slices.Index(args, "-frames:v") < 0 || args[slices.Index(args, "-format_whitelist")+1] != formatWhitelist ||
			args[slices.Index(args, "-protocol_whitelist")+1] != "file" || args[len(args)-2] != "--" ||
			filepath.Dir(args[len(args)-1]) != workspace {
			t.Fatalf("poster call not confined: %s %v in=%s ws=%s", executable, args, in, workspace)
		}
		return nil, os.WriteFile(args[len(args)-1], jpegHead, 0o600)
	}
	got, err := posterFrame(t.Context(), bytes.NewReader(video), work, run)
	if err != nil || !bytes.Equal(got, jpegHead) {
		t.Fatalf("poster = %q, %v", got, err)
	}
	if left, _ := os.ReadDir(work); len(left) != 0 {
		t.Fatalf("staging left behind: %v", left)
	}
	notJPEG := func(_ context.Context, _ string, args []string, _, _ string) ([]byte, error) {
		return nil, os.WriteFile(args[len(args)-1], []byte("<html>"), 0o600)
	}
	if _, err := posterFrame(t.Context(), bytes.NewReader(video), work, notJPEG); err == nil {
		t.Fatal("a non-JPEG poster was accepted")
	}
	failed := func(context.Context, string, []string, string, string) ([]byte, error) {
		return nil, sandbox.ErrUnavailable
	}
	if _, err := posterFrame(t.Context(), bytes.NewReader(video), work, failed); !errors.Is(err, sandbox.ErrUnavailable) {
		t.Fatalf("sandbox error lost: %v", err)
	}
}

// TestOwnerMedia_PosterFrameRealFFmpeg runs the sandboxed ffmpeg on a synthetic
// clip when ffmpeg and bubblewrap are installed.
func TestOwnerMedia_PosterFrameRealFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	if err := sandbox.Probe(t.Context()); err != nil {
		t.Skipf("sandbox unavailable: %v", err)
	}
	dir := t.TempDir()
	clip := filepath.Join(dir, "clip.mp4")
	if out, err := exec.CommandContext(t.Context(), "ffmpeg", "-hide_banner", "-loglevel", "error", "-f", "lavfi", "-i", "testsrc=size=320x240:rate=10",
		"-t", "1", "-pix_fmt", "yuv420p", "-c:v", "libx264", clip).CombinedOutput(); err != nil {
		t.Skipf("cannot build a synthetic clip: %v %s", err, out)
	}
	f, err := os.Open(clip)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := PosterFrame(t.Context(), f, dir)
	if err != nil {
		t.Fatal(err)
	}
	if http.DetectContentType(got) != "image/jpeg" {
		t.Fatalf("poster is %s", http.DetectContentType(got))
	}
}
