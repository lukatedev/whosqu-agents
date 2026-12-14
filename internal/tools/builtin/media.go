package builtin

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Media enables find_media and send_media: the photos, videos, PDFs and links
// of the catalog, read only from the media directory of the agent.
type Media struct {
	Guard outbound.AttachmentGuard
	// Library reads the index again on each call, so that "whosqu media add"
	// works without restarting the engine.
	Library func() (*catmedia.Library, error)
	// Send queues a message on the conversation of the turn.
	Send func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
}

type dryRunKey struct{}

// WithDryRun marks ctx as a test run (Engine.Ask): tools that would deliver
// something to a customer or alert a person describe what they would do instead.
func WithDryRun(ctx context.Context) context.Context {
	return context.WithValue(ctx, dryRunKey{}, true)
}

// DryRun reports whether ctx belongs to a test run.
func DryRun(ctx context.Context) bool {
	v, _ := ctx.Value(dryRunKey{}).(bool)
	return v
}

// maxMediaPerCall is the number of items one send_media call delivers.
const maxMediaPerCall = 3

const noMedia = "There are no photos, videos or links for that product. Tell the customer honestly that you do not have them, " +
	"and offer to pass the request to a person (escalate_human)."

func mediaTools(d Deps) []core.Tool {
	if d.Media == nil || d.Media.Library == nil {
		return nil
	}
	out := []core.Tool{findMediaTool(d)}
	if d.DB != nil && d.Media.Send != nil && d.Media.Guard != nil {
		out = append(out, sendMediaTool(d))
	}
	return out
}

func findMediaTool(d Deps) core.Tool {
	type args struct {
		Query string `json:"query"`
	}
	return define("find_media", "List the photos, videos, PDFs and links (for example a Canva design) the shop has for a product. "+
		"Search by product name, reference or color. When the customer sent a photo, look at it, describe what it shows in a few words "+
		"(object, color, style) and search with those words. Returns ids to use with send_media.", core.EffectRead, core.TrustUntrusted, true, true,
		object([]string{"query"}, map[string]any{"query": str("Product name, reference or color")}),
		func(_ context.Context, _ core.Identity, a args) (answer, error) {
			lib, err := d.Media.Library()
			if err != nil {
				return answer{}, err
			}
			found := lib.Find(a.Query)
			if len(found) == 0 {
				return ok(noMedia)
			}
			items := make([]map[string]any, 0, len(found))
			for _, it := range found {
				items = append(items, map[string]any{"id": it.ID, "kind": it.Kind, "caption": it.Caption})
			}
			return ok(map[string]any{"items": items})
		})
}

func sendMediaTool(d Deps) core.Tool {
	m := d.Media
	type args struct {
		ID    string `json:"id"`
		Query string `json:"query"`
	}
	t := tool{def: core.ToolDef{
		Name: "send_media", Permission: "send_media", Effect: core.EffectWriteInternal, MinTrust: core.TrustUntrusted,
		Description: "Send the customer the photos, videos, PDF or links the shop has for a product, in this conversation. " +
			"Give the id from find_media, or a query (product name, reference or a few words describing the customer's photo) to send up to 3 items. " +
			"Only files the shop uploaded for its catalog can be sent.",
		Schema: object(nil, map[string]any{
			"id":    str("Media id from find_media"),
			"query": str("Product name, reference or color, when you have no id"),
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
		if inv.IdempotencyKey == "" {
			return answer{}, core.ErrInvalidArgs
		}
		var a args
		if err := decode(inv.Args, &a); err != nil {
			return answer{}, err
		}
		lib, err := m.Library()
		if err != nil {
			return answer{}, err
		}
		var items []catmedia.Item
		switch {
		case strings.TrimSpace(a.ID) != "":
			it, found := lib.Get(a.ID)
			if !found {
				return ok(noMedia)
			}
			items = []catmedia.Item{it}
		case strings.TrimSpace(a.Query) != "":
			items = lib.Find(a.Query)
		default:
			return answer{}, fmt.Errorf("%w: give an id or a query", errInput)
		}
		if len(items) == 0 {
			return ok(noMedia)
		}
		if len(items) > maxMediaPerCall {
			items = items[:maxMediaPerCall]
		}
		if DryRun(ctx) {
			// A test run has no customer chat to deliver to; the answer is the same
			// shape the model gets from a real send.
			names := make([]string, 0, len(items))
			for _, it := range items {
				names = append(names, it.ID+" ("+string(it.Kind)+")")
			}
			return ok("Would send to the customer (test run, nothing delivered): " + strings.Join(names, "; ") +
				". Tell the customer briefly what you sent; do not invent details of the photos.")
		}
		var sent, failed []string
		for i, it := range items {
			msg := core.OutboundMessage{IdempotencyKey: fmt.Sprintf("send_media:%s:%d", inv.IdempotencyKey, i)}
			if it.Kind == catmedia.Link {
				msg.Text = strings.TrimSpace(it.Caption + "\n" + it.URL)
			} else {
				att, err := lib.Resolve(it)
				if err != nil {
					slog.Warn("send_media: item could not be resolved", "tenant", inv.Identity.Tenant, "item", it.ID, "err", err)
					failed = append(failed, it.ID)
					continue
				}
				att, err = outbound.Seal(m.Guard, att)
				if err != nil {
					slog.Warn("send_media: item was rejected by the outbound guard", "tenant", inv.Identity.Tenant, "item", it.ID, "err", err)
					failed = append(failed, it.ID)
					continue
				}
				msg.Text = it.Caption
				msg.Attachments = []core.Attachment{att}
			}
			if err := queueToConversation(ctx, d, inv.Identity, &msg, m.Send); err != nil {
				if len(sent) == 0 {
					return answer{}, err
				}
				slog.Warn("send_media: item could not be queued", "tenant", inv.Identity.Tenant, "item", it.ID, "err", err)
				failed = append(failed, it.ID)
				continue
			}
			sent = append(sent, it.ID+" ("+string(it.Kind)+")")
		}
		if len(sent) == 0 {
			return answer{}, fmt.Errorf("%w: nothing could be sent (%s); tell the customer you could not send it", errOutbound, strings.Join(failed, ", "))
		}
		note := "Sent to the customer: " + strings.Join(sent, "; ") + "."
		if len(failed) > 0 {
			note += " Not sent: " + strings.Join(failed, "; ") + "."
		}
		note += " Tell the customer briefly what you sent; do not invent details of the photos."
		return ok(note)
	}
	return t
}

// queueToConversation sends msg to the chat of the conversation of the turn.
func queueToConversation(ctx context.Context, d Deps, id core.Identity, msg *core.OutboundMessage, send func(context.Context, core.Identity, core.OutboundMessage) error) error {
	if d.DB == nil || send == nil {
		return fmt.Errorf("%w: no conversation", errOutbound)
	}
	err := d.DB.QueryRowContext(ctx, `SELECT channel, account, chat_id FROM conversations WHERE id = ? AND profile_id = ?
		AND ((group_id = '' AND principal_id = ? AND ? = 'direct')
			OR (group_id <> '' AND ? = 'group'))`,
		id.Conversation, id.Profile, id.Principal, id.Origin, id.Origin).Scan(&msg.Channel, &msg.Account, &msg.ChatID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: there is no conversation to send to", errOutbound)
	}
	if err != nil {
		return fmt.Errorf("builtin: send_media: %w", err)
	}
	msg.TenantID = id.Tenant
	if err := send(ctx, id, *msg); err != nil {
		return fmt.Errorf("%w: %w", errOutbound, err)
	}
	return nil
}
