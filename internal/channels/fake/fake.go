package fake

import (
	"bytes"
	"context"
	"errors"
	"io"
	"slices"
	"strconv"
	"sync"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Channel records what is sent and lets a test deliver inbound messages.
type Channel struct {
	account string
	tenant  core.TenantID // when set, messages of other tenants are refused

	// OnSend, when set before Run, is called for every delivered message.
	OnSend func(core.OutboundMessage)

	mu      sync.Mutex
	handle  channels.Handler
	changed chan struct{} // closed and replaced on every state change
	sent    []core.OutboundMessage
	fail    []error
	files   map[string][]byte
}

var _ channels.Channel = (*Channel)(nil)

// Kind is the channel kind of the fake adapter.
const Kind = "fake"

// Factory builds fake channels for the engine assembly.
type Factory struct{}

// Kind implements ext.ChannelFactory.
func (Factory) Kind() string { return Kind }

// New implements ext.ChannelFactory.
func (Factory) New(_ context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	if err := channels.CheckOptions(cfg); err != nil {
		return nil, err
	}
	c := New(cfg.Account)
	c.tenant = cfg.Tenant
	return c, nil
}

var _ ext.ChannelFactory = Factory{}

// SetTenant binds the channel to a tenant.
func (c *Channel) SetTenant(t core.TenantID) { c.mu.Lock(); c.tenant = t; c.mu.Unlock() }

// New returns a channel for an account.
func New(account string) *Channel {
	return &Channel{account: account, changed: make(chan struct{}), files: map[string][]byte{}}
}

// Name implements channels.Channel.
func (c *Channel) Name() string { return Kind }

// Account implements channels.Channel.
func (c *Channel) Account() string { return c.account }

// Run implements channels.Channel: it accepts deliveries until ctx ends.
func (c *Channel) Run(ctx context.Context, handle channels.Handler) error {
	c.set(func() { c.handle = handle })
	defer c.set(func() { c.handle = nil })
	<-ctx.Done()
	return ctx.Err()
}

// Deliver waits for Run and hands msg to the engine, filling in the channel and
// account. A nil error means the engine acknowledged it.
func (c *Channel) Deliver(ctx context.Context, msg core.InboundMessage) error {
	msg.Channel, msg.Account = c.Name(), c.account
	for {
		c.mu.Lock()
		handle, changed := c.handle, c.changed
		c.mu.Unlock()
		if handle != nil {
			return handle(ctx, msg)
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// FailNext makes the next sends return these errors, one each.
func (c *Channel) FailNext(errs ...error) {
	c.set(func() { c.fail = append(c.fail, errs...) })
}

// Send implements channels.Channel.
func (c *Channel) Send(_ context.Context, msg core.OutboundMessage) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if msg.Channel != c.Name() || msg.Account != c.account {
		return "", errors.Join(channels.ErrPermanent, errors.New("fake: message for another channel"))
	}
	if c.tenant != "" {
		if err := channels.CheckTenant(c.tenant, msg.TenantID); err != nil {
			return "", err
		}
	}
	if len(c.fail) > 0 {
		err := c.fail[0]
		c.fail = c.fail[1:]
		return "", err
	}
	c.sent = append(c.sent, msg)
	if c.OnSend != nil {
		c.OnSend(msg)
	}
	c.notify()
	return "fake-" + strconv.Itoa(len(c.sent)), nil
}

// Sent returns the delivered messages.
func (c *Channel) Sent() []core.OutboundMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.sent)
}

// WaitSent waits until at least n messages were delivered.
func (c *Channel) WaitSent(ctx context.Context, n int) ([]core.OutboundMessage, error) {
	for {
		c.mu.Lock()
		sent, changed := slices.Clone(c.sent), c.changed
		c.mu.Unlock()
		if len(sent) >= n {
			return sent, nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return sent, ctx.Err()
		}
	}
}

// SetFile defines the content behind an attachment reference.
func (c *Channel) SetFile(ref string, content []byte) {
	c.set(func() { c.files[ref] = content })
}

// Fetch implements channels.Channel.
func (c *Channel) Fetch(_ context.Context, att core.Attachment) (io.ReadCloser, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	b, ok := c.files[att.Ref]
	if !ok {
		return nil, errors.New("fake: unknown attachment")
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (c *Channel) set(f func()) {
	c.mu.Lock()
	defer c.mu.Unlock()
	f()
	c.notify()
}

func (c *Channel) notify() {
	close(c.changed)
	c.changed = make(chan struct{})
}
