package channels

import (
	"errors"
	"strings"
	"testing"
	"unicode/utf16"

	"context"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// F-048, F-049, F-050: long replies are split within the platform limit.
func TestSplit(t *testing.T) {
	text := strings.Repeat("word ", 30) + "\n\n" + strings.Repeat("😀", 130) + "\n   \n"
	var got strings.Builder
	for _, p := range Split(text, 100) {
		if n := len(utf16.Encode([]rune(p))); n > 100 || n == 0 {
			t.Errorf("piece of %d units", n)
		}
		got.WriteString(p)
	}
	strip := func(s string) string { return strings.NewReplacer(" ", "", "\n", "").Replace(s) }
	if strip(got.String()) != strip(text) {
		t.Error("text lost")
	}
	if len(Split(" \n ", 10)) != 0 {
		t.Error("blank text")
	}
}

func TestEndpoint(t *testing.T) {
	for url, ok := range map[string]bool{"": true, "https://x.test": true, "wss://x.test": true, "http://127.0.0.1:1": true,
		"ws://localhost:1": true, "http://x.test": false, "https://u:p@x.test": false, "file:///etc": false} {
		if (CheckEndpoint(url) == nil) != ok {
			t.Error(url)
		}
	}
	if CheckOptions(ext.ChannelConfig{Options: map[string]any{"transcription_model": "m"}}) != nil {
		t.Error("common option refused")
	}
}

// 2.3, 2.9: durable per-piece progress resumes without repeating delivered pieces.
func TestResumer_DurableResumeSkipsDeliveredPieces(t *testing.T) {
	prog := extfake.NewOutboxProgress()
	r := &Resumer{Tenant: "t1", Progress: prog}
	ctx := WithOutboxID(context.Background(), 7)
	var sent []int
	fail := true
	send := func(i int) (string, error) {
		if i == 2 && fail {
			fail = false
			return "", errors.New("boom")
		}
		sent = append(sent, i)
		return "id" + string(rune('0'+i)), nil
	}
	if _, err := r.Send(ctx, "k", 3, send); err == nil {
		t.Fatal("no error")
	}
	// A new Resumer is a restarted process: progress comes from the store.
	r2 := &Resumer{Tenant: "t1", Progress: prog}
	id, err := r2.Send(ctx, "k", 3, send)
	if err != nil || id != "id0" || len(sent) != 3 || sent[0] != 0 || sent[1] != 1 || sent[2] != 2 {
		t.Fatal(id, err, sent)
	}
}

func TestResumer_MemoryFallbackIsBoundedAndForgetsPermanentFailures(t *testing.T) {
	var r Resumer
	ctx := context.Background()
	perm := errors.Join(ErrPermanent, errors.New("no"))
	for i := range 3 * maxMemResume {
		_, _ = r.Send(ctx, string(rune(i+1000)), 2, func(j int) (string, error) {
			if j == 1 {
				return "", errors.New("temp")
			}
			return "x", nil
		})
	}
	if len(r.mem) > maxMemResume {
		t.Fatal("unbounded", len(r.mem))
	}
	_, _ = r.Send(ctx, "p", 2, func(j int) (string, error) {
		if j == 1 {
			return "", perm
		}
		return "x", nil
	})
	if _, ok := r.mem["p"]; ok {
		t.Fatal("permanent failure kept")
	}
	var sent []int
	if _, err := r.Send(ctx, "zero", 2, func(j int) (string, error) { sent = append(sent, j); return "", errors.New("temp") }); err == nil {
		t.Fatal("want error")
	}
	if _, ok := r.mem["zero"]; ok {
		t.Fatal("zero-progress failure kept")
	}
}

var _ = core.TenantID("")
