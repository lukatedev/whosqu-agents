package bus

import (
	"fmt"
	"log/slog"
	"slices"
	"sync"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Event kinds published by the engine.
const (
	TurnDone   = "turn_done"
	TurnFailed = "turn_failed"

	ChannelDegraded = "channel.degraded"
	HandoffStarted  = "handoff.started"
	HandoffMessage  = "handoff.message"
	HandoffReleased = "handoff.released"
	// HandoffAssigned is published when a handoff is given to an advisor. Reason
	// is "auto" (routing) or "manual" (admin); Ref is the advisor's principal id.
	// It carries ids only, never message text or names.
	HandoffAssigned = "handoff.assigned"
	MessageEcho     = "message.echo"

	// Kinds streamed to admin clients (GET /v1/events). Each is published once
	// per real transition and never carries content.
	MessageInbound   = "message.inbound"
	MessageOutbound  = "message.outbound"
	ApprovalPending  = "approval.pending"
	ApprovalResolved = "approval.resolved"
	AgentStatus      = "agent.status"
	BudgetWarning    = "budget.warning"
	PolicyDenied     = "policy.denied"

	// PaymentReview is published when a payment proof is queued for human
	// review; PaymentPriority when a trusted bank confirmation raised a pending
	// review to high priority. Ref is the review id. Neither carries content.
	PaymentReview   = "payment.review"
	PaymentPriority = "payment.priority"

	// CustomerPriority is published when an inbound message comes from a VIP
	// contact or was detected urgent. Reason is "vip" or "urgent"; it carries
	// ids only, never message text, names or the matched keyword.
	CustomerPriority = "customer.priority"

	// KnowledgeProposal is published when takeover learning creates a knowledge
	// base draft from a human handoff. Ref is the draft document id and Reason
	// is "takeover"; it carries ids only, never question or answer text.
	KnowledgeProposal = "knowledge.proposal"

	// OrderCreated is published when a customer starts a draft order and
	// OrderStatus on every status change; AppointmentRequested when a customer
	// asks for an appointment. Ref is the order or appointment id and Reason the
	// new status code; none carries items, amounts, names or notes.
	OrderCreated         = "order.created"
	OrderStatus          = "order.status"
	AppointmentRequested = "appointment.requested"
)

// Event is an in-process notification. It is not durable and carries no content:
// the routing fields below are identifiers and short codes, never message text,
// names or attachments. Publishers must not put content in Reason.
type Event struct {
	Kind     string
	Identity core.Identity
	// Optional routing context; empty when not applicable.
	Channel      string // channel type
	Account      string // channel account
	Conversation string // conversation or chat id
	Reason       string // short machine code, for example "disconnected"
	Ref          string // opaque id of the subject, for example an approval id
}

// Events is the in-process publisher of one tenant. The zero value is usable.
type Events struct {
	mu   sync.Mutex
	subs []func(Event)
}

// Subscribe adds a subscriber. It runs on the publishing goroutine and must
// return quickly.
func (e *Events) Subscribe(f func(Event)) {
	if f == nil {
		return
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.subs = append(e.subs, f)
}

// Publish calls every subscriber in order; a panicking one does not affect the
// others.
func (e *Events) Publish(ev Event) {
	e.mu.Lock()
	subs := slices.Clone(e.subs)
	e.mu.Unlock()
	for _, f := range subs {
		func() {
			defer func() {
				if p := recover(); p != nil {
					// The value may carry content: log only the event kind and panic type.
					slog.Error("bus: event subscriber panicked", "kind", ev.Kind, "panic_type", fmt.Sprintf("%T", p))
				}
			}()
			f(ev)
		}()
	}
}
