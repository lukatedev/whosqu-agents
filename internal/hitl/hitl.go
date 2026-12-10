// Package hitl manages direct-chat-only, origin-bound human approvals for
// sensitive and external tool calls and implements ext.ApprovalGate.
package hitl

import (
	"context"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Request describes a tool call requiring human approval.
type Request struct {
	Identity        core.Identity
	Call            core.ToolCall
	Effect          core.Effect   // zero defaults to EffectExternal
	Execution       bool          // from core.ToolDef.Execution; host-execution approvals are decided only by the live owner
	SummaryRedacted string        // optional caller-supplied redacted summary; always re-redacted
	TTL             time.Duration // zero defaults to MaxTTL
}

// Approval is a persisted approval request bound to its full origin.
type Approval struct {
	ID                  string
	Request             Request
	ArgsHash            string
	ArgsSummaryRedacted string
	State               string
	DecidedBy           core.PrincipalID
	DecidedAt           time.Time
	ExpiresAt           time.Time
}

// Approvals stores and enforces human approvals for one tenant.
type Approvals interface {
	Create(ctx context.Context, r Request) (Approval, error)
	// Decide accepts only an allowlisted approver from a direct chat (OriginDirect),
	// once, before expiry. Group approvals are always rejected.
	Decide(ctx context.Context, approvalID string, approver core.PrincipalID, origin core.TurnOrigin, approve bool) (Approval, error)
	// Consume succeeds at most once for an approved request whose full origin
	// (tenant, profile, principal, turn, call id, tool, args hash) matches.
	Consume(ctx context.Context, approvalID string, id core.Identity, call core.ToolCall) (core.ApprovalReceipt, error)
}
