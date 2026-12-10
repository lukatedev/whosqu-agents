package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ErrNoPhoneMapping means a chat cannot be mapped between WhatsApp channel
// formats because no phone number is known for it (for example a bare @lid).
var ErrNoPhoneMapping = errors.New("engine: no phone number is known for this chat, so it cannot move to the other WhatsApp channel")

// ErrNoHybridTarget means the hybrid topology names an agent channel that is not
// configured, so the message is refused instead of leaving on the origin channel.
var ErrNoHybridTarget = errors.New("engine: the hybrid agent outbound channel is not configured")

func isWhatsAppKind(kind string) bool {
	return kind == channelKindWABridge || kind == channelKindCloudAPI
}

// phoneAlias returns the digits of a phone known for the contact, or "".
func phoneAlias(ctx context.Context, q handoff.Querier, principal core.PrincipalID) string {
	if principal == "" {
		return ""
	}
	rows, err := q.QueryContext(ctx, `SELECT value FROM contact_identities WHERE contact_id = ? AND kind IN ('phone', 'jid') ORDER BY kind, value`, string(principal))
	if err != nil {
		return ""
	}
	defer rows.Close()
	for rows.Next() {
		var v string
		if rows.Scan(&v) != nil {
			return ""
		}
		if n := bus.NormalizeChatID(v); isDigits(n) {
			return n
		}
	}
	return ""
}

// mapWhatsAppChat converts a chat id between the channel formats through its
// normalized digits (cloudapi "57300..." and wa-bridge "57300...@s.whatsapp.net").
// A chat without a known phone is only valid on a channel of its own kind;
// otherwise the mapping is refused rather than guessed.
func mapWhatsAppChat(ctx context.Context, q handoff.Querier, fromKind, toKind, chat string, principal core.PrincipalID) (string, error) {
	n := bus.NormalizeChatID(chat)
	if !isDigits(n) {
		if fromKind == toKind {
			return chat, nil
		}
		if n = phoneAlias(ctx, q, principal); n == "" {
			return "", fmt.Errorf("%w (chat kind %s)", ErrNoPhoneMapping, fromKind)
		}
	} else if fromKind == toKind {
		return chat, nil
	}
	if toKind == channelKindWABridge {
		return n + "@s.whatsapp.net", nil
	}
	return n, nil
}

// reroute moves a direct WhatsApp message to the target channel. Messages of
// other channels, groups and messages already on the target stay as they are.
func reroute(ctx context.Context, q handoff.Querier, target ChannelSpec, msg core.OutboundMessage, principal core.PrincipalID) (core.OutboundMessage, error) {
	if !isWhatsAppKind(msg.Channel) || strings.Contains(strings.ToLower(msg.ChatID), "@g.us") ||
		(msg.Channel == target.Type && msg.Account == target.Account) {
		return msg, nil
	}
	chat, err := mapWhatsAppChat(ctx, q, msg.Channel, target.Type, msg.ChatID, principal)
	if err != nil {
		return msg, err
	}
	msg.Channel, msg.Account, msg.ChatID = target.Type, target.Account, chat
	msg.ReplyTo = "" // the id belongs to the other channel
	return msg, nil
}

// routeAgentOutbound sends the agent's messages through the topology's agent
// channel. Alerts and every non-hybrid setup are untouched.
func (rt *runtime) routeAgentOutbound(ctx context.Context, id core.Identity, msg core.OutboundMessage) (core.OutboundMessage, error) {
	w := rt.rtCfg.WhatsApp
	if w == nil || w.Topology != TopologyHybrid || strings.HasPrefix(msg.IdempotencyKey, outbox.AlertPrefix) {
		return msg, nil
	}
	target, ok := rt.rtCfg.AgentOutbound()
	if !ok {
		return msg, ErrNoHybridTarget
	}
	return reroute(ctx, rt.db, target, msg, id.Principal)
}

// HandoffRoute returns the route human replies take in the tenant's topology,
// or nil when replies stay on the conversation's channel (not hybrid).
func (e *Engine) HandoffRoute(id core.TenantID) handoff.Route {
	_, cfg, ok := e.TenantSnapshot(id)
	if !ok || cfg.WhatsApp == nil || cfg.WhatsApp.Topology != TopologyHybrid {
		return nil
	}
	target, ok := cfg.HumanTakeover()
	if !ok {
		return nil
	}
	return func(ctx context.Context, q handoff.Querier, msg core.OutboundMessage, principal core.PrincipalID) (core.OutboundMessage, error) {
		return reroute(ctx, q, target, msg, principal)
	}
}
