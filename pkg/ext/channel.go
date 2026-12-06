package ext

import (
	"context"
	"io"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Handler processes a normalized inbound message delivered by a Channel.
type Handler func(ctx context.Context, msg core.InboundMessage) error

// Channel connects a messaging transport (e.g. wa-bridge, cloudapi, webrelay, fake) to the engine.
type Channel interface {
	Name() string
	Account() string
	Run(ctx context.Context, handle Handler) error
	Send(ctx context.Context, msg core.OutboundMessage) (string, error)
	Fetch(ctx context.Context, att core.Attachment) (io.ReadCloser, error)
}

// Typer is an optional Channel capability for sending typing indicators.
type Typer interface {
	Typing(ctx context.Context, chatID string, active bool) error
}

// ChannelStatus summarizes the live connectivity state of a Channel.
type ChannelStatus struct {
	Connected bool
	Detail    string
}

// Reporter is an optional Channel capability for reporting live health/status.
type Reporter interface {
	Status(ctx context.Context) ChannelStatus
}

// Pairer is an optional Channel capability for interactive device pairing (e.g. QR codes).
type Pairer interface {
	Pair(ctx context.Context, onQR func(code string)) error
}

// ChannelConfig supplies channel instantiation settings.
type ChannelConfig struct {
	Name    string
	Account string
	Tenant  core.TenantID
	Options map[string]any
}

// ChannelFactory constructs a named Channel implementation.
type ChannelFactory interface {
	Kind() string
	New(ctx context.Context, cfg ChannelConfig) (Channel, error)
}
