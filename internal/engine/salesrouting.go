package engine

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Reasons of a customer.priority event.
const (
	priorityVIP    = "vip"
	priorityUrgent = "urgent"
)

type priorityCtxKey struct{}

// withPriority marks ctx as serving a VIP or urgent inbound message so an
// escalation raised in the same turn gets priority high.
func withPriority(ctx context.Context, reason string) context.Context {
	return context.WithValue(ctx, priorityCtxKey{}, reason)
}

func priorityFrom(ctx context.Context) string {
	r, _ := ctx.Value(priorityCtxKey{}).(string)
	return r
}

// businessClosed reports whether the business is closed at now according to
// the client-editable hours, and when it reopens. Missing hours mean open.
// Invalid hours mean open and are logged once per runtime.
func (rt *runtime) businessClosed(now time.Time) (bool, time.Time) {
	b, err := rt.e.opts.Home.Business(rt.tenant)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			rt.warnHoursOnce(err)
		}
		return false, time.Time{}
	}
	open, reopen, err := config.IsOpen(b.Hours, rt.loc, now)
	if err != nil {
		rt.warnHoursOnce(err)
		return false, time.Time{}
	}
	// A good read re-arms the warning so a later breakage is logged again.
	rt.hoursWarned.Store(false)
	return !open, reopen
}

func (rt *runtime) warnHoursOnce(err error) {
	if rt.hoursWarned.CompareAndSwap(false, true) {
		rt.log.Warn("business hours unusable; treating the business as open", "error", rt.e.redact(err))
	}
}

// closedNotice is the one-line system context added while the business is closed.
func (rt *runtime) closedNotice(now time.Time) string {
	closed, reopen := rt.businessClosed(now)
	if !closed {
		return ""
	}
	hours := ""
	if b, err := rt.e.opts.Home.Business(rt.tenant); err == nil {
		if s := hoursSummary(b.Hours); s != "" {
			hours = " Business hours: " + s + " (agent time zone)."
		}
	}
	return fmt.Sprintf("The business is closed right now (out of hours). It reopens on %s (agent time zone).%s "+
		"In your first reply to the customer, say clearly that the business is out of hours, give the opening hours and "+
		"ask what they need. Also ask for their name and how to contact them (phone or the best channel and time). "+
		"Keep answering what you can normally. Once you have the need, name and contact, call escalate_human with a reason "+
		"that includes the need, the name and the contact, so the team sees it when the business reopens. "+
		"Do not promise an immediate human reply: say the team will follow up when the business reopens.",
		reopen.In(rt.loc).Format("Monday 2006-01-02 15:04 MST"), hours)
}

// hoursSummary renders the weekly hours as "Monday-Saturday 08:00-19:00",
// grouping consecutive days with the same range. Closed days are omitted.
func hoursSummary(w config.WeekHours) string {
	names := []string{"Monday", "Tuesday", "Wednesday", "Thursday", "Friday", "Saturday", "Sunday"}
	days := []config.DayHours{w.Monday, w.Tuesday, w.Wednesday, w.Thursday, w.Friday, w.Saturday, w.Sunday}
	var parts []string
	for i := 0; i < len(days); {
		if days[i].Open == "" || days[i].Close == "" {
			i++
			continue
		}
		j := i
		for j+1 < len(days) && days[j+1] == days[i] {
			j++
		}
		label := names[i]
		if j > i {
			label += "-" + names[j]
		}
		parts = append(parts, fmt.Sprintf("%s %s-%s", label, days[i].Open, days[i].Close))
		i = j + 1
	}
	return strings.Join(parts, ", ")
}

// ensureOutOfHoursHandoff guarantees an out_of_hours handoff once the customer
// has answered the out-of-hours questions, even when the model did not call
// escalate_human. The first customer message is only answered (the agent asks
// the need, name and contact); the handoff, which pauses the bot, is created
// from the second customer message on, carrying what the customer wrote.
// An active handoff means it already exists: no duplicates per message.
func (rt *runtime) ensureOutOfHoursHandoff(ctx context.Context, id core.Identity, msg core.InboundMessage) {
	if id.EffectiveTrust() >= core.TrustStaff || id.Conversation == "" || msg.GroupID != "" {
		return
	}
	if closed, _ := rt.businessClosed(rt.now()); !closed {
		return
	}
	if active, err := rt.handoff.Active(ctx, id.Conversation); err != nil || active {
		return
	}
	texts := rt.customerTexts(ctx, id.Conversation)
	if len(texts) < 2 {
		return
	}
	if len(texts) > 5 {
		texts = texts[len(texts)-5:]
	}
	summary := strings.Join(texts, " | ")
	if r := []rune(summary); len(r) > 600 {
		summary = string(r[:600]) + "..."
	}
	if err := (&runtimeEscalator{rt: rt}).Escalate(ctx, id, "fuera de horario: el cliente espera seguimiento", summary); err != nil {
		rt.log.Warn("out-of-hours handoff failed", "conversation", id.Conversation, "error", rt.e.redact(err))
	}
}

// customerTexts returns the text of the customer messages of a conversation, oldest first.
func (rt *runtime) customerTexts(ctx context.Context, conv core.ConversationID) []string {
	rows, err := rt.db.QueryContext(ctx, `SELECT parts_json FROM messages WHERE conversation_id = ? AND role = 'user' ORDER BY seq`, string(conv))
	if err != nil {
		return nil
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var raw string
		var parts []core.Part
		if rows.Scan(&raw) != nil || json.Unmarshal([]byte(raw), &parts) != nil {
			continue
		}
		var b strings.Builder
		for _, p := range parts {
			b.WriteString(p.Text)
		}
		if t := strings.TrimSpace(b.String()); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// contactIsVIP reports the VIP flag of a contact; errors read as not VIP.
func (rt *runtime) contactIsVIP(ctx context.Context, principal string) bool {
	if principal == "" {
		return false
	}
	var vip int
	if err := rt.db.QueryRowContext(ctx, `SELECT vip FROM contacts WHERE id = ?`, principal).Scan(&vip); err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			rt.log.Warn("vip lookup failed; treating the contact as not VIP", "tenant", string(rt.tenant), "error", rt.e.redact(err))
		}
		return false
	}
	return vip == 1
}

// inboundPriority returns "vip", "urgent" or "" for an inbound message from a
// customer-level contact. Staff and owners are never prioritised.
func (rt *runtime) inboundPriority(ctx context.Context, id core.Identity, principal core.PrincipalID, text string) string {
	if id.EffectiveTrust() >= core.TrustStaff {
		return ""
	}
	if rt.contactIsVIP(ctx, string(principal)) {
		return priorityVIP
	}
	if rt.tCfg.Urgency.Detect(text) {
		return priorityUrgent
	}
	return ""
}

// publishCustomerPriority announces a VIP or urgent inbound message. The event
// carries ids and the reason code only, never message text.
func (rt *runtime) publishCustomerPriority(id core.Identity, channel, account string, conv core.ConversationID, reason string) {
	id.Conversation = conv
	rt.publishEvent(bus.CustomerPriority, id, channel, account, conv, reason, "")
}

// handoffRouting returns the options and event-reason suffix for a handoff
// started now: priority high for a VIP contact or an urgent message, and the
// out-of-hours mark while the business is closed.
func (rt *runtime) handoffRouting(ctx context.Context, principal string) (handoff.Options, string) {
	var opts handoff.Options
	suffix := ""
	if priorityFrom(ctx) != "" || rt.contactIsVIP(ctx, principal) {
		opts.Priority = handoff.PriorityHigh
		suffix += ",priority_high"
	}
	if closed, _ := rt.businessClosed(rt.now()); closed {
		opts.OutOfHours = true
		suffix += ",out_of_hours"
	}
	return opts, suffix
}

// outOfHoursNote is appended to the owner alert of an out-of-hours handoff.
const outOfHoursNote = "Nota: la conversación se inició fuera del horario de atención; el cliente espera seguimiento al reabrir."
