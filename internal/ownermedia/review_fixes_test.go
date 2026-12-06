package ownermedia

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/mcp/sandbox"
)

func wavFile(t *testing.T) (dir, path string) {
	t.Helper()
	dir = t.TempDir()
	path = filepath.Join(dir, "note.wav")
	if err := os.WriteFile(path, []byte("RIFF0000WAVEsynthetic"), 0o600); err != nil {
		t.Fatal(err)
	}
	return dir, path
}

// Review sfh #8: only a file that ffprobe refused is "unsupported".
func TestPrepare_EnvironmentFaultIsNotLabelledUnsupported(t *testing.T) {
	dir, path := wavFile(t)
	for name, fault := range map[string]error{
		"sandbox unavailable": sandbox.ErrUnavailable,
		"ffprobe missing":     exec.ErrNotFound,
		"cancelled":           context.Canceled,
	} {
		run := func(context.Context, string, []string, string, string) ([]byte, error) { return nil, fault }
		_, err := prepare(t.Context(), path, dir, run)
		if err == nil || errors.Is(err, ErrUnsupported) || !errors.Is(err, fault) {
			t.Errorf("%s: an environment fault was reported as %v", name, err)
		}
	}
}

func TestPrepare_ProbeExitErrorIsUnsupported(t *testing.T) {
	dir, path := wavFile(t)
	exit := exec.Command("sh", "-c", "echo 'invalid data found' >&2; exit 1").Run()
	var exitErr *exec.ExitError
	if !errors.As(exit, &exitErr) {
		t.Fatalf("test setup: expected an exit error, got %v", exit)
	}
	run := func(context.Context, string, []string, string, string) ([]byte, error) { return nil, exit }
	if _, err := prepare(t.Context(), path, dir, run); !errors.Is(err, ErrUnsupported) {
		t.Fatalf("a file ffprobe refused was not unsupported: %v", err)
	}
}

// Review sfh #14: audio or video without a duration is an error, not Seconds 0.
func TestPrepare_MissingDurationIsAnError(t *testing.T) {
	dir, path := wavFile(t)
	for _, probe := range []string{
		`{"format":{"format_name":"wav"},"streams":[{"codec_type":"audio","codec_name":"pcm_s16le"}]}`,
		`{"format":{"format_name":"wav","duration":"garbled"},"streams":[{"codec_type":"audio","codec_name":"pcm_s16le"}]}`,
		`{"format":{"format_name":"wav","duration":"0"},"streams":[{"codec_type":"audio","codec_name":"pcm_s16le"}]}`,
	} {
		run := func(_ context.Context, executable string, _ []string, _, _ string) ([]byte, error) {
			if executable != "ffprobe" {
				t.Error("a file without duration reached the converter")
			}
			return []byte(probe), nil
		}
		if _, err := prepare(t.Context(), path, dir, run); err == nil || !strings.Contains(err.Error(), "duration") {
			t.Errorf("probe %s: expected a duration error, got %v", probe, err)
		}
	}
}

func TestPrepareDistinguishesSandboxAndProbeExitStatuses(t *testing.T) {
	dir, path := wavFile(t)
	exit := exec.Command("sh", "-c", "exit 1").Run()
	for _, tc := range []struct {
		name, status string
		want         error
	}{
		{"failure before sandbox setup", "", sandbox.ErrUnavailable},
		{"failure after PID report", `{"child-pid": 123}`, sandbox.ErrUnavailable},
		{"probe exited", "{\"child-pid\":123}\n{\"exit-code\":1}\n", ErrUnsupported},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := func(ctx context.Context, _ string, _ []string, _, _ string) ([]byte, error) {
				return nil, parserError(ctx, exit, strings.NewReader(tc.status))
			}
			_, err := prepare(t.Context(), path, dir, run)
			if !errors.Is(err, tc.want) || !errors.Is(err, exit) ||
				(errors.Is(err, ErrUnsupported) != (tc.want == ErrUnsupported)) {
				t.Fatalf("prepare returned %v, want %v wrapping the exit", err, tc.want)
			}
		})
	}
}
