package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sync"

	"github.com/lukatedev/whosqu-agents/internal/advisors"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// advisorRouter resolves the configured advisors to the staff contacts of this
// agent's database. An advisor that never wrote to the agent has no contact yet
// and is skipped; the staff check itself is repeated in SQL at assignment.
func (rt *runtime) advisorRouter(ctx context.Context) (*advisors.Router, error) {
	spec := rt.rtCfg.Advisors
	strategy, err := advisors.ParseStrategy(spec.Strategy)
	if err != nil {
		return nil, err
	}
	list := make([]advisors.Advisor, 0, len(spec.List))
	for _, a := range spec.List {
		p, err := rt.router.FindPlatform(ctx, a.Platform, a.ID)
		if errors.Is(err, router.ErrUnknownContact) {
			continue
		}
		if err != nil {
			return nil, err
		}
		list = append(list, advisors.Advisor{Principal: p, Name: a.Name, Tags: a.Tags, MaxOpen: a.MaxOpen})
	}
	return advisors.New(rt.db, strategy, list)
}

// assignAdvisor gives a handoff that just started to an advisor, when advisors
// are configured. It never fails the handoff: a failure is logged and the
// handoff stays unassigned for a person to pick up. The assigned advisor is told
// by push (the handoff.assigned event) and by chat (see notifyAdvisor), with ids only.
func (rt *runtime) assignAdvisor(ctx context.Context, id core.Identity, channel, account string, conv core.ConversationID) {
	if !rt.rtCfg.Advisors.Enabled() {
		return
	}
	r, err := rt.advisorRouter(ctx)
	if err != nil {
		rt.log.Warn("advisor routing unavailable", "conversation", conv, "error", rt.e.redact(err))
		return
	}
	adv, assigned, err := r.Assign(ctx, conv, advisors.Request{})
	if err != nil {
		rt.log.Warn("advisor assignment failed", "conversation", conv, "error", rt.e.redact(err))
		return
	}
	if !assigned {
		rt.recordAudit(ctx, id, "handoff", core.Deny, fmt.Sprintf("conversation %s: no advisor available", conv))
		return
	}
	rt.recordAudit(ctx, id, "handoff", core.Allow, fmt.Sprintf("conversation %s: assigned to an advisor", conv))
	rt.publishEvent(bus.HandoffAssigned, id, channel, account, conv, "auto", string(adv.Principal))
	if builtin.DryRun(ctx) {
		return
	}
	rt.notifyAdvisor(ctx, adv.Principal, conv)
}

// notifyAdvisor writes to the direct chat of the advisor or, when they never
// wrote in one, to their known phone on the agent's WhatsApp channel (the
// linked-device bridge first). The text carries the conversation id and the
// priority only. The Cloud API needs the 24 hour window, so there only the
// configured notice template goes; without one, push alone reaches the advisor.
func (rt *runtime) notifyAdvisor(ctx context.Context, advisor core.PrincipalID, conv core.ConversationID) {
	var channel, account, chat string
	err := rt.db.QueryRowContext(ctx, `SELECT channel, account, chat_id FROM conversations
		WHERE principal_id = ? AND group_id = '' AND chat_id NOT LIKE '%@g.us' AND id != ?
		ORDER BY last_activity_at DESC, id LIMIT 1`, string(advisor), string(conv)).Scan(&channel, &account, &chat)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
		channel, account, chat = rt.advisorChat(ctx, advisor)
	}
	if err != nil {
		rt.log.Warn("advisor chat lookup failed", "conversation", conv, "error", rt.e.redact(err))
		return
	}
	if chat == "" {
		return
	}
	var priority string
	_ = rt.db.QueryRowContext(ctx, "SELECT priority FROM handoffs WHERE conversation_id = ?", string(conv)).Scan(&priority)
	text := fmt.Sprintf("Se le asignó la conversación %s. %s", conv, HandoffHelp(rt.tenant, conv))
	if priority == "high" {
		text = "[PRIORIDAD ALTA] " + text
	}
	sys := rt.systemIdentity()
	msg := core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "advisor:" + string(conv) + ":" + string(advisor),
		Channel:        channel,
		Account:        account,
		ChatID:         chat,
		Text:           text,
	}
	if routed, err := rt.routeAgentOutbound(ctx, sys, msg); err == nil && routed.Channel == cloudapi.Kind {
		tpl := rt.rtCfg.Advisors.noticeTemplate(conv)
		if tpl == nil {
			if _, warned := advisorTemplateWarned.LoadOrStore(rt.tenant, true); !warned {
				rt.log.Warn("advisors on the Cloud API are told by push only: set advisors.notice_template")
			}
			return
		}
		msg.Text, msg.Template = "", tpl
	}
	if err := rt.send(ctx, sys, msg); err != nil {
		rt.log.Warn("advisor notification enqueue failed", "conversation", conv, "error", rt.e.redact(err))
	}
}

// advisorTemplateWarned records, per tenant, that the missing notice template was logged.
var advisorTemplateWarned sync.Map

// advisorChat addresses an advisor without a direct chat: the phone known for
// their contact on the first enabled WhatsApp channel, the bridge before the
// Cloud API. Empty when no phone or channel is known.
func (rt *runtime) advisorChat(ctx context.Context, advisor core.PrincipalID) (channel, account, chat string) {
	phone := phoneAlias(ctx, rt.db, advisor)
	if phone == "" {
		return "", "", ""
	}
	for _, kind := range []string{channelKindWABridge, channelKindCloudAPI} {
		for _, ch := range rt.rtCfg.Channels {
			if ch.Type != kind || ch.Disabled {
				continue
			}
			if kind == channelKindWABridge {
				return kind, ch.Account, phone + "@s.whatsapp.net"
			}
			return kind, ch.Account, phone
		}
	}
	return "", "", ""
}
