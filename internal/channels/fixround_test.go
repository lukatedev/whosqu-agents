package channels

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// failingProgress fails Mark a set number of times.
type failingProgress struct {
	marks    atomic.Int32
	failures int32
	done     map[int]string
}

func (p *failingProgress) Done(_ context.Context, _ core.TenantID, _ int64, piece int) (string, bool, error) {
	id, ok := p.done[piece]
	return id, ok, nil
}

func (p *failingProgress) Mark(ctx context.Context, _ core.TenantID, _ int64, piece int, id string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if p.marks.Add(1) <= p.failures {
		return errors.New("database is locked")
	}
	if p.done == nil {
		p.done = map[int]string{}
	}
	p.done[piece] = id
	return nil
}

// A send that went out but could not be recorded is never retried: the
// outcome is unknown, so it is permanent and logged at Error.
func TestResumer_MarkFailureAfterSendIsPermanentAndLogged(t *testing.T) {
	var logs bytes.Buffer
	prog := &failingProgress{failures: 100}
	r := &Resumer{Tenant: "t1", Progress: prog, Log: slog.New(slog.NewTextHandler(&logs, nil)), markDelay: time.Millisecond}
	ctx, cancel := context.WithCancel(WithOutboxID(context.Background(), 9))
	sends := 0
	_, err := r.Send(ctx, "k", 2, func(i int) (string, error) {
		sends++
		cancel() // the caller's deadline must not stop the bookkeeping
		return "p", nil
	})
	if !errors.Is(err, ErrPermanent) || sends != 1 {
		t.Fatal(err, sends)
	}
	if prog.marks.Load() != 4 {
		t.Fatal("marks", prog.marks.Load())
	}
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "outbox_id=9") {
		t.Fatal(logs.String())
	}
}

func TestResumer_MarkRetriesTransientFailure(t *testing.T) {
	prog := &failingProgress{failures: 2}
	r := &Resumer{Tenant: "t1", Progress: prog, markDelay: time.Millisecond}
	ctx := WithOutboxID(context.Background(), 1)
	id, err := r.Send(ctx, "k", 1, func(int) (string, error) { return "x", nil })
	if err != nil || id != "x" || prog.done[0] != "x" {
		t.Fatal(id, err)
	}
}

func TestResumer_FallbackIsLoggedOnceForMultiPiece(t *testing.T) {
	var logs bytes.Buffer
	r := &Resumer{Tenant: "t1", Log: slog.New(slog.NewTextHandler(&logs, nil))}
	ok := func(int) (string, error) { return "x", nil }
	_, _ = r.Send(context.Background(), "single", 1, ok)
	if logs.Len() != 0 {
		t.Fatal("single piece logged", logs.String())
	}
	_, _ = r.Send(context.Background(), "a", 2, ok)
	_, _ = r.Send(context.Background(), "b", 2, ok)
	if strings.Count(logs.String(), "without durable progress") != 1 {
		t.Fatal(logs.String())
	}
}

// go #6: the file returned by OpenOutbound holds the bytes the token covers,
// even when the original changes after the check.
func TestOpenOutbound_ReturnsTheHashedBytes(t *testing.T) {
	g, root := guardFor(t)
	p := filepath.Join(root, "a.pdf")
	write(t, p, []byte("%PDF-1.4 original"))
	att := core.Attachment{Path: p, MIME: "application/pdf"}
	att.HandleToken, _ = g.Sign(att)
	f, err := g.OpenOutbound(att)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	write(t, p, []byte("%PDF-1.4 tampered!"))
	got, err := io.ReadAll(f)
	if err != nil || string(got) != "%PDF-1.4 original" {
		t.Fatal(string(got), err)
	}
}

// sfh #14: only a missing or non-regular file is permanent; other I/O errors keep their cause and retry.
func TestOutbound_FailureClasses(t *testing.T) {
	if err := refusal(failure("cannot be opened", syscall.EMFILE)); errors.Is(err, ErrPermanent) || !errors.Is(err, syscall.EMFILE) {
		t.Fatal("EMFILE must be retryable with its cause", err)
	}
	for _, e := range []error{syscall.ENOENT, syscall.ENOTDIR, syscall.ELOOP, os.ErrNotExist} {
		if err := refusal(failure("cannot be opened", e)); !errors.Is(err, ErrPermanent) || !errors.Is(err, e) {
			t.Fatal("must be permanent", e, err)
		}
	}
	g, root := guardFor(t)
	if _, err := g.OpenOutbound(core.Attachment{Path: filepath.Join(root, "missing.pdf"), MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) || !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	// A directory in place of the file is a refusal too, not an I/O error.
	if err := os.Mkdir(filepath.Join(root, "d.pdf"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := g.OpenOutbound(core.Attachment{Path: filepath.Join(root, "d.pdf"), MIME: "application/pdf"}); !errors.Is(err, ErrPermanent) {
		t.Fatal(err)
	}
}
