package ownermedia

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestOwnerMedia_RejectsPlaylistSSRFAndWrites0600(t *testing.T) {
	t.Run("P6_OwnerMedia", func(t *testing.T) {
		dir := t.TempDir()
		playlist := filepath.Join(dir, "renamed.wav")
		if err := os.WriteFile(playlist, []byte("#EXTM3U\nhttps://example.invalid/synthetic.ts\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		never := func(context.Context, string, []string, string, string) ([]byte, error) {
			t.Error("playlist content reached a parser")
			return nil, errors.New("unexpected parser")
		}
		if _, err := prepare(t.Context(), playlist, dir, never); !errors.Is(err, ErrUnsupported) {
			t.Fatalf("playlist was not rejected: %v", err)
		}

		input := filepath.Join(dir, "-audio.wav")
		if err := os.WriteFile(input, []byte("RIFF0000WAVEsynthetic"), 0o600); err != nil {
			t.Fatal(err)
		}
		var calls []string
		run := func(_ context.Context, executable string, args []string, in, workspace string) ([]byte, error) {
			calls = append(calls, executable)
			i := slices.Index(args, "-protocol_whitelist")
			j := slices.Index(args, "-format_whitelist")
			if i < 0 || i+1 >= len(args) || args[i+1] != "file" ||
				j < 0 || j+1 >= len(args) || args[j+1] != formatWhitelist ||
				len(args) < 2 || args[len(args)-2] != "--" || in != input {
				t.Fatalf("parser restrictions missing: %q %v", executable, args)
			}
			switch executable {
			case "ffprobe":
				if workspace != "" || args[len(args)-1] != in {
					t.Fatal("unexpected probe mounts or input")
				}
				return []byte(`{"format":{"format_name":"wav","duration":"2"},"streams":[{"codec_type":"audio","codec_name":"pcm_s16le"}]}`), nil
			case "ffmpeg":
				out := args[len(args)-1]
				if filepath.Dir(out) != workspace {
					t.Fatal("converter has access outside its staging directory")
				}
				if err := os.WriteFile(out, []byte("OggS synthetic OpusHead"), 0o644); err != nil {
					return nil, err
				}
				return nil, os.Chmod(out, 0o644)
			default:
				return nil, errors.New("unexpected parser executable")
			}
		}
		prepared, err := prepare(t.Context(), input, dir, run)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(calls, []string{"ffprobe", "ffmpeg"}) || !prepared.Transcoded || prepared.MIME != "audio/ogg" || prepared.Path == input {
			t.Fatalf("unexpected preparation: %+v, calls %v", prepared, calls)
		}
		st, err := os.Stat(prepared.Path)
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("converted file has permissions %o", st.Mode().Perm())
		}
	})
}
