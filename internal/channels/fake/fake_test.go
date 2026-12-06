package fake

import (
	"context"
	"errors"
	"io"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// F-016: the fake channel delivers, records sends, injects failures and serves
// attachments.
func TestChannel(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c := New("acc")
	runCtx, stop := context.WithCancel(ctx)
	got := make(chan core.InboundMessage, 1)
	done := make(chan error, 1)
	go func() {
		done <- c.Run(runCtx, func(_ context.Context, m core.InboundMessage) error { got <- m; return nil })
	}()
	if err := c.Deliver(ctx, core.InboundMessage{PlatformID: "1", Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if m := <-got; m.Channel != "fake" || m.Account != "acc" || m.Text != "hi" {
		t.Fatal(m)
	}
	boom := errors.New("boom")
	c.FailNext(boom)
	out := core.OutboundMessage{Channel: "fake", Account: "acc", ChatID: "c", Text: "yo"}
	if _, err := c.Send(ctx, out); !errors.Is(err, boom) {
		t.Fatal(err)
	}
	if id, err := c.Send(ctx, out); err != nil || id == "" {
		t.Fatal(id, err)
	}
	if sent, err := c.WaitSent(ctx, 1); err != nil || len(sent) != 1 {
		t.Fatal(sent, err)
	}
	out.Account = "other"
	if _, err := c.Send(ctx, out); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal(err)
	}
	c.SetFile("r", []byte("data"))
	r, err := c.Fetch(ctx, core.Attachment{Ref: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ := io.ReadAll(r); string(b) != "data" {
		t.Fatal(string(b))
	}
	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestFake_TenantBinding(t *testing.T) {
	c := New("acc")
	c.SetTenant("t1")
	out := core.OutboundMessage{Channel: "fake", Account: "acc", ChatID: "c", Text: "x", TenantID: "t2"}
	if _, err := c.Send(context.Background(), out); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal("foreign tenant must be refused", err)
	}
	out.TenantID = "t1"
	if _, err := c.Send(context.Background(), out); err != nil {
		t.Fatal(err)
	}
}
