package engine

import (
	"context"
	"database/sql"
	"fmt"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// ordersCatalog reads the price list files of the agent (the same sources the
// price guard uses) on every call, so a catalog edit applies to the next order.
func ordersCatalog(home config.Home, tid core.TenantID, sources []string) func(context.Context) (orders.Catalog, error) {
	return func(context.Context) (orders.Catalog, error) {
		if home == "" || len(sources) == 0 {
			return orders.Catalog{}, nil
		}
		var all strings.Builder
		for _, src := range sources {
			if b, err := home.ReadTenantFile(tid, src); err == nil {
				all.Write(b)
				all.WriteByte('\n')
			}
		}
		return orders.ParseCatalog(all.String()), nil
	}
}

// ordersDeps wires the order and appointment tools. publish, guard and send may be nil.
func ordersDeps(
	home config.Home,
	tid core.TenantID,
	fallbackName string,
	sources []string,
	currency string,
	publish func(context.Context, core.Identity, string, string, string),
	guard outbound.AttachmentGuard,
	send func(context.Context, core.Identity, core.OutboundMessage) error,
) *builtin.Orders {
	return &builtin.Orders{
		Catalog:  ordersCatalog(home, tid, sources),
		Currency: currency,
		Hours: func() (config.WeekHours, bool) {
			b, err := home.Business(tid)
			if err != nil {
				return config.WeekHours{}, false
			}
			return b.Hours, true
		},
		BusinessName: func() string {
			if b, err := home.Business(tid); err == nil && strings.TrimSpace(b.Name) != "" {
				return b.Name
			}
			return fallbackName
		},
		Publish: publish,
		Home:    home,
		Guard:   guard,
		Send:    send,
	}
}

// publishOrderEvent announces an order or appointment event: ids and a short
// status code only.
func (e *Engine) publishOrderEvent(tid core.TenantID) func(context.Context, core.Identity, string, string, string) {
	return func(_ context.Context, id core.Identity, kind, ref, reason string) {
		id.Tenant = tid
		e.events.Publish(bus.Event{Kind: kind, Identity: id, Conversation: string(id.Conversation), Reason: reason, Ref: ref})
	}
}

// orderHint is the context line added while the customer has an open draft
// order: it lets the model offer one related product with suggest_related.
func orderHint(db *sql.DB) func(context.Context, core.Identity) string {
	return func(ctx context.Context, id core.Identity) string {
		if id.Principal == "" || id.Origin == core.OriginJob {
			return ""
		}
		o, found, err := orders.New(db).DraftFor(ctx, id.Principal)
		if err != nil || !found {
			return ""
		}
		return fmt.Sprintf("This customer has an open draft order (%s, %d items). Once, and only if it fits, "+
			"you may offer one related product with suggest_related; never push, and never state a price that a tool did not return.", o.ID, len(o.Items))
	}
}
