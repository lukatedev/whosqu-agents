// Package bus provides the in-process event bus and the durable inbox.
// Delivery is at-least-once with deduplication on (channel, account, platform_id).
package bus

import (
	"context"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Item is a claimed inbound message.
type Item struct {
	ID         string
	Message    core.InboundMessage
	Attempts   int
	ReceivedAt time.Time
	Merged     []string
}

// Inbox is the durable inbound queue of one tenant.
type Inbox interface {
	// Put stores msg; duplicate reports that it was already stored.
	Put(ctx context.Context, msg core.InboundMessage) (duplicate bool, err error)
	// Claim leases pending or lease-expired items, oldest first.
	Claim(ctx context.Context, limit int, lease time.Duration) ([]Item, error)
	Done(ctx context.Context, id string) error
	// Fail schedules a retry; a zero retryAt marks the item dead.
	Fail(ctx context.Context, id, reason string, retryAt time.Time) error
}
