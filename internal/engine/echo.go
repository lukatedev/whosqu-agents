package engine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// echoOwnGrace is how long an echo waits for the outbox to record the platform
// id of a send still in flight before it counts as typed by a person.
var echoOwnGrace = 400 * time.Millisecond

// tenantObserver is the channels.Observer of one tenant: adapters report echoes
// and degraded state here instead of through the frozen pkg/ext contracts.
type tenantObserver struct {
	e      *Engine
	tenant core.TenantID
}

// Echo hands an echo to the tenant runtime. An error makes the adapter ask the
// platform to redeliver.
func (o tenantObserver) Echo(ctx context.Context, msg core.InboundMessage) error {
	rt, rel, err := o.e.acquireRuntime(ctx, o.tenant)
	if err != nil {
		return err
	}
	defer rel()
	return rt.handleEcho(ctx, msg)
}

// Degraded publishes the degraded state; the adapter already audited it.
func (o tenantObserver) Degraded(_ context.Context, channel, account, reason string) {
	o.e.events.Publish(bus.Event{
		Kind:     bus.ChannelDegraded,
		Identity: core.Identity{Tenant: o.tenant},
		Channel:  channel,
		Account:  account,
		Reason:   reason,
	})
}

func (rt *runtime) publishHandoff(kind string, id core.Identity, channel, account string, conv core.ConversationID, reason string) {
	if id.Tenant == "" {
		id.Tenant = rt.tenant
	}
	rt.e.events.Publish(bus.Event{Kind: kind, Identity: id, Channel: channel, Account: account, Conversation: string(conv), Reason: reason})
}

// directEchoChat reports whether an echo chat is a one-to-one chat.
func directEchoChat(chat string) bool {
	c := strings.ToLower(chat)
	for _, s := range []string{"@g.us", "@broadcast", "@newsletter"} {
		if strings.Contains(c, s) {
			return false
		}
	}
	return true
}

// handleEcho treats a message the business typed outside the engine. It never
// reaches the agent and never opens a turn. Unless the engine sent it itself,
// it puts the direct conversation in the hands of a person and records the text
// in the transcript as a human-operator message.
func (rt *runtime) handleEcho(ctx context.Context, msg core.InboundMessage) error {
	if msg.PlatformID == "" || msg.ChatID == "" || msg.GroupID != "" || !directEchoChat(msg.ChatID) {
		return nil
	}
	own, err := rt.isOwnSend(ctx, msg.PlatformID)
	if err != nil || own {
		return err
	}
	own, err = rt.isOwnSendByContent(ctx, msg)
	if err != nil || own {
		return err
	}
	conv, principal, err := rt.echoConversation(ctx, msg)
	if err != nil || conv == "" {
		return err
	}
	if principal == "" {
		// Consent cannot be checked, so the echo is ignored with no content kept.
		rt.recordAudit(ctx, core.Identity{Tenant: rt.tenant}, "echo", core.Deny, "echo ignored: contact unknown, consent cannot be checked")
		return nil
	}
	state, err := rt.router.Consent(ctx, principal)
	if err != nil && !errors.Is(err, router.ErrUnknownContact) {
		return err
	}
	if err == nil && !state.OptOutAt.IsZero() {
		rt.recordAudit(ctx, core.Identity{Tenant: rt.tenant}, "echo", core.Deny, "echo ignored: contact opted out")
		return nil
	}
	sys := rt.systemIdentity()
	rt.publishHandoff(bus.MessageEcho, sys, msg.Channel, msg.Account, conv, "")
	if !rt.rtCfg.EchoHandoff() {
		return nil
	}
	resumes := rt.readTakeover(msg.Channel)
	started, err := rt.handoff.StartWith(ctx, sys, conv, handoff.Operator, "echo", handoff.Options{AutoResume: resumes})
	if err != nil {
		return err
	}
	if resumes {
		// Whoever answers has read the chat up to now.
		if err := rt.markRead(ctx, msg, conv, rt.now()); err != nil {
			return err
		}
	}
	text := strings.TrimSpace(msg.Text)
	if text == "" && len(msg.Attachments) > 0 {
		text = "[attachment]"
	}
	if text != "" {
		if _, err := rt.handoff.RecordHumanMessage(ctx, conv, msg.PlatformID, text); err != nil {
			return err
		}
	}
	if started {
		rt.publishHandoff(bus.HandoffStarted, sys, msg.Channel, msg.Account, conv, "echo")
	}
	return nil
}

// isOwnSend reports whether the platform id belongs to a message this engine
// sent (outbox, per-piece progress or Cloud API delivery records). A send still
// in flight gets a short grace for its id to be recorded.
func (rt *runtime) isOwnSend(ctx context.Context, platformID string) (bool, error) {
	check := func() (bool, error) {
		var ok bool
		err := rt.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM outbox WHERE platform_id = ?
			UNION ALL SELECT 1 FROM outbox_progress WHERE platform_id = ?
			UNION ALL SELECT 1 FROM cloudapi_delivery WHERE platform_id = ?)`, platformID, platformID, platformID).Scan(&ok)
		return ok, err
	}
	if ok, err := check(); ok || err != nil {
		return ok, err
	}
	var inflight bool
	if err := rt.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM outbox WHERE state = 'claimed')`).Scan(&inflight); err != nil || !inflight {
		return false, err
	}
	select {
	case <-ctx.Done():
		return false, ctx.Err()
	case <-time.After(echoOwnGrace):
	}
	return check()
}

// echoContentWindow is how far back an outbox message may be to explain an echo
// by content alone.
const echoContentWindow = 2 * time.Minute

// isOwnSendByContent reports whether the echo matches, by normalized chat and
// content hash, a message this engine queued or sent on any WhatsApp channel
// in the last echoContentWindow. A companion device sees a send made through
// another channel under a different id, so the id check alone is not enough.
func (rt *runtime) isOwnSendByContent(ctx context.Context, msg core.InboundMessage) (bool, error) {
	want := bus.ContentHash(msg)
	if want == "" {
		return false, nil
	}
	chat := bus.NormalizeChatID(msg.ChatID)
	since := rt.now().Add(-echoContentWindow).UnixMilli()
	rows, err := rt.db.QueryContext(ctx, `SELECT chat_id, payload_json FROM outbox
		WHERE state IN ('pending', 'claimed', 'sent') AND created_at >= ? AND channel IN (?, ?)`,
		since, channelKindWABridge, channelKindCloudAPI)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	for rows.Next() {
		var c, payload string
		if err := rows.Scan(&c, &payload); err != nil {
			return false, err
		}
		if bus.NormalizeChatID(c) != chat {
			continue
		}
		var out core.OutboundMessage
		if json.Unmarshal([]byte(payload), &out) != nil {
			continue
		}
		if bus.ContentHash(core.InboundMessage{Text: out.Text, Attachments: out.Attachments}) == want {
			return true, nil
		}
	}
	return false, rows.Err()
}

// echoConversation finds the direct conversation of the echo's chat, whichever
// channel it was opened on (the chat is compared by normalized digits), or opens
// one for a contact the router accepts. An empty id means the echo is ignored.
func (rt *runtime) echoConversation(ctx context.Context, msg core.InboundMessage) (core.ConversationID, core.PrincipalID, error) {
	want := bus.NormalizeChatID(msg.ChatID)
	query, arg := "SELECT id, chat_id, principal_id FROM conversations WHERE group_id = '' AND channel IN ('wa-bridge', 'cloudapi') AND lower(chat_id) = ? ORDER BY last_activity_at DESC", want
	if isDigits(want) {
		query, arg = "SELECT id, chat_id, principal_id FROM conversations WHERE group_id = '' AND channel IN ('wa-bridge', 'cloudapi') AND chat_id LIKE ? ORDER BY last_activity_at DESC", "%"+want+"%"
	}
	rows, err := rt.db.QueryContext(ctx, query, arg)
	if err != nil {
		return "", "", err
	}
	defer rows.Close()
	for rows.Next() {
		var id, chat, principal string
		if err := rows.Scan(&id, &chat, &principal); err != nil {
			return "", "", err
		}
		if bus.NormalizeChatID(chat) != want {
			continue
		}
		if principal == "" {
			p, err := rt.router.Find(ctx, msg.Channel, chat)
			if err != nil && !errors.Is(err, router.ErrUnknownContact) {
				return "", "", err
			}
			principal = string(p)
		}
		return core.ConversationID(id), core.PrincipalID(principal), nil
	}
	if err := rows.Err(); err != nil {
		return "", "", err
	}
	rows.Close()

	// No conversation yet: a person wrote first. Open it as the customer's own
	// chat would be opened, so the agent sees the person's message later.
	synthetic := core.InboundMessage{Channel: msg.Channel, Account: msg.Account, ChatID: msg.ChatID, SenderID: msg.ChatID, PlatformID: msg.PlatformID}
	m, err := rt.router.Route(ctx, synthetic)
	if errors.Is(err, router.ErrDropped) {
		rt.recordAudit(ctx, core.Identity{Tenant: rt.tenant}, "echo", core.Deny, "echo ignored: unknown contact")
		return "", "", nil
	}
	if err != nil {
		return "", "", err
	}
	if _, ok := rt.tCfg.Profiles[m.Profile]; !ok {
		return "", "", nil
	}
	conv, err := rt.sessions.Conversation(ctx, synthetic, m.Profile, m.Principal)
	return conv, m.Principal, err
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}
