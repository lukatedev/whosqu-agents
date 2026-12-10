// Package push delivers content-free mobile notifications.
package push

import (
	"context"
	"errors"
	"time"
)

const (
	KindUnifiedPush = "unifiedpush"
	KindNtfy        = "ntfy"
	KindWebhook     = "webhook"
)

// Event contains routing metadata only. ID and Agent must be opaque identifiers.
type Event struct {
	ID    string    `json:"id"`
	Kind  string    `json:"kind"`
	Agent string    `json:"agent"`
	At    time.Time `json:"at"`
}

type Target struct {
	DeviceID string
	Kind     string
	Endpoint string
	Secret   []byte
}

type PushNotifier interface {
	Notify(context.Context, Target, Event) error
}

// Registry maps a target kind to its adapter.
type Registry map[string]PushNotifier

func DefaultRegistry() Registry {
	return Registry{KindUnifiedPush: UnifiedPush{}, KindNtfy: Ntfy{}, KindWebhook: Webhook{}}
}

func (r Registry) Notify(ctx context.Context, target Target, event Event) error {
	notifier := r[target.Kind]
	if notifier == nil {
		return errors.New("unknown push target kind")
	}
	return notifier.Notify(ctx, target, event)
}
