package engine

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels"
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
	var prof core.Profile
	if pc, ok := rt.tCfg.Profiles[id.Profile]; ok {
		prof = pc.Profile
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
	if _, err := rt.inbox.Put(ctx, msg); err != nil {
		return err
	}
	wake(rt.wakeIn)
	return nil
}

func (rt *runtime) dispatchLoop() {
	tick := time.NewTicker(rt.e.opts.Tick)
	defer tick.Stop()
	timer := time.NewTimer(time.Hour)
	defer timer.Stop()

	for {
		if !rt.isPaused(rt.pumpCtx) {
			if err := rt.dispatch(rt.pumpCtx); err != nil && rt.pumpCtx.Err() == nil {
				rt.log.Error("dispatch failed", "error", rt.e.redact(err))
			}
			if err := rt.resumeWaiting(rt.pumpCtx); err != nil && rt.pumpCtx.Err() == nil {
				rt.log.Error("resume waiting failed", "error", rt.e.redact(err))
			}
		}
		var held <-chan time.Time
		if !rt.holdUntil.IsZero() {
			timer.Reset(max(time.Until(rt.holdUntil), time.Millisecond))
			held = timer.C
		}
		select {
		case <-rt.pumpCtx.Done():
			return
		case <-rt.wakeIn:
		case <-tick.C:
		case <-held:
		}
		if held != nil && !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
	}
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
	return m.Vote == nil && len(m.Attachments) == 0 && !strings.HasPrefix(strings.TrimSpace(m.Text), "#")
}

func (rt *runtime) dispatch(ctx context.Context) error {
	var deferred []string
	full := map[string]bool{}
	now := rt.now()
	rt.holdUntil = time.Time{}
	defer func() {
		for _, id := range deferred {
			if err := rt.inbox.Release(context.WithoutCancel(ctx), id); err != nil {
				rt.log.Error("inbox release failed", "error", rt.e.redact(err))
			}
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
	if ctx.Err() != nil {
		return
	}
	each := func(f func(string) error) {
		for _, id := range itemIDs {
			if err := f(id); err != nil && ctx.Err() == nil {
				rt.log.Error("inbox state update failed", "error", rt.e.redact(err))
			}
		}
	}
	if rt.isPaused(ctx) {
		each(func(id string) error { return rt.inbox.Release(ctx, id) })
		return
	}
	if blocked, err := rt.inbox.Blocked(ctx, it.ID); err != nil || blocked {
		each(func(id string) error { return rt.inbox.Release(ctx, id) })
		return
	}
	retryLater, err := rt.handle(ctx, it)
	switch {
	case ctx.Err() != nil:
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
				_, _ = rt.db.ExecContext(ctx, `UPDATE agent_state SET value = ? WHERE key = ? AND value = ''`, opt, questionKey+code)
			} else if strings.HasPrefix(key, approvalPollPrefix) {
				aid := strings.TrimPrefix(key, approvalPollPrefix)
				approve := strings.EqualFold(opt, "Ejecutar") || strings.EqualFold(opt, "Aprobar") || strings.EqualFold(opt, "Approve")
				_, _ = rt.approvals.DecideOwner(ctx, aid, id.Principal, core.OriginDirect, approve)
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
			if errors.Is(err, hitl.ErrNotFound) || errors.Is(err, hitl.ErrExpired) || errors.Is(err, hitl.ErrNotPending) || errors.Is(err, hitl.ErrNotApprover) {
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

	// 6. Public consent gate (Ley 1581) if configured.
	if pc.Profile.Kind == core.ProfilePublic && rt.rtCfg.Consent.Enabled && rt.rtCfg.Consent.Version != "" {
		c, err := rt.router.Consent(ctx, m.Principal)
		if err == nil && c.Required(pc.Profile, rt.rtCfg.Consent.Version) {
			if rt.matchesConsentAccept(msg.Text) {
				if err := rt.router.RecordConsent(ctx, m.Principal, rt.rtCfg.Consent.Version, true); err != nil {
					return true, err
				}
				_ = rt.send(ctx, id, core.OutboundMessage{
					TenantID:       rt.tenant,
					IdempotencyKey: "consent-ok:" + it.ID,
					Channel:        msg.Channel,
					Account:        msg.Account,
					ChatID:         msg.ChatID,
					Text:           "Gracias. ¿En qué podemos ayudarte?",
				})
				return false, nil
			}
			notice := rt.consentNotice()
			_ = rt.send(ctx, id, core.OutboundMessage{
				TenantID:       rt.tenant,
				IdempotencyKey: "consent-ask:" + it.ID,
				Channel:        msg.Channel,
				Account:        msg.Account,
				ChatID:         msg.ChatID,
				Text:           notice,
			})
			return false, nil
		}
	}

	// 7. Open/get conversation and check active human handoff.
	convID, err := rt.sessions.Conversation(ctx, msg, pc.Profile.ID, m.Principal)
	if err != nil {
		return true, err
	}
	if active, err := rt.handoff.Active(ctx, convID); err != nil {
		return true, err
	} else if active {
		// Record user message into transcript but do not run the model while a human owns the chat.
		id.Conversation = convID
		_ = rt.ctxMgr.Append(ctx, id, userMessageFromInbound(msg, id.Trust), id.Trust == core.TrustUntrusted)
		return false, nil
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
			tainted := verdict.Taint || id.Trust == core.TrustUntrusted
			if err := rt.ctxMgr.Append(ctx, id, uMsg, tainted); err != nil {
				return true, err
			}
		}
	}

	return rt.runTurn(ctx, id, pc.Profile, msg, turn.ID)
}

func (rt *runtime) runTurn(ctx context.Context, id core.Identity, prof core.Profile, msg core.InboundMessage, turnID core.TurnID) (bool, error) {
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
		_ = rt.sessions.SetState(ctx, turnID, session.WaitingApproval, susp.ApprovalID)
		rt.notifyApprovalPending(ctx, id, msg, susp.ApprovalID)
		return false, nil
	}
	if err != nil {
		_ = rt.sessions.SetState(ctx, turnID, session.Failed, err.Error())
		return true, err
	}

	replyText := extractAssistantText(res.Reply)
	if strings.TrimSpace(replyText) != "" {
		// Run Reply hooks FAIL-CLOSED: if any Reply hook returns an error,
		// fail the turn and NEVER send the unverified reply!
		for _, rh := range rt.e.opts.ReplyHooks {
			if rh == nil {
				continue
			}
			next, rerr := rh(ctx, id, replyText)
			if rerr != nil {
				rt.recordAudit(ctx, id, "reply_hook", core.Deny, rerr.Error())
				_ = rt.sessions.SetState(ctx, turnID, session.Failed, "reply hook failed: "+rerr.Error())
				return false, fmt.Errorf("engine: reply hook failed closed: %w", rerr)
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
			if err := rt.send(ctx, id, outMsg); err != nil {
				_ = rt.sessions.SetState(ctx, turnID, session.Failed, err.Error())
				return false, err
			}
		}
	}
	_ = rt.sessions.SetState(ctx, turnID, session.Done, "")
	return false, nil
}

func (rt *runtime) notifyApprovalPending(ctx context.Context, id core.Identity, msg core.InboundMessage, approvalID string) {
	pending, err := rt.approvals.Pending(ctx)
	if err != nil {
		return
	}
	idx := slices.IndexFunc(pending, func(a hitl.Approval) bool { return a.ID == approvalID })
	if idx < 0 {
		return
	}
	a := pending[idx]
	prompt := hitl.FormatPrompt(a)
	// Send approval prompt to owner alert destinations if configured, else to direct chat.
	if rt.rtCfg.Alerts != nil && len(rt.rtCfg.Alerts.Destinations) > 0 {
		_ = rt.SendAlert(ctx, "approval:"+a.ID, prompt)
		return
	}
	if msg.GroupID == "" && msg.Channel != "" && msg.ChatID != "" {
		_ = rt.send(ctx, id, core.OutboundMessage{
			TenantID:       rt.tenant,
			IdempotencyKey: "approval-prompt:" + a.ID,
			Channel:        msg.Channel,
			Account:        msg.Account,
			ChatID:         msg.ChatID,
			Text:           prompt,
		})
	}
}

func (rt *runtime) resumeWaiting(ctx context.Context) error {
	waiting, err := rt.sessions.Waiting(ctx)
	if err != nil {
		return err
	}
	for _, t := range waiting {
		// Check if the approval for this turn has been decided.
		var state string
		err := rt.db.QueryRowContext(ctx, `SELECT state FROM approvals WHERE turn_id = ? ORDER BY created_at DESC LIMIT 1`, string(t.ID)).Scan(&state)
		if err != nil || state == "pending" {
			continue
		}
		var ch, acct, chatID, groupID, profileID, principalID string
		err = rt.db.QueryRowContext(ctx, `SELECT channel, account, chat_id, group_id, profile_id, principal_id FROM conversations WHERE id = ?`,
			string(t.Conversation)).Scan(&ch, &acct, &chatID, &groupID, &profileID, &principalID)
		if err != nil {
			continue
		}
		pc, ok := rt.tCfg.Profiles[core.ProfileID(profileID)]
		if !ok {
			continue
		}
		trust, err := rt.resolveCurrentTrust(ctx, pc.Profile.ID, core.PrincipalID(principalID))
		if err != nil {
			continue
		}
		origin := core.OriginDirect
		if groupID != "" {
			origin = core.OriginGroup
		}
		id, err := core.NewIdentity(rt.tenant, pc.Profile, core.PrincipalID(principalID), trust, origin, t.Conversation, t.ID)
		if err != nil {
			continue
		}
		msg := core.InboundMessage{Channel: ch, Account: acct, ChatID: chatID, GroupID: groupID}
		rt.submit(chatKey(msg), "resume:"+string(t.ID), func() {
			_, _ = rt.runTurn(rt.workCtx, id, pc.Profile, msg, t.ID)
		})
	}
	return nil
}

// outboxLoop delivers durable outbox messages and alerts.
// CRITICAL INTEGRATION NOTE: every channel Send MUST receive
// ctx = channels.WithOutboxID(ctx, item.ID) so durable outbox_progress works!
func (rt *runtime) outboxLoop() {
	tick := time.NewTicker(rt.e.opts.Tick)
	defer tick.Stop()
	for {
		rt.flushOutbox(rt.pumpCtx)
		select {
		case <-rt.pumpCtx.Done():
			return
		case <-rt.wakeOut:
		case <-tick.C:
		}
	}
}

func (rt *runtime) flushOutbox(ctx context.Context) {
	deliver := func(items []outbox.Item) {
		for _, it := range items {
			if ctx.Err() != nil {
				return
			}
			ch := rt.e.channel(channelKey{tenant: rt.tenant, kind: it.Message.Channel, account: it.Message.Account})
			if ch == nil {
				var retryAt time.Time
				if it.Attempts < outbox.MaxClaimAttempts {
					retryAt = rt.now().Add(rt.backoff(it.Attempts))
				}
				_ = rt.outbox.Fail(ctx, it.ID, "channel unavailable", retryAt)
				continue
			}
			// Always attach the outbox ID for durable multi-piece resume.
			sendCtx := channels.WithOutboxID(ctx, it.ID)
			platID, err := ch.Send(sendCtx, it.Message)
			if err != nil {
				var retryAt time.Time
				if !errors.Is(err, channels.ErrPermanent) && it.Attempts < outbox.MaxClaimAttempts {
					retryAt = rt.now().Add(rt.backoff(it.Attempts))
				}
				_ = rt.outbox.Fail(ctx, it.ID, rt.e.redact(err), retryAt)
				continue
			}
			_ = rt.outbox.Sent(ctx, it.ID, platID)
			if it.Message.Poll != nil && platID != "" {
				rt.bindPollPlatformID(ctx, it.Message.IdempotencyKey, platID)
			}
		}
	}
	// Alerts are delivered even while paused.
	if alerts, err := rt.outbox.ClaimAlerts(ctx, 20, 2*time.Minute); err == nil && len(alerts) > 0 {
		deliver(alerts)
	}
	if !rt.isPaused(ctx) {
		if msgs, err := rt.outbox.ClaimMessages(ctx, 20, 2*time.Minute); err == nil && len(msgs) > 0 {
			deliver(msgs)
		}
	}
}

func (rt *runtime) matchesConsentAccept(text string) bool {
	norm := strings.ToLower(strings.TrimSpace(text))
	if norm == "" {
		return false
	}
	accepts := rt.rtCfg.Consent.Accept
	if len(accepts) == 0 {
		accepts = []string{"acepto", "accept", "si", "sí"}
	}
	for _, a := range accepts {
		if norm == strings.ToLower(strings.TrimSpace(a)) {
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
