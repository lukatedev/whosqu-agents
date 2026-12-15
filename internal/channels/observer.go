package channels

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Observer is the internal seam through which in-tree adapters report what is
// not an inbound customer message. It lives here, not in pkg/ext, because the
// public contracts are frozen; third-party adapters never see it. A nil
// Deps.Observer drops both reports.
type Observer interface {
	// Echo reports a message the business itself sent from another device (the
	// business phone, another linked device). msg.ChatID is the customer, msg.SenderID
	// the business side; Channel and Account are stamped by the adapter. A non-nil
	// error asks the adapter to have the platform redeliver where it can.
	Echo(ctx context.Context, msg core.InboundMessage) error
	// Read reports that a person read these messages of a direct chat on another
	// device of the account. messageIDs are the platform's own message ids.
	Read(ctx context.Context, channel, account string, messageIDs []string) error
	// Degraded reports that the channel can no longer be trusted to deliver or
	// decrypt reliably. reason is a short machine code and never carries content.
	Degraded(ctx context.Context, channel, account, reason string)
}

// ReportEcho forwards an echo to the observer, or does nothing without one.
func (d Deps) ReportEcho(ctx context.Context, msg core.InboundMessage) error {
	if d.Observer == nil {
		return nil
	}
	return d.Observer.Echo(ctx, msg)
}

// ReportRead forwards a read to the observer, or does nothing without one.
func (d Deps) ReportRead(ctx context.Context, channel, account string, messageIDs []string) error {
	if d.Observer == nil {
		return nil
	}
	return d.Observer.Read(ctx, channel, account, messageIDs)
}

// ReportDegraded records the degradation in the audit log (no content) and
// forwards it to the observer.
func (d Deps) ReportDegraded(ctx context.Context, channel, account, reason string) {
	d.RecordAudit(ctx, "channel", "deny", "channel "+channel+":"+account+" degraded: "+reason)
	if d.Observer != nil {
		d.Observer.Degraded(ctx, channel, account, reason)
	}
}
