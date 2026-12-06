package builtin

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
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
		"Search by product name, reference or color. Returns ids to use with send_media.", core.EffectRead, core.TrustUntrusted, true, true,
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
			"Give the id from find_media, or a query (product name or reference) to send up to 3 items. " +
			"Only files the shop uploaded for its catalog can be sent.",
		Schema: object(nil, map[string]any{
			"id":    str("Media id from find_media"),
			"query": str("Product name, reference or color, when you have no id"),
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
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
		key := inv.IdempotencyKey
		if key == "" {
			key = rand.Text()
		}
		var sent []string
		for i, it := range items {
			msg := core.OutboundMessage{IdempotencyKey: fmt.Sprintf("send_media:%s:%d", key, i)}
			if it.Kind == catmedia.Link {
				msg.Text = strings.TrimSpace(it.Caption + "\n" + it.URL)
			} else {
				att, err := lib.Resolve(it)
				if err != nil {
					sent = append(sent, it.ID+": could not be sent")
					continue
				}
				att, err = outbound.Seal(m.Guard, att)
				if err != nil {
					sent = append(sent, it.ID+": could not be sent")
					continue
				}
				msg.Text = it.Caption
				msg.Attachments = []core.Attachment{att}
			}
			if err := queueToConversation(ctx, d, inv.Identity, &msg, m.Send); err != nil {
				return answer{}, err
			}
			sent = append(sent, it.ID+" ("+string(it.Kind)+") sent")
		}
		note := "Sent to the customer: " + strings.Join(sent, "; ") + ". Tell the customer briefly what you sent; do not invent details of the photos."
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
		return fmt.Errorf("%w: %v", errOutbound, err)
	}
	return nil
}
