package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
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
	return fmt.Sprintf("The business is closed right now. It reopens on %s (agent time zone). Keep answering normally, "+
		"but if the customer needs a person, say that the team will follow up when the business reopens; "+
		"do not promise an immediate human reply.", reopen.In(rt.loc).Format("Monday 2006-01-02 15:04 MST"))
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
