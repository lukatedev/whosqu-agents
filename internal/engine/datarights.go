package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// dataRights runs a deterministic Ley 1581 command of a direct customer chat
// without calling any model and queues the reply through the normal outbox.
// Owner and staff chats and group messages are never handled here. Simulations
// never reach this path: Simulate runs its own sandbox pipeline.
func (rt *runtime) dataRights(ctx context.Context, id core.Identity, it bus.Item, itemIDs []string) (bool, error) {
	msg := it.Message
	if msg.GroupID != "" || id.Origin != core.OriginDirect || id.EffectiveTrust() >= core.TrustStaff ||
		router.DetectDataRight(msg) == router.DataRightNone {
		return false, nil
	}
	// Configured consent keywords keep their own flow (retry-safe confirmation
	// that names the opt-in word) when consent handling is enabled.
	if c := rt.rtCfg.Consent; c.Enabled {
		out, in := c.OptOut, c.OptIn
		if len(out) == 0 {
			out = DefaultOptOut
		}
		if len(in) == 0 {
			in = DefaultOptIn
		}
		if kw := Keyword(msg.Text); slices.Contains(out, kw) || slices.Contains(in, kw) {
			return false, nil
		}
	}
	h, err := assemble.NewDataRightsHandler(assemble.DataRightsConfig{
		Home:     rt.e.opts.Home,
		EngineDB: rt.e.store.Engine(),
		Subjects: rt.e.subjects,
		Audit:    rt.audit,
		Now:      rt.now,
	})
	if errors.Is(err, assemble.ErrDataRightsNoHome) {
		// Without the engine home there is no privacy ledger, so the opt-out and
		// erasure commands stay off instead of running without a ledger record.
		rt.log.Warn("ley1581 data-rights commands disabled: engine home not configured")
		return false, nil
	}
	if err != nil {
		return false, err
	}
	res, err := h.Handle(ctx, rt.db, id, msg)
	if err != nil {
		return false, fmt.Errorf("engine: ley1581 command: %w", err)
	}
	if !res.Handled {
		return false, nil
	}
	if err := rt.send(ctx, id, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "ley1581:" + it.ID,
		Channel:        msg.Channel,
		Account:        msg.Account,
		ChatID:         msg.ChatID,
		ReplyTo:        msg.PlatformID,
		Text:           res.Reply,
	}); err != nil {
		return false, err
	}
	if err := rt.redactInbox(ctx, itemIDs); err != nil {
		return false, err
	}
	return true, nil
}
