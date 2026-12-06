//go:build e2e

package e2e

import (
	"context"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestTurn_InboundDeduplicatedAndDurable(t *testing.T) {
	home := newHome(t)
	tenant(t, home, "sample", publicAgent, fakeRuntime)
	channel := fake.New("probe")
	gateway := extfake.NewGateway()
	gateway.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if req.Identity.Tenant != "sample" || req.Identity.Profile != "customer" ||
			req.Identity.Trust != core.TrustUntrusted || len(req.Messages) == 0 {
			t.Errorf("unexpected routed request: %+v", req.Identity)
		}
		return reply("Hola, ¿en qué podemos ayudarle?"), nil
	}
	instance := build(t, home, gateway, app.WithChannelFactory(fakeChannelFactory{channel}))
	ctx := testContext(t)
	run(t, instance, ctx)
	for range 2 {
		if err := channel.Deliver(ctx, inbound("one-message")); err != nil {
			t.Fatal(err)
		}
	}
	sent, err := channel.WaitSent(ctx, 1)
	if err != nil {
		t.Fatal(err)
	}
	if len(sent) != 1 || sent[0].ReplyTo != "one-message" || sent[0].TenantID != "sample" ||
		sent[0].ChatID != "synthetic-chat" || sent[0].Text != "Hola, ¿en qué podemos ayudarle?" {
		t.Fatalf("outbound reply: %+v", sent)
	}
	db, release, err := instance.Store().Tenant(ctx, "sample")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	for _, table := range []string{"inbox", "turns", "outbox"} {
		var count int
		if err := db.QueryRowContext(ctx, "SELECT count(*) FROM "+table).Scan(&count); err != nil || count != 1 {
			t.Fatalf("%s: count=%d error=%v", table, count, err)
		}
	}
	if n := len(gateway.GenerateCalls()); n != 1 {
		t.Fatalf("model called %d times", n)
	}
}
