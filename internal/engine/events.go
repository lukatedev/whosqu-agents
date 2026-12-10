package engine

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Stream events carry identifiers and short codes only. Publishing runs on the
// caller's goroutine, never fails and never blocks (bus subscribers must be quick).

// publishEvent announces one real transition of this tenant.
func (rt *runtime) publishEvent(kind string, id core.Identity, channel, account string, conv core.ConversationID, reason, ref string) {
	if id.Tenant == "" {
		id.Tenant = rt.tenant
	}
	if conv == "" {
		conv = id.Conversation
	}
	rt.e.events.Publish(bus.Event{Kind: kind, Identity: id, Channel: channel, Account: account,
		Conversation: string(conv), Reason: reason, Ref: ref})
}

// publishApprovalResolved announces an approval decision.
func (rt *runtime) publishApprovalResolved(id core.Identity, channel, account, approvalID string, approved bool) {
	reason := "denied"
	if approved {
		reason = "approved"
	}
	rt.publishEvent(bus.ApprovalResolved, id, channel, account, "", reason, approvalID)
}

// publishAgentStatus announces an effective pause or resume of a tenant.
func (e *Engine) publishAgentStatus(tenant core.TenantID, paused bool) {
	reason := "resumed"
	if paused {
		reason = "paused"
	}
	e.events.Publish(bus.Event{Kind: bus.AgentStatus, Identity: core.Identity{Tenant: tenant}, Reason: reason})
}

// policyAudit publishes policy.denied for every tool call the policy refused,
// after the audit row is written. It wraps the logger handed to the turn loop.
type policyAudit struct {
	audit.Logger
	rt *runtime
}

func (a policyAudit) Record(ctx context.Context, ev audit.Event) error {
	err := a.Logger.Record(ctx, ev)
	if err == nil && ev.Decision == core.Deny {
		switch {
		case strings.HasPrefix(ev.Reason, "denied by policy:"):
			a.rt.publishEvent(bus.PolicyDenied, ev.Identity, "", "", "", "tool_policy", "")
		case ev.Reason == "tool is not available": // the registry hides tools the profile or trust cannot use
			a.rt.publishEvent(bus.PolicyDenied, ev.Identity, "", "", "", "tool_unavailable", "")
		}
	}
	return err
}

// budgetWarnings makes budget.warning fire once per tenant, day and threshold.
type budgetWarnings struct {
	mu   sync.Mutex
	seen map[string]string // key -> day
}

func (b *budgetWarnings) first(tenant core.TenantID, day string, percent int) bool {
	key := fmt.Sprintf("%s|%s|%d", tenant, day, percent)
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, ok := b.seen[key]; ok {
		return false
	}
	if b.seen == nil {
		b.seen = map[string]string{}
	}
	if len(b.seen) >= 4096 {
		// Drop entries older than two days so the map stays bounded.
		if t, err := time.Parse(time.DateOnly, day); err == nil {
			cutoff := t.AddDate(0, 0, -2).Format(time.DateOnly)
			for k, d := range b.seen {
				if d < cutoff {
					delete(b.seen, k)
				}
			}
		}
	}
	b.seen[key] = day
	return true
}

// budgetNotifier is the budget ledger callback of one tenant.
func (rt *runtime) budgetNotifier(day string, percent int) {
	if !rt.e.budgetWarned.first(rt.tenant, day, percent) {
		return
	}
	rt.publishEvent(bus.BudgetWarning, core.Identity{Tenant: rt.tenant}, "", "", "", fmt.Sprintf("threshold_%d", percent), day)
}
