package engine

import (
	"context"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// typingEvery repeats the indicator: WhatsApp drops it after some seconds.
var typingEvery = 10 * time.Second

// showTyping shows the typing indicator in the chat until the returned function
// is called. It is best effort and never delays the turn.
func (rt *runtime) showTyping(ctx context.Context, msg core.InboundMessage) (stop func()) {
	t, ok := rt.e.channel(channelKey{tenant: rt.tenant, kind: msg.Channel, account: msg.Account}).(ext.Typer)
	if !ok || msg.ChatID == "" {
		return func() {}
	}
	set := func(ctx context.Context, active bool) {
		ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		if err := t.Typing(ctx, msg.ChatID, active); err != nil && ctx.Err() == nil {
			rt.log.Debug("typing indicator failed", "error", rt.e.redact(err))
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	go func() {
		tick := time.NewTicker(typingEvery)
		defer tick.Stop()
		for {
			set(ctx, true)
			select {
			case <-ctx.Done():
				set(context.WithoutCancel(ctx), false)
				return
			case <-tick.C:
			}
		}
	}()
	return cancel
}
