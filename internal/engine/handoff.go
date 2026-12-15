package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Texts of the handoff and opt-out flows (F-088, F-089).
const (
	textHandoff = "Listo. Una persona le responderá por este mismo chat."
	textOptOut  = "Listo. No le enviaremos más mensajes. Si desea volver a recibirlos, escriba %s."
	textOptIn   = "Listo. Volverá a recibir nuestros mensajes."
	// textHandoffActive answers messages that arrive while a person holds the chat.
	textHandoffActive = "Una persona ya está atendiendo su conversación y verá su mensaje. Le responderá por este mismo chat."
	// textApprovalPending is the holding reply while an action waits for the owner.
	textApprovalPending = "Recibimos su solicitud. Estamos esperando una confirmación del equipo y le responderemos por este mismo chat."
	// textTruncatedFallback replaces an answer the model could not finish.
	textTruncatedFallback = "Disculpe, no logré terminar mi respuesta. ¿Puede repetir o precisar su pregunta?"
)

// ErrOptedOut means the recipient asked not to receive messages (Ley 1581).
var ErrOptedOut = errors.New("engine: contact opted out of messages")

// MayContact reports whether a contact may receive a message they did not ask
// for, such as a WhatsApp template or proactive send: with consent enabled the
// contact must have accepted the current notice version and not opted out; with
// consent disabled an explicit opt-out still blocks proactive contact.
func MayContact(ctx context.Context, cfg RuntimeConfig, r *router.DB, p core.PrincipalID) (bool, error) {
	state, err := r.Consent(ctx, p)
	if err != nil {
		return false, err
	}
	if !cfg.Consent.Enabled {
		return state.OptOutAt.IsZero(), nil
	}
	return state.MayContact(cfg.Consent.Version), nil
}

// HandoffHelp tells the operator how to answer and return a conversation.
func HandoffHelp(tenant core.TenantID, conv core.ConversationID) string {
	return fmt.Sprintf("Conversación %s. Responda con: whosqu handoff reply %s %s \"texto\"; devuélvala al bot con: whosqu handoff release %s %s",
		conv, tenant, conv, tenant, conv)
}

func (rt *runtime) redactInbox(ctx context.Context, itemIDs []string) error {
	for _, id := range itemIDs {
		if id == "" {
			continue
		}
		if err := rt.inbox.Redact(ctx, id); err != nil && !errors.Is(err, bus.ErrNotFound) {
			return err
		}
	}
	return nil
}

// optOut applies the opt-out and opt-in keywords of a direct chat and silences
// a contact that opted out: nothing they send is stored or answered.
func (rt *runtime) optOut(ctx context.Context, id core.Identity, it bus.Item, itemIDs []string) (bool, error) {
	c := rt.rtCfg.Consent
	if !c.Enabled || id.EffectiveTrust() >= core.TrustOwner {
		return false, nil
	}
	state, err := rt.router.Consent(ctx, id.Principal)
	if err != nil {
		return false, err
	}
	out := !state.OptOutAt.IsZero()
	word := ""
	if it.Message.GroupID == "" {
		word = Keyword(it.Message.Text)
	}
	optOutWords := c.OptOut
	if len(optOutWords) == 0 {
		optOutWords = DefaultOptOut
	}
	optInWords := c.OptIn
	if len(optInWords) == 0 {
		optInWords = DefaultOptIn
	}
	switch {
	case !out && slices.Contains(optOutWords, word):
		// Record in the durable privacy ledger first for F-094 durability, then
		// queue the idempotent confirmation before updating the DB state so a
		// transient outbox error leaves the incoming opt-out retryable.
		if err := ledger.Record(ctx, rt.e.opts.Home, rt.db, rt.tenant, id.Principal, ledger.OptOut); err != nil {
			return false, err
		}
		if err := rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "optout:" + it.ID,
			Channel:        it.Message.Channel,
			Account:        it.Message.Account,
			ChatID:         it.Message.ChatID,
			ReplyTo:        it.Message.PlatformID,
			Text:           fmt.Sprintf(textOptOut, strings.ToUpper(optInWords[0])),
		}); err != nil {
			return false, err
		}
		if err := rt.router.SetOptOut(ctx, id.Principal, true); err != nil {
			return false, err
		}
		rt.recordAudit(ctx, id, "opt_out", core.Allow, "contact opted out")
	case out && slices.Contains(optInWords, word):
		if err := ledger.Record(ctx, rt.e.opts.Home, rt.db, rt.tenant, id.Principal, ledger.OptIn); err != nil {
			return false, err
		}
		if err := rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "optin:" + it.ID,
			Channel:        it.Message.Channel,
			Account:        it.Message.Account,
			ChatID:         it.Message.ChatID,
			ReplyTo:        it.Message.PlatformID,
			Text:           textOptIn,
		}); err != nil {
			return false, err
		}
		if err := rt.router.SetOptOut(ctx, id.Principal, false); err != nil {
			return false, err
		}
		rt.recordAudit(ctx, id, "opt_out", core.Allow, "contact opted in again")
	case out:
		rt.recordAudit(ctx, id, "opt_out", core.Deny, "contact opted out")
	default:
		return false, nil
	}
	return true, rt.redactInbox(ctx, itemIDs)
}

func isProactiveOrTemplate(id core.Identity, msg core.OutboundMessage) bool {
	if strings.HasPrefix(msg.IdempotencyKey, outbox.AlertPrefix) {
		return false
	}
	if msg.Template != nil || strings.HasPrefix(msg.IdempotencyKey, TemplateKeyPrefix) {
		return true
	}
	if strings.HasPrefix(msg.IdempotencyKey, "send_message:") ||
		strings.HasPrefix(msg.IdempotencyKey, "reminder:") ||
		strings.HasPrefix(msg.IdempotencyKey, "job:") {
		return true
	}
	return id.Origin == core.OriginJob
}

// checkRecipientOptOut enforces Ley 1581: opted-out contacts never receive
// proactive or template messages.
func (rt *runtime) checkRecipientOptOut(ctx context.Context, id core.Identity, msg core.OutboundMessage) error {
	if !isProactiveOrTemplate(id, msg) {
		return nil
	}
	if strings.HasPrefix(msg.IdempotencyKey, "reminder:") && id.Principal != "" {
		state, err := rt.router.Consent(ctx, id.Principal)
		if err != nil && !errors.Is(err, router.ErrUnknownContact) {
			return err
		}
		if err == nil && !state.OptOutAt.IsZero() {
			rt.recordAudit(ctx, id, "opt_out", core.Deny, "proactive message refused: contact opted out")
			return fmt.Errorf("%w: %w", core.ErrPermissionDenied, ErrOptedOut)
		}
	}
	if msg.Channel != "" && msg.ChatID != "" {
		recipient, err := rt.router.Find(ctx, msg.Channel, msg.ChatID)
		if err != nil && !errors.Is(err, router.ErrUnknownContact) {
			return err
		}
		if err == nil {
			state, cerr := rt.router.Consent(ctx, recipient)
			if cerr != nil {
				return cerr
			}
			if !state.OptOutAt.IsZero() {
				rt.recordAudit(ctx, id, "opt_out", core.Deny, "proactive/template message refused: recipient opted out")
				return fmt.Errorf("%w: %w", core.ErrPermissionDenied, ErrOptedOut)
			}
		}
		// Fallback for conversations whose principal_id or any user message author
		// opted out (covers group chats where principal_id is empty, webrelay
		// conversation IDs, and legacy direct chats without principal_id).
		var optedOut bool
		qerr := rt.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM conversations cv JOIN contacts c ON c.id = cv.principal_id
			WHERE cv.channel = ? AND cv.account = ? AND cv.chat_id = ? AND c.opt_out_at IS NOT NULL
			UNION ALL
			SELECT 1 FROM conversations cv
			JOIN messages m ON m.conversation_id = cv.id
			JOIN contacts c ON c.id = m.contact_id
			WHERE cv.channel = ? AND cv.account = ? AND cv.chat_id = ? AND m.role = 'user' AND c.opt_out_at IS NOT NULL
		)`, msg.Channel, msg.Account, msg.ChatID, msg.Channel, msg.Account, msg.ChatID).Scan(&optedOut)
		if qerr != nil {
			return qerr
		}
		if optedOut {
			rt.recordAudit(ctx, id, "opt_out", core.Deny, "proactive/template message refused: recipient opted out")
			return fmt.Errorf("%w: %w", core.ErrPermissionDenied, ErrOptedOut)
		}
	}
	return nil
}

// handoffFlow pauses conversations already held by a human and initiates a
// handoff when a contact writes one of the configured handoff keywords.
func (rt *runtime) handoffFlow(ctx context.Context, id core.Identity, it bus.Item, conv core.ConversationID, tainted bool) (bool, error) {
	active, err := rt.handoff.Active(ctx, conv)
	if err != nil {
		return false, err
	}
	msg := it.Message
	if !active {
		if !rt.rtCfg.Handoff.Enabled {
			return false, nil
		}
		keywords := rt.rtCfg.Handoff.Keywords
		if len(keywords) == 0 {
			keywords = DefaultHandoffKeywords
		}
		if msg.GroupID != "" || id.EffectiveTrust() >= core.TrustOwner || !slices.Contains(keywords, Keyword(msg.Text)) {
			return false, nil
		}
		// Notify operator and confirm to contact before recording active state
		// so a crash in between retries idempotently via outbox keys.
		opts, suffix := rt.handoffRouting(ctx, string(id.Principal))
		alertText := fmt.Sprintf("Una persona pidió hablar con alguien (perfil %s, canal %s, chat %s).\n%s",
			id.Profile, msg.Channel, msg.ChatID, HandoffHelp(rt.tenant, conv))
		if opts.Priority == handoff.PriorityHigh {
			alertText = "[PRIORIDAD ALTA] " + alertText
		}
		if opts.OutOfHours {
			alertText += "\n" + outOfHoursNote
		}
		if err := rt.SendAlert(ctx, "handoff:"+it.ID, alertText); err != nil {
			return false, err
		}
		if err := rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "handoff:" + it.ID,
			Channel:        msg.Channel,
			Account:        msg.Account,
			ChatID:         msg.ChatID,
			ReplyTo:        msg.PlatformID,
			Text:           textHandoff,
		}); err != nil {
			return false, err
		}
		started, err := rt.handoff.StartWith(ctx, id, conv, handoff.Request, "", opts)
		if err != nil {
			return false, err
		}
		if started {
			rt.publishHandoff(bus.HandoffStarted, id, msg.Channel, msg.Account, conv, string(handoff.Request)+suffix)
			rt.assignAdvisor(ctx, id, msg.Channel, msg.Account, conv)
		}
	}
	return true, rt.recordForPerson(ctx, id, it, conv, tainted)
}

// recordForPerson records the user message as its own completed turn without
// calling the model so the bot sees the full exchange once the conversation
// returns.
func (rt *runtime) recordForPerson(ctx context.Context, id core.Identity, it bus.Item, conv core.ConversationID, tainted bool) error {
	msg := it.Message
	turn, err := rt.sessions.Open(ctx, conv, it.ID)
	if err != nil || turn.State != session.Running {
		return err
	}
	id.Conversation, id.Turn = conv, turn.ID
	stored, err := rt.ctxMgr.TurnMessages(ctx, id)
	if err != nil {
		return err
	}
	if len(stored) == 0 && (strings.TrimSpace(msg.Text) != "" || len(msg.Attachments) > 0) {
		if err := rt.ctxMgr.Append(ctx, id, userMessageFromInbound(msg, id.Trust), tainted); err != nil {
			return err
		}
	}
	return rt.setTurnState(ctx, turn.ID, session.Done, handoff.TurnNote)
}
