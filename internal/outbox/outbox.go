// Package outbox is the durable outbound queue and per-piece delivery progress
// store of a tenant. One idempotency key yields one row; durable outbox_progress
// rows prevent duplicating text or earlier attachments when a multi-part send
// resumes after a transient failure or restart.
package outbox

import (
	"context"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Item is a claimed outbound message.
type Item struct {
	ID       int64
	Message  core.OutboundMessage
	Attempts int
}

// Outbox is the durable outbound queue of one tenant.
type Outbox interface {
	// Enqueue is a no-op when the idempotency key already exists with the same
	// payload, and returns ErrIdempotencyConflict when the payload differs.
	Enqueue(ctx context.Context, msg core.OutboundMessage) error
	// Claim leases pending or lease-expired items, oldest first.
	Claim(ctx context.Context, limit int, lease time.Duration) ([]Item, error)
	Sent(ctx context.Context, id int64, platformID string) error
	// Fail schedules a retry; a zero retryAt marks the item dead.
	Fail(ctx context.Context, id int64, reason string, retryAt time.Time) error
}
