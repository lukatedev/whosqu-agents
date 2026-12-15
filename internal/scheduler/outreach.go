package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/channels/webrelay"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// OutreachTarget is the direct conversation a business-initiated message goes to.
type OutreachTarget struct {
	ConversationID string
	Channel        string
	Account        string
	ChatID         string
	GroupID        string
	ProfileID      string
	PrincipalID    string
	ResetSeq       int64
}

// Outreach decides whether a business-initiated message (review request,
// campaign) may go to a conversation and in which form, with the rules the
// follow-ups use: trusted channel, never a group, never during a handoff, never
// to an unknown or opted-out contact. On the Cloud API free text goes only inside
// the 24h service window, otherwise an approved template, and only when the
// contact opted in; the linked-device bridge and the web relay have no window.
type Outreach struct {
	DB     *sql.DB
	Router *router.DB
	// Trusted lists the channel kinds allowed; nil uses DefaultTrustedFollowUpChannels.
	Trusted map[string]bool
	// CanSendTemplate checks the opt-in for a template; nil denies templates.
	CanSendTemplate func(ctx context.Context, account, chatID string) (bool, error)
	// ConsentVersion, when set, requires the contact to have accepted that
	// privacy notice version before any message.
	ConsentVersion string
}

// ErrNoTarget means the conversation no longer exists.
var ErrNoTarget = errors.New("scheduler: conversation not found")

// Target loads the conversation to write in; principal overrides the
// conversation's principal when not empty (the contact the record belongs to).
func (o Outreach) Target(ctx context.Context, conversationID, principal string) (OutreachTarget, error) {
	var t OutreachTarget
	err := o.DB.QueryRowContext(ctx, `SELECT id, channel, account, chat_id, group_id, profile_id, principal_id, reset_seq
		FROM conversations WHERE id = ?`, conversationID).
		Scan(&t.ConversationID, &t.Channel, &t.Account, &t.ChatID, &t.GroupID, &t.ProfileID, &t.PrincipalID, &t.ResetSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return OutreachTarget{}, ErrNoTarget
	}
	if err != nil {
		return OutreachTarget{}, err
	}
	if principal != "" {
		t.PrincipalID = principal
	}
	return t, nil
}

// Compose returns the message for t, or a non-empty skip reason code when the
// message must not be sent. tpl may be nil (no template configured).
func (o Outreach) Compose(ctx context.Context, t OutreachTarget, now time.Time, key, text string, tpl *core.Template) (core.OutboundMessage, string, error) {
	trusted := DefaultTrustedFollowUpChannels
	if o.Trusted != nil {
		trusted = o.Trusted
	}
	if t.GroupID != "" || strings.HasSuffix(t.ChatID, "@g.us") {
		return core.OutboundMessage{}, "group", nil
	}
	if !trusted[t.Channel] {
		return core.OutboundMessage{}, "untrusted_channel", nil
	}
	inHandoff, err := conversationInHandoff(ctx, o.DB, t.ConversationID)
	if err != nil {
		return core.OutboundMessage{}, "", err
	}
	if inHandoff {
		return core.OutboundMessage{}, "handoff", nil
	}
	if t.PrincipalID == "" {
		return core.OutboundMessage{}, "unknown_contact", nil
	}
	consent, err := o.Router.Consent(ctx, core.PrincipalID(t.PrincipalID))
	if errors.Is(err, router.ErrUnknownContact) {
		return core.OutboundMessage{}, "unknown_contact", nil
	}
	if err != nil {
		return core.OutboundMessage{}, "", err
	}
	if !consent.OptOutAt.IsZero() {
		return core.OutboundMessage{}, "opted_out", nil
	}
	if o.ConsentVersion != "" && !consent.MayContact(o.ConsentVersion) {
		return core.OutboundMessage{}, "no_consent", nil
	}
	msg := core.OutboundMessage{IdempotencyKey: key, Channel: t.Channel, Account: t.Account, ChatID: t.ChatID}
	if t.Channel == wabridge.Kind || t.Channel == webrelay.Kind {
		msg.Text = text
		return msg, "", nil
	}
	lastInbound, err := lastCustomerInbound(ctx, o.DB, followUpCandidate{id: t.ConversationID, channel: t.Channel, account: t.Account, chatID: t.ChatID, resetSeq: t.ResetSeq})
	if err != nil {
		return core.OutboundMessage{}, "", err
	}
	if !lastInbound.IsZero() && now.Sub(lastInbound) >= 0 && now.Sub(lastInbound) < followUpServiceWindow {
		msg.Text = text
		return msg, "", nil
	}
	if t.Channel != cloudapi.Kind {
		return core.OutboundMessage{}, "outside_window_unsupported_channel", nil
	}
	if tpl == nil || tpl.Name == "" {
		return core.OutboundMessage{}, "outside_window_no_template", nil
	}
	if err := cloudapi.CheckTemplate(*tpl); err != nil {
		return core.OutboundMessage{}, "invalid_template", nil
	}
	if o.CanSendTemplate == nil {
		return core.OutboundMessage{}, "outside_window_template_unavailable", nil
	}
	ok, err := o.CanSendTemplate(ctx, t.Account, t.ChatID)
	if err != nil {
		return core.OutboundMessage{}, "", err
	}
	if !ok {
		return core.OutboundMessage{}, "outside_window_template_unavailable", nil
	}
	cp := *tpl
	msg.Template = &cp
	return msg, "", nil
}
