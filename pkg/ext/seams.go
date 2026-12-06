package ext

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// OutboxProgress tracks per-piece/attachment delivery progress for durable multi-part resume.
// Implemented by internal/outbox; consumed by channels.
type OutboxProgress interface {
	Done(ctx context.Context, tenant core.TenantID, outboxID int64, piece int) (platformID string, ok bool, err error)
	Mark(ctx context.Context, tenant core.TenantID, outboxID int64, piece int, platformID string) error
}

// ApprovalGate enforces direct-only, origin-bound human approvals before sensitive actions.
// Implemented by internal/hitl; consumed by tools and engine assembly.
type ApprovalGate interface {
	Require(ctx context.Context, inv core.Invocation, summaryRedacted string) (core.ApprovalReceipt, error)
}

// ToolCatalog lists the compiled tool names available for template allowlist validation.
// Implemented by internal/tools registry; consumed by internal/templates.
type ToolCatalog interface {
	Names() []string
}
