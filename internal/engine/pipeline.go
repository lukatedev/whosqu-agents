package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const claimLease = time.Hour

// send routes EVERY internal and external outbound message through StagePreOutbound
// before enqueueing it into the tenant's durable outbox.
func (rt *runtime) send(ctx context.Context, id core.Identity, msg core.OutboundMessage) error {
	if msg.TenantID == "" {
		msg.TenantID = rt.tenant
	}
	if msg.TenantID != rt.tenant {
		return core.ErrInvalidIdentity
	}
	if id.Tenant == "" {
		id.Tenant = rt.tenant
	}
	msg = redactOutbound(msg)
	var prof core.Profile
	if pc, ok := rt.tCfg.Profiles[id.Profile]; ok {
		prof = pc.Profile
	}
	if err := rt.checkRecipientOptOut(ctx, id, msg); err != nil {
		return err
	}
	msg, err := rt.routeAgentOutbound(ctx, id, msg)
	if err != nil {
		return err
	}
	verdict := rt.hooks.Run(ctx, ext.Event{
		Stage:    ext.StagePreOutbound,
		Identity: id,
		Profile:  prof,
		Outbound: &msg,
	})
	if verdict.Decision != core.Allow {
		rt.recordAudit(ctx, id, string(ext.StagePreOutbound), core.Deny, verdict.Reason)
		return fmt.Errorf("%w: %s", core.ErrPermissionDenied, verdict.Reason)
	}
	if err := rt.outbox.Enqueue(ctx, msg); err != nil {
		return err
	}
	wake(rt.wakeOut)
	return nil
}

// redactOutbound strips credentials (not e-mails or phone numbers) from the text a message
// carries before hooks see it and before it is enqueued. Ext hooks cannot rewrite content, so
// this is the single deterministic choke point for every outbound message.
func redactOutbound(msg core.OutboundMessage) core.OutboundMessage {
	msg.Text = audit.RedactSecrets(msg.Text)
	if msg.Poll != nil {
		poll := *msg.Poll
		poll.Question = audit.RedactSecrets(poll.Question)
		poll.Options = slices.Clone(poll.Options)
		for i, o := range poll.Options {
			poll.Options[i] = audit.RedactSecrets(o)
		}
		msg.Poll = &poll
	}
	return msg
}

// receive validates, routes, rate-limits, checks PreInbound hooks, and stores
// an inbound message into the durable inbox.
func (rt *runtime) receive(ctx context.Context, msg core.InboundMessage) error {
	drop := func(id core.Identity, reason string) error {
		rt.recordAudit(ctx, id, "inbound", core.Deny, reason)
		return nil
	}
	if msg.PlatformID == "" || msg.ChatID == "" {
		return drop(core.Identity{Tenant: rt.tenant}, "message without id or chat")
	}
	m, err := rt.router.Route(ctx, msg)
	if errors.Is(err, router.ErrDropped) {
		return drop(core.Identity{Tenant: rt.tenant}, "unknown sender")
	}
	if err != nil {
		return err
	}
	// Ensure every contact has an audit_hmac_salt populated on creation.
	if err := ensureContactAuditSalt(ctx, rt.db, m.Principal); err != nil {
		return err
	}
	pc, ok := rt.tCfg.Profiles[m.Profile]
	if !ok {
		return drop(core.Identity{Tenant: rt.tenant}, "unknown profile")
	}
	id, err := m.Identity(pc.Profile, "", "")
	if err != nil {
		return drop(core.Identity{Tenant: rt.tenant}, "invalid identity")
	}
	if !rt.limiter.Allow(id, chatKey(msg)) {
		return drop(id, "rate limit")
	}
	v := rt.hooks.Run(ctx, ext.Event{
		Stage:    ext.StagePreInbound,
		Identity: id,
		Profile:  pc.Profile,
		Inbound:  &msg,
	})
	if v.Decision != core.Allow {
		if err := ctx.Err(); err != nil {
			return err
		}
		rt.recordAudit(ctx, id, string(ext.StagePreInbound), core.Deny, v.Reason)
		return nil
	}
	if rt.isPaused(ctx) {
		var waiting int
		if err := rt.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM inbox WHERE state IN ('pending', 'claimed')`).Scan(&waiting); err != nil {
			return fmt.Errorf("engine: backlog: %w", err)
		}
		if waiting >= rt.e.opts.PausedBacklog {
			return drop(id, "agent is paused and backlog is full")
		}
	}
	dup, err := rt.inbox.Put(ctx, msg)
	if err != nil {
		return err
	}
	if !dup {
		rt.publishEvent(bus.MessageInbound, id, msg.Channel, msg.Account, "", "", "")
	}
	wake(rt.wakeIn)
	return nil
}

func (rt *runtime) dispatchLoop() {
	rt.pump(rt.wakeIn, func(ctx context.Context) (time.Time, error) {
		paused, err := rt.pauseStatus(ctx)
		if err != nil || paused.Effective() {
			return time.Time{}, err
		}
		started := rt.now()
		if err := errors.Join(rt.dispatch(ctx), rt.resumeWaiting(ctx)); err != nil {
			return time.Time{}, err
		}
		next, err := rt.inbox.NextWake(ctx, started)
		return firstDeadline(next, rt.holdUntil), err
	})
}

func (rt *runtime) submit(chat, key string, job func()) bool {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	if rt.inflight[key] {
		return false
	}
	ok := rt.actors.Submit(chat, func() {
		defer func() {
			rt.mu.Lock()
			delete(rt.inflight, key)
			rt.mu.Unlock()
			wake(rt.wakeIn)
		}()
		job()
	})
	if ok {
		rt.inflight[key] = true
	}
	return ok
}

func (rt *runtime) mergeable(it bus.Item) bool {
	m := it.Message
	if m.Vote != nil || len(m.Attachments) > 0 || strings.TrimSpace(m.Text) == "" {
		return false
	}
	if strings.HasPrefix(strings.TrimSpace(m.Text), "#") {
		return false
	}
	if _, _, ok := hitl.ParseCommand(m.Text); ok {
		return false
	}
	if router.DetectDataRight(m) != router.DataRightNone {
		return false
	}
	kw := Keyword(m.Text)
	if rt.rtCfg.Consent.Enabled {
		optOut := rt.rtCfg.Consent.OptOut
		if len(optOut) == 0 {
			optOut = DefaultOptOut
		}
		optIn := rt.rtCfg.Consent.OptIn
		if len(optIn) == 0 {
			optIn = DefaultOptIn
		}
		if slices.Contains(optOut, kw) || slices.Contains(optIn, kw) || rt.matchesConsentAccept(m.Text) {
			return false
		}
	}
	if rt.rtCfg.Handoff.Enabled {
		handoffWords := rt.rtCfg.Handoff.Keywords
		if len(handoffWords) == 0 {
			handoffWords = DefaultHandoffKeywords
		}
		if slices.Contains(handoffWords, kw) {
			return false
		}
	}
	return true
}

func (rt *runtime) dispatch(ctx context.Context) error {
	var deferred []string
	full := map[string]bool{}
	now := rt.now()
	rt.holdUntil = time.Time{}
	defer func() {
		if err := rt.inbox.ReleaseBatch(context.WithoutCancel(ctx), deferred); err != nil {
			rt.log.Error("inbox release failed", "error", rt.e.redact(err))
		}
	}()
	for {
		items, err := rt.inbox.Claim(ctx, 100, claimLease)
		if err != nil || len(items) == 0 {
			return err
		}
		for _, u := range planUnits(items, rt.mergeable, rt.rtCfg.Debounce.Delay, rt.rtCfg.Debounce.MaxHold) {
			chat := chatKey(u.items[0].Message)
			if !u.readyAt.IsZero() && u.readyAt.After(now) {
				if rt.holdUntil.IsZero() || u.readyAt.Before(rt.holdUntil) {
					rt.holdUntil = u.readyAt
				}
				full[chat] = true
				for _, it := range u.items {
					deferred = append(deferred, it.ID)
				}
				continue
			}
			merged, itemIDs := mergeItems(u.items)
			if full[chat] || !rt.submit(chat, merged.ID, func() { rt.processItem(rt.workCtx, merged, itemIDs) }) {
				full[chat] = true
				for _, it := range u.items {
					deferred = append(deferred, it.ID)
				}
			}
		}
	}
}

func (rt *runtime) processItem(ctx context.Context, it bus.Item, itemIDs []string) {
	each := func(f func(string) error) {
		for _, id := range itemIDs {
			if err := f(id); err != nil {
				rt.log.Error("inbox state update failed", "inbox_id", id, "error", rt.e.redact(err))
			}
		}
	}
	release := func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		each(func(id string) error { return rt.inbox.Release(cleanup, id) })
	}
	if ctx.Err() != nil || rt.isPaused(ctx) {
		release()
		return
	}
	if blocked, err := rt.inbox.Blocked(ctx, it.ID); err != nil || blocked {
		if err != nil {
			rt.log.Warn("inbox block check failed", "inbox_id", it.ID, "error", rt.e.redact(err))
		}
		release()
		return
	}
	retryLater, err := rt.handleWithIDs(ctx, it, itemIDs)
	switch {
	case errors.Is(err, errDeferred):
	case ctx.Err() != nil:
		release()
	case err == nil && !retryLater:
		each(func(id string) error { return rt.inbox.Done(ctx, id) })
	default:
		reason := "transient failure"
		if err != nil {
			reason = "engine failure"
			rt.log.Error("turn processing failed", "error", rt.e.redact(err))
		}
		var at time.Time
		if err == nil || it.Attempts < rt.e.opts.TurnTries {
			at = rt.now().Add(rt.backoff(it.Attempts))
		}
		each(func(id string) error { return rt.inbox.Fail(ctx, id, reason, at) })
	}
}

func (rt *runtime) backoff(tries int) time.Duration {
	return min(rt.e.opts.RetryDelay<<min(max(tries-1, 0), 10), 5*time.Minute)
}

// handle executes one dequeued inbox item.
// CRITICAL SECURITY INVARIANT: it re-resolves routing AND re-checks
// StagePreInbound hooks on dequeue so config/policy/profile changes applied via
// Reload take effect immediately for already-queued messages!
func (rt *runtime) handle(ctx context.Context, it bus.Item) (retryLater bool, err error) {
	return rt.handleWithIDs(ctx, it, []string{it.ID})
}

func (rt *runtime) handleWithIDs(ctx context.Context, it bus.Item, itemIDs []string) (retryLater bool, err error) {
	msg := it.Message
	// 1. Re-route under current config.
	m, err := rt.router.Route(ctx, msg)
	if errors.Is(err, router.ErrDropped) {
		rt.recordAudit(ctx, core.Identity{Tenant: rt.tenant}, string(ext.StagePreInbound), core.Deny, "dropped on dequeue after reload")
		return false, nil
	}
	if err != nil {
		return true, err
	}
	if err := ensureContactAuditSalt(ctx, rt.db, m.Principal); err != nil {
		return true, err
	}
	pc, ok := rt.tCfg.Profiles[m.Profile]
	if !ok {
		rt.recordAudit(ctx, core.Identity{Tenant: rt.tenant}, string(ext.StagePreInbound), core.Deny, "profile removed before dequeue")
		return false, nil
	}
	id, err := m.Identity(pc.Profile, "", "")
	if err != nil {
		return false, nil
	}

	// 2. Re-check StagePreInbound on dequeue!
	verdict := rt.hooks.Run(ctx, ext.Event{
		Stage:    ext.StagePreInbound,
		Identity: id,
		Profile:  pc.Profile,
		Inbound:  &msg,
	})
	if verdict.Decision != core.Allow {
		if ctx.Err() != nil {
			return true, ctx.Err()
		}
		rt.recordAudit(ctx, id, string(ext.StagePreInbound), core.Deny, verdict.Reason)
		return false, nil
	}

	// 3. Handle incoming poll votes (owner-only, direct-only, expiry-checked).
	if msg.Vote != nil {
		key, opt, err := rt.readOwnerVote(ctx, id, msg)
		if err != nil {
			return true, err
		}
		if key != "" && opt != "" {
			if strings.HasPrefix(key, askKeyPrefix) {
				code := strings.TrimPrefix(key, askKeyPrefix)
				if _, err := rt.db.ExecContext(ctx, `UPDATE agent_state SET value = ? WHERE key = ? AND value = ''`, opt, questionKey+code); err != nil {
					return true, err
				}
			} else if strings.HasPrefix(key, approvalPollPrefix) {
				aid := strings.TrimPrefix(key, approvalPollPrefix)
				approve := strings.EqualFold(opt, "Ejecutar") || strings.EqualFold(opt, "Aprobar") || strings.EqualFold(opt, "Approve")
				if _, err := rt.approvals.DecideOwner(ctx, aid, id.Principal, core.OriginDirect, approve); err != nil {
					if terminalApprovalError(err) {
						rt.recordAudit(ctx, id, "approval", core.Deny, "owner poll decision rejected")
						return false, nil
					}
					return true, err
				}
				rt.publishApprovalResolved(id, msg.Channel, msg.Account, aid, approve)
				wake(rt.wakeIn)
			}
		}
		return false, nil
	}

	// 4. Handle operator #CODE answers.
	if handled, err := rt.ownerAnswer(ctx, id, msg); handled || err != nil {
		return err != nil, err
	}

	// 5. Handle direct-chat-only HITL approval commands (group chats rejected by DecideFromMessage!).
	if app, matched, err := rt.approvals.DecideFromMessage(ctx, msg, id.Principal); matched {
		if err != nil {
			if errors.Is(err, hitl.ErrNotDirect) {
				rt.recordAudit(ctx, id, "approval", core.Deny, "group chat approval rejected")
				return false, nil
			}
			if terminalApprovalError(err) {
				rt.recordAudit(ctx, id, "approval", core.Deny, "approval decision rejected")
				return false, nil
			}
			return true, err
		}
		replyText := "Solicitud rechazada."
		dec := core.Deny
		if app.State == "approved" {
			replyText = "Solicitud aprobada."
			dec = core.Allow
		}
		rt.recordAudit(ctx, id, "approval", dec, "approval decided")
		rt.publishApprovalResolved(id, msg.Channel, msg.Account, app.ID, app.State == "approved")
		_ = rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "approval-decision:" + app.ID,
			Channel:        msg.Channel,
			Account:        msg.Account,
			ChatID:         msg.ChatID,
			Text:           replyText,
		})
		wake(rt.wakeIn)
		return false, nil
	}

	// 5a. Ley 1581 data-rights commands (opt-out, access, two-step deletion)
	// bypass the model. Identity comes from the routed invocation only.
	if handled, err := rt.dataRights(ctx, id, it, itemIDs); handled || err != nil {
		return err != nil, err
	}

	// 5b. Opt-out / opt-in enforcement (Ley 1581, F-089).
	if handled, err := rt.optOut(ctx, id, it, itemIDs); handled || err != nil {
		return err != nil, err
	}

	// 5c. Post-sale review answers (opt-in per agent).
	if handled, err := rt.captureReview(ctx, id, it, itemIDs); handled || err != nil {
		return err != nil, err
	}

	// 6. Public consent gate (Ley 1581) if configured.
	if pc.Profile.Kind == core.ProfilePublic && rt.rtCfg.Consent.Enabled && rt.rtCfg.Consent.Version != "" {
		c, err := rt.router.Consent(ctx, m.Principal)
		if err != nil {
			return true, err
		}
		if c.Required(pc.Profile, rt.rtCfg.Consent.Version) {
			accept := rt.matchesConsentAccept(msg.Text)
			key := "consent-ask:" + it.ID
			text := rt.consentNotice()
			if accept {
				key = "consent-ok:" + it.ID
				text = "Gracias. ¿En qué podemos ayudarte?"
			}
			// Queue the acknowledgment before recording acceptance so a
			// failed enqueue leaves the incoming acceptance retryable.
			if err := rt.send(ctx, id, core.OutboundMessage{
				TenantID:       rt.tenant,
				IdempotencyKey: key,
				Channel:        msg.Channel,
				Account:        msg.Account,
				ChatID:         msg.ChatID,
				Text:           text,
			}); err != nil {
				return true, err
			}
			if accept {
				if err := rt.router.RecordConsent(ctx, m.Principal, rt.rtCfg.Consent.Version, true); err != nil {
					return true, err
				}
			}
			if err := rt.redactInbox(ctx, itemIDs); err != nil {
				return true, err
			}
			return false, nil
		}
	}

	// 7. Open/get conversation and check active or keyword-triggered human handoff.
	convID, err := rt.sessions.Conversation(ctx, msg, pc.Profile.ID, m.Principal)
	if err != nil {
		return true, err
	}
	tainted := verdict.Taint || id.Trust == core.TrustUntrusted
	received, err := rt.inbox.Received(ctx, itemIDs)
	if err != nil {
		return true, err
	}
	if held, err := rt.heldByReader(ctx, msg, convID, itemIDs, received); err != nil {
		return true, err
	} else if held {
		return false, rt.recordForPerson(ctx, id, it, convID, tainted)
	}
	if n := len(received); n > 0 {
		ctx = withReceived(ctx, received[n-1])
	}
	if reason := rt.inboundPriority(ctx, id, m.Principal, msg.Text); reason != "" {
		ctx = withPriority(ctx, reason)
		rt.publishCustomerPriority(id, msg.Channel, msg.Account, convID, reason)
	}
	if handled, err := rt.handoffFlow(ctx, id, it, convID, tainted); handled || err != nil {
		return err != nil, err
	}

	// 8. Open turn, append user message, and run loop.
	turn, err := rt.sessions.Open(ctx, convID, it.ID)
	if err != nil {
		return true, err
	}
	if turn.State == session.Done {
		return false, nil
	}
	id, err = m.Identity(pc.Profile, convID, turn.ID)
	if err != nil {
		return false, nil
	}
	if turn.State == session.Running {
		existing, err := rt.ctxMgr.TurnMessages(ctx, id)
		if err != nil {
			return true, err
		}
		if len(existing) == 0 {
			uMsg := userMessageFromInbound(msg, id.Trust)
			if err := rt.ctxMgr.Append(ctx, id, uMsg, tainted); err != nil {
				return true, err
			}
		}
	}

	return rt.runTurn(ctx, id, pc.Profile, msg, turn.ID)
}

func terminalApprovalError(err error) bool {
	return errors.Is(err, hitl.ErrNotFound) || errors.Is(err, hitl.ErrExpired) ||
		errors.Is(err, hitl.ErrNotPending) || errors.Is(err, hitl.ErrNotApprover)
}

func (rt *runtime) setTurnState(ctx context.Context, id core.TurnID, state session.State, note string) error {
	if err := rt.sessions.SetState(ctx, id, state, rt.e.tenantRedactor(rt.tenant)(note)); err != nil {
		rt.log.Error("turn state update failed", "turn", id, "state", state, "error", rt.e.redact(err))
		return err
	}
	return nil
}

func (rt *runtime) runTurn(ctx context.Context, id core.Identity, prof core.Profile, msg core.InboundMessage, turnID core.TurnID) (bool, error) {
	defer rt.showTyping(ctx, msg)()
	ctx = context.WithValue(ctx, runtimeContextKey{}, rt.e)
	res, err := rt.loop.Run(ctx, loop.Turn{
		Identity: id,
		Profile:  prof,
		Limits: loop.Limits{
			MaxModelCalls: rt.rtCfg.Memory.MaxModelCalls,
		},
	})
	var susp *loop.SuspendedError
	if errors.As(err, &susp) {
		if err := rt.setTurnState(ctx, turnID, session.WaitingApproval, susp.ApprovalID); err != nil {
			return true, err
		}
		rt.publishEvent(bus.ApprovalPending, id, msg.Channel, msg.Account, "", "", susp.ApprovalID)
		rt.notifyApprovalPending(ctx, id, msg, susp.ApprovalID)
		return false, nil
	}
	if errors.Is(err, core.ErrTruncated) && ctx.Err() == nil {
		// The model could not finish even with a larger budget: tell the
		// customer instead of failing the turn silently.
		res, err = loop.Result{Reply: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: textTruncatedFallback}}}, Usage: res.Usage}, nil
	}
	if err != nil {
		if ctx.Err() != nil {
			return true, err
		}
		return true, errors.Join(err, rt.setTurnState(ctx, turnID, session.Failed, err.Error()))
	}

	if read, err := rt.readDuringTurn(ctx, id, msg); err != nil {
		return true, errors.Join(err, rt.setTurnState(ctx, turnID, session.Failed, err.Error()))
	} else if read {
		return false, rt.setTurnState(ctx, turnID, session.Done, handoff.TurnNote)
	}

	replyText := extractAssistantText(res.Reply)
	if strings.TrimSpace(replyText) != "" {
		rt.ensureClaimedEscalation(ctx, id, msg, replyText)
		rt.ensureOutOfHoursHandoff(ctx, id, msg)
		// Run Reply hooks FAIL-CLOSED: if any Reply hook returns an error,
		// fail the turn and NEVER send the unverified reply!
		for _, rh := range rt.e.opts.ReplyHooks {
			if rh == nil {
				continue
			}
			next, rerr := rh(ctx, id, replyText)
			if rerr != nil {
				rt.recordAudit(ctx, id, "reply_hook", core.Deny, rt.e.tenantRedactor(rt.tenant)(rerr.Error()))
				stateErr := rt.setTurnState(ctx, turnID, session.Failed, "reply hook failed: "+rerr.Error())
				return false, errors.Join(fmt.Errorf("engine: reply hook failed closed: %w", rerr), stateErr)
			}
			replyText = next
		}
		if strings.TrimSpace(replyText) != "" {
			outMsg := core.OutboundMessage{
				TenantID:       rt.tenant,
				IdempotencyKey: "reply:" + string(turnID),
				Channel:        msg.Channel,
				Account:        msg.Account,
				ChatID:         msg.ChatID,
				ReplyTo:        msg.PlatformID,
				Text:           replyText,
			}
			if err := rt.sendReply(ctx, id, msg, outMsg); err != nil {
				return false, errors.Join(err, rt.setTurnState(ctx, turnID, session.Failed, err.Error()))
			}
		}
	}
	return false, rt.setTurnState(ctx, turnID, session.Done, "")
}

func (rt *runtime) notifyApprovalPending(ctx context.Context, id core.Identity, msg core.InboundMessage, approvalID string) {
	pending, err := rt.approvals.Pending(ctx)
	if err != nil {
		rt.log.Error("approval notification lookup failed", "approval", approvalID, "error", rt.e.redact(err))
		return
	}
	idx := slices.IndexFunc(pending, func(a hitl.Approval) bool { return a.ID == approvalID })
	if idx < 0 {
		return
	}
	a := pending[idx]
	prompt := hitl.FormatPrompt(a)
	buttons := approvalButtons(a.ID, prompt)
	// Send approval prompt to owner alert destinations if configured, else to direct chat.
	if rt.rtCfg.Alerts != nil && len(rt.rtCfg.Alerts.Destinations) > 0 {
		if err := rt.sendAlert(ctx, "approval:"+a.ID, prompt, buttons); err != nil {
			rt.log.Warn("approval alert incomplete", "approval", approvalID)
		}
		return
	}
	if msg.GroupID == "" && msg.Channel != "" && msg.ChatID != "" {
		if err := rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "approval-prompt:" + a.ID,
			Channel:        msg.Channel,
			Account:        msg.Account,
			ChatID:         msg.ChatID,
			Text:           prompt,
			Interactive:    buttons,
		}); err != nil {
			rt.log.Warn("approval notification enqueue failed", "approval", approvalID, "error", rt.e.redact(err))
		}
	}
}

// approvalButtons ids are the exact chat commands, so a tap goes through the
// same origin-bound DecideFromMessage as a typed reply. Channels without
// buttons fall back to text, and the prompt already names both commands.
func approvalButtons(code, prompt string) *core.Interactive {
	iv := &core.Interactive{Kind: channels.InteractiveButtons, Body: prompt, Buttons: []core.InteractiveButton{
		{ID: "aprobar " + code, Title: "Aprobar"}, {ID: "denegar " + code, Title: "Denegar"},
	}}
	if channels.ValidateInteractive(iv) != nil {
		return nil
	}
	return iv
}

func (rt *runtime) resumeWaiting(ctx context.Context) error {
	waiting, err := rt.sessions.Waiting(ctx)
	if err != nil {
		return err
	}
	var delayed error
	for _, t := range waiting {
		fail := func(reason string) {
			rt.log.Warn("approval turn cannot resume", "turn", t.ID, "reason", reason)
			delayed = errors.Join(delayed, rt.setTurnState(ctx, t.ID, session.Failed, reason))
		}
		retry := func(reason string, err error) {
			delayed = errors.Join(delayed, fmt.Errorf("approval turn %s: %s: %w", t.ID, reason, err))
		}
		var state string
		err := rt.db.QueryRowContext(ctx, `SELECT state FROM approvals WHERE turn_id = ? ORDER BY created_at DESC LIMIT 1`, string(t.ID)).Scan(&state)
		if errors.Is(err, sql.ErrNoRows) {
			fail("approval missing")
			continue
		}
		if err != nil {
			retry("approval lookup failed", err)
			continue
		}
		if state == "pending" {
			continue
		}
		var ch, acct, chatID, groupID, profileID, principalID string
		err = rt.db.QueryRowContext(ctx, `SELECT channel, account, chat_id, group_id, profile_id, principal_id FROM conversations WHERE id = ?`,
			string(t.Conversation)).Scan(&ch, &acct, &chatID, &groupID, &profileID, &principalID)
		if errors.Is(err, sql.ErrNoRows) {
			fail("conversation missing")
			continue
		}
		if err != nil {
			retry("conversation lookup failed", err)
			continue
		}
		pc, ok := rt.tCfg.Profiles[core.ProfileID(profileID)]
		if !ok {
			fail("profile removed")
			continue
		}
		trust, err := rt.resolveCurrentTrust(ctx, pc.Profile.ID, core.PrincipalID(principalID))
		if err != nil {
			retry("trust lookup failed", err)
			continue
		}
		origin := core.OriginDirect
		if groupID != "" {
			origin = core.OriginGroup
		}
		id, err := core.NewIdentity(rt.tenant, pc.Profile, core.PrincipalID(principalID), trust, origin, t.Conversation, t.ID)
		if err != nil {
			fail("invalid conversation identity")
			continue
		}
		var receivedAt int64
		err = rt.db.QueryRowContext(ctx, "SELECT i.received_at FROM turns t JOIN inbox i ON i.id = t.inbox_id WHERE t.id = ?", string(t.ID)).Scan(&receivedAt)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			retry("message lookup failed", err)
			continue
		}
		turnCtx := rt.workCtx
		if err == nil {
			turnCtx = withReceived(turnCtx, time.UnixMilli(receivedAt))
		}
		msg := core.InboundMessage{Channel: ch, Account: acct, ChatID: chatID, GroupID: groupID}
		rt.submit(chatKey(msg), "resume:"+string(t.ID), func() {
			if _, err := rt.runTurn(turnCtx, id, pc.Profile, msg, t.ID); err != nil {
				rt.log.Warn("resumed approval turn failed", "turn", t.ID, "error", rt.e.redact(err))
			}
		})
	}
	return delayed
}

// outboxLoop delivers durable outbox messages and alerts.
// CRITICAL INTEGRATION NOTE: every channel Send MUST receive
// ctx = channels.WithOutboxID(ctx, item.ID) so durable outbox_progress works!
func (rt *runtime) outboxLoop() {
	rt.pump(rt.wakeOut, rt.flushOutbox)
}

const (
	outboxLease       = 2 * time.Minute
	outboxSendTimeout = 20 * time.Second
	// Channel multipart progress starts at zero. This reserved index records
	// the platform ID after the whole message has been sent.
	outboxDeliveryPiece = 1<<31 - 1
)

func (rt *runtime) flushOutbox(ctx context.Context) (time.Time, error) {
	drain := func(claim func(context.Context, int, time.Duration) ([]outbox.Item, error), alert bool) error {
		for range 20 {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			// Claim one item at a time so queued items do not age in a
			// batch behind a slow send.
			deadline := time.Now().Add(outboxLease)
			items, err := claim(ctx, 1, outboxLease)
			if err != nil {
				return err
			}
			if len(items) == 0 {
				return nil
			}
			rt.deliverOutboxItem(ctx, items[0], deadline, alert)
		}
		return nil
	}
	err := drain(rt.outbox.ClaimAlerts, true)
	ps, pauseErr := rt.pauseStatus(ctx)
	if pauseErr == nil && !ps.Effective() {
		err = errors.Join(err, drain(rt.outbox.ClaimMessages, false))
	}
	if err := errors.Join(err, pauseErr); err != nil {
		return time.Time{}, err
	}
	return rt.outbox.NextWake(ctx, ps.Effective())
}

func (rt *runtime) deliverOutboxItem(ctx context.Context, it outbox.Item, deadline time.Time, alert bool) {
	deadline = deadline.Add(-5 * time.Second)
	if ctx.Err() != nil || !time.Now().Before(deadline) {
		return
	}
	platformID, delivered, err := rt.outbox.Done(ctx, rt.tenant, it.ID, outboxDeliveryPiece)
	if err != nil {
		rt.failOutboxItem(ctx, it, alert, err)
		return
	}
	if !delivered {
		ch := rt.e.channel(channelKey{tenant: rt.tenant, kind: it.Message.Channel, account: it.Message.Account})
		if ch == nil {
			rt.failOutboxItem(ctx, it, alert, errors.New("channel unavailable"))
			return
		}
		sendCtx, cancel := context.WithDeadline(channels.WithOutboxID(ctx, it.ID),
			minTime(deadline, time.Now().Add(outboxSendTimeout)))
		if sendCtx.Err() == nil {
			platformID, err = ch.Send(sendCtx, it.Message)
		} else {
			err = sendCtx.Err()
		}
		cancel()
		if err != nil {
			rt.failOutboxItem(ctx, it, alert, err)
			return
		}
	}

	// The platform has accepted the message. Finish saving the delivery even
	// if the pump was stopped for reload while Send was returning.
	finalizeCtx, cancel := context.WithDeadline(context.WithoutCancel(ctx), minTime(deadline, time.Now().Add(5*time.Second)))
	defer cancel()
	if !delivered && platformID != "" {
		if err := rt.outbox.Mark(finalizeCtx, rt.tenant, it.ID, outboxDeliveryPiece, platformID); err != nil {
			rt.log.Error("outbox delivery progress write failed", "outbox_id", it.ID, "error", rt.e.redact(err))
		}
	}
	if it.Message.Poll != nil {
		if err := rt.bindPollPlatformID(finalizeCtx, it.Message.IdempotencyKey, platformID); err != nil {
			rt.log.Error("outbox poll binding failed", "outbox_id", it.ID, "error", rt.e.redact(err))
			rt.failOutboxItem(finalizeCtx, it, alert, err)
			return
		}
	}
	if err := rt.outbox.Sent(finalizeCtx, it.ID, platformID); err != nil {
		rt.log.Error("outbox sent state write failed", "outbox_id", it.ID, "error", rt.e.redact(err))
		return
	}
	rt.publishEvent(bus.MessageOutbound, core.Identity{Tenant: rt.tenant}, it.Message.Channel, it.Message.Account, "", "", "")
}

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func (rt *runtime) failOutboxItem(ctx context.Context, it outbox.Item, alert bool, err error) {
	if ctx.Err() != nil {
		return
	}
	var retryAt time.Time
	if !errors.Is(err, channels.ErrPermanent) && it.Attempts < outbox.MaxClaimAttempts {
		retryAt = rt.now().Add(rt.backoff(it.Attempts))
	}
	reason := rt.e.redact(err)
	if failErr := rt.outbox.Fail(ctx, it.ID, reason, retryAt); failErr != nil {
		rt.log.Error("outbox failure state write failed", "outbox_id", it.ID, "error", rt.e.redact(failErr))
	} else if alert && retryAt.IsZero() {
		rt.log.Error("owner alert dead-lettered", "outbox_id", it.ID, "error", reason)
	}
	rt.log.Warn("outbox delivery failed", "outbox_id", it.ID, "alert", alert, "error", reason)
}

func (rt *runtime) matchesConsentAccept(text string) bool {
	kw := Keyword(text)
	norm := strings.ToLower(strings.TrimSpace(text))
	if kw == "" && norm == "" {
		return false
	}
	accepts := rt.rtCfg.Consent.Accept
	if len(accepts) == 0 {
		accepts = []string{"acepto", "accept", "si", "sí"}
	}
	for _, a := range accepts {
		if norm == strings.ToLower(strings.TrimSpace(a)) || (kw != "" && kw == Keyword(a)) {
			return true
		}
	}
	return false
}

func (rt *runtime) consentNotice() string {
	if rt.rtCfg.Consent.NoticeFile != "" {
		if b, err := rt.e.opts.Home.ReadTenantFile(rt.tenant, rt.rtCfg.Consent.NoticeFile); err == nil && len(b) > 0 {
			return strings.TrimSpace(string(b))
		}
	}
	if rt.e.opts.Branding != nil {
		return rt.e.opts.Branding.DefaultNotice("es")
	}
	return "Al continuar aceptas el tratamiento de datos personales. Responde 'acepto' para continuar."
}

func userMessageFromInbound(msg core.InboundMessage, trust core.Trust) core.Message {
	parts := make([]core.Part, 0, 1+len(msg.Attachments))
	if msg.Text != "" {
		parts = append(parts, core.Part{Text: msg.Text, Trust: trust})
	}
	for _, a := range msg.Attachments {
		cp := a
		parts = append(parts, core.Part{Attachment: &cp, Trust: trust})
	}
	if len(parts) == 0 {
		parts = append(parts, core.Part{Text: "", Trust: trust})
	}
	return core.Message{Role: core.RoleUser, Parts: parts}
}

func extractAssistantText(m core.Message) string {
	var b strings.Builder
	for _, p := range m.Parts {
		if p.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(p.Text)
		}
	}
	return b.String()
}

// ensureClaimedEscalation guards against phantom escalations: if a public
// assistant reply tells the customer that the team was notified or a person
// will follow up without having called escalate_human, trigger escalation so
// the owner always receives the alert with contact details.
func (rt *runtime) ensureClaimedEscalation(ctx context.Context, id core.Identity, msg core.InboundMessage, replyText string) {
	if id.EffectiveTrust() >= core.TrustOwner || id.Conversation == "" || !replyClaimsTeamFollowUp(replyText) {
		return
	}
	if active, err := rt.handoff.Active(ctx, id.Conversation); err != nil || active {
		return
	}
	summary := strings.TrimSpace(msg.Text)
	if len([]rune(summary)) > 300 {
		summary = string([]rune(summary)[:300]) + "..."
	}
	if summary == "" {
		summary = "Solicitud de contacto detectada en respuesta del asistente."
	}
	if err := (&runtimeEscalator{rt: rt}).Escalate(ctx, id, "contacto solicitado (auto-detectado)", summary); err != nil {
		rt.log.Warn("auto-escalation guard failed", "conversation", id.Conversation, "error", rt.e.redact(err))
	}
}

func replyClaimsTeamFollowUp(reply string) bool {
	low := strings.ToLower(reply)
	for _, cue := range []string{
		"ya les avisé",
		"ya les avise",
		"ya avisé al equipo",
		"ya avise al equipo",
		"ya notifiqué",
		"ya notifique",
		"una persona se pondrá en contacto",
		"una persona se pondra en contacto",
		"una persona se ponga en contacto",
		"el equipo se pondrá en contacto",
		"el equipo se pondra en contacto",
		"el equipo se comunicará",
		"el equipo se comunicara",
		"he avisado al equipo",
		"he notificado al equipo",
		"someone will follow up",
	} {
		if strings.Contains(low, cue) {
			return true
		}
	}
	return false
}
