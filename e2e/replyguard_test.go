//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/replyguard"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestReplyGuard_RepeatedReasoningNeverReachesChannel(t *testing.T) {
	home := newHome(t)
	tenant(t, home, "sample", publicAgent, fakeRuntime)
	channel := fake.New("probe")
	gateway := extfake.NewGateway()
	gateway.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return reply("Let's check the rules. The user is asking for the product. Option 1: search."), nil
	}
	instance := build(t, home, gateway, app.WithChannelFactory(fakeChannelFactory{channel}))
	ctx := testContext(t)
	run(t, instance, ctx)
	if err := channel.Deliver(ctx, inbound("guard")); err != nil {
		t.Fatal(err)
	}
	sent, err := channel.WaitSent(ctx, 1)
	if err != nil || len(sent) != 1 || sent[0].Text != replyguard.Fallback {
		t.Fatalf("channel got %+v, error %v", sent, err)
	}
	if calls := gateway.GenerateCalls(); len(calls) != 2 || len(calls[1].Tools) != 0 {
		t.Fatalf("expected one tool-free regeneration, got %d calls", len(calls))
	}
}
