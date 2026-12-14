package builtin

import (
	"context"
	"crypto/rand"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Event kinds of the order tools. They are the same strings as bus.OrderCreated,
// bus.OrderStatus and bus.AppointmentRequested; the engine passes the publisher.
const (
	OrderCreatedEvent         = "order.created"
	OrderStatusEvent          = "order.status"
	AppointmentRequestedEvent = "appointment.requested"
)

// Orders enables the order, appointment and upselling tools. Nil leaves them
// out. The tools need Deps.DB.
type Orders struct {
	// Catalog loads the product list prices come from. Nil or an empty catalog
	// means orders carry no prices and no SKU is validated.
	Catalog func(ctx context.Context) (orders.Catalog, error)
	// Hours returns the weekly business hours; ok=false means none are set and
	// the business is always open.
	Hours func() (hours config.WeekHours, ok bool)
	// BusinessName returns the display name placed on generated order PDFs.
	BusinessName func() string
	// Currency is the ISO 4217 code of catalog prices; empty means COP.
	Currency string
	// Publish announces an event (kind, subject id, short reason code) to admin
	// clients. Optional. It never carries content.
	Publish func(ctx context.Context, id core.Identity, kind, ref, reason string)
	// Home, Guard and Send enable send_order_pdf (writing confined PDFs into the
	// tenant's files dir and sending them via the channel's document send).
	Home  outbound.Home
	Guard outbound.AttachmentGuard
	Send  func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
}

func (o *Orders) catalog(ctx context.Context) (orders.Catalog, error) {
	if o.Catalog == nil {
		return orders.Catalog{}, nil
	}
	return o.Catalog(ctx)
}

func (o *Orders) currency() string {
	if o.Currency == "" {
		return "COP"
	}
	return o.Currency
}

func (o *Orders) businessName() string {
	if o.BusinessName != nil {
		if name := strings.TrimSpace(o.BusinessName()); name != "" {
			return name
		}
	}
	return "Business"
}

func (o *Orders) publish(ctx context.Context, id core.Identity, kind, ref, reason string) {
	if o.Publish != nil {
		o.Publish(ctx, id, kind, ref, reason)
	}
}

type orderItemArg struct {
	SKU     string `json:"sku"`
	Variant string `json:"variant"`
	Qty     int    `json:"qty"`
}

func itemInputs(in []orderItemArg) []orders.ItemInput {
	out := make([]orders.ItemInput, len(in))
	for i, it := range in {
		out[i] = orders.ItemInput{SKU: it.SKU, Variant: it.Variant, Qty: it.Qty}
	}
	return out
}

func itemsSchema(desc string) map[string]any {
	return map[string]any{"type": "array", "description": desc, "minItems": 1, "maxItems": orders.MaxItems, "items": map[string]any{
		"type": "object", "additionalProperties": false, "required": []string{"sku", "qty"},
		"properties": map[string]any{
			"sku":     str("Product code exactly as in the catalog"),
			"variant": str("Variant (size, color) when the product has variants"),
			"qty":     map[string]any{"type": "integer", "minimum": 1, "maximum": orders.MaxQty, "description": "Units"},
		}}}
}

// ownerScope is the contact a call may see: staff and above see every order of
// the agent, anyone else only their own. It comes from the invocation.
// Below staff an empty principal fails closed: it never widens to every order.
func ownerScope(id core.Identity) (core.PrincipalID, error) {
	if id.EffectiveTrust() >= core.TrustStaff {
		return "", nil
	}
	if id.Principal == "" {
		return "", fmt.Errorf("%w: no contact identity for this call", core.ErrNotFound)
	}
	return id.Principal, nil
}

func money(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

type orderView struct {
	ID       string        `json:"order_id"`
	Status   string        `json:"status"`
	Items    []orders.Item `json:"items"`
	Total    string        `json:"total"`
	Currency string        `json:"currency"`
	Priced   bool          `json:"priced"`
	Notes    string        `json:"notes,omitempty"`
	Note     string        `json:"note,omitempty"`
}

func viewOrder(id core.Identity, o orders.Order) (answer, error) {
	v := orderView{ID: o.ID, Status: o.Status, Items: o.Items, Total: money(o.Total), Currency: o.Currency, Priced: o.Total > 0}
	if !v.Priced {
		v.Note = "No catalog price was available: a person will quote this order."
	}
	trust := core.TrustSystem
	// Notes are customer text: only staff see them, and then the turn is tainted.
	if o.Notes != "" && id.EffectiveTrust() >= core.TrustStaff {
		v.Notes = o.Notes
		trust = core.TrustCustomer
	}
	return answer{value: v, trust: trust}, nil
}

type apptView struct {
	ID       string `json:"appointment_id"`
	Service  string `json:"service"`
	StartsAt string `json:"starts_at"`
	EndsAt   string `json:"ends_at"`
	Status   string `json:"status"`
}

func viewAppt(loc *time.Location, a orders.Appointment) apptView {
	const layout = "2006-01-02 15:04"
	return apptView{ID: a.ID, Service: a.Service, StartsAt: a.StartsAt.In(loc).Format(layout), EndsAt: a.EndsAt.In(loc).Format(layout), Status: a.Status}
}

// orderTools registers the order, appointment and upselling tools.
//
// Customers only draft, edit, cancel and view their own orders, and ask for
// appointments: those tools write rows no one acts on until a person does
// (EffectWriteInternal). Confirming an order or an appointment commits the
// business, so those tools are staff and above and EffectWriteSensitive: a
// tainted turn needs approval. The owner of an order is always the invoking
// principal, never an argument.
func orderTools(d Deps) []core.Tool {
	cfg := d.Orders
	st := func() *orders.Store { return orders.New(d.DB) }

	type createArgs struct {
		Items []orderItemArg `json:"items"`
		Notes string         `json:"notes"`
	}
	type updateArgs struct {
		OrderID string         `json:"order_id"`
		Items   []orderItemArg `json:"items"`
		Notes   *string        `json:"notes"`
		Cancel  bool           `json:"cancel"`
	}
	type statusArgs struct {
		OrderID string `json:"order_id"`
	}
	type apptArgs struct {
		Service         string `json:"service"`
		StartsAt        string `json:"starts_at"`
		DurationMinutes int    `json:"duration_minutes"`
		Notes           string `json:"notes"`
	}
	type apptIDArgs struct {
		AppointmentID string `json:"appointment_id"`
	}
	type relatedArgs struct {
		SKU string `json:"sku"`
	}

	out := []core.Tool{
		define("order_draft_create", "Start a draft order for this customer with the products they asked for. Prices come from the catalog, never from you: "+
			"give only sku, variant (when the product has variants) and qty. The draft is not an order yet: tell the customer a person will confirm it.",
			core.EffectWriteInternal, core.TrustCustomer, false, false,
			object([]string{"items"}, map[string]any{"items": itemsSchema("Products and quantities"), "notes": str("Delivery or preparation notes from the customer")}),
			func(ctx context.Context, id core.Identity, a createArgs) (answer, error) {
				cat, err := cfg.catalog(ctx)
				if err != nil {
					return answer{}, err
				}
				items, total, err := orders.Price(cat, itemInputs(a.Items))
				if err != nil {
					return answer{}, err
				}
				if DryRun(ctx) {
					return ok("Dry run: a draft order would be created.")
				}
				o, err := st().CreateDraft(ctx, id, items, total, cfg.currency(), a.Notes)
				if err != nil {
					return answer{}, err
				}
				cfg.publish(ctx, id, OrderCreatedEvent, o.ID, orders.OrderDraft)
				return viewOrder(id, o)
			}),
		define("order_draft_update", "Change a draft order of this customer: replace its items (same format as order_draft_create), change the notes, or cancel it. "+
			"Only drafts can be changed.",
			core.EffectWriteInternal, core.TrustCustomer, false, false,
			object([]string{"order_id"}, map[string]any{"order_id": str("Order id"), "items": itemsSchema("The complete new list of items"),
				"notes": str("New notes"), "cancel": map[string]any{"type": "boolean", "description": "Cancel this draft"}}),
			func(ctx context.Context, id core.Identity, a updateArgs) (answer, error) {
				if a.Cancel && (a.Items != nil || a.Notes != nil) {
					return answer{}, fmt.Errorf("%w: cancel cannot be combined with other changes", errInput)
				}
				if !a.Cancel && a.Items == nil && a.Notes == nil {
					return answer{}, fmt.Errorf("%w: give items, notes or cancel", errInput)
				}
				owner, err := ownerScope(id)
				if err != nil {
					return answer{}, err
				}
				if DryRun(ctx) {
					return ok("Dry run: the draft order would be changed.")
				}
				if a.Cancel {
					o, _, err := st().SetStatusFrom(ctx, a.OrderID, owner, orders.OrderDraft, orders.OrderCancelled)
					if err != nil {
						return answer{}, err
					}
					cfg.publish(ctx, id, OrderStatusEvent, o.ID, o.Status)
					return viewOrder(id, o)
				}
				var ch orders.Change
				if a.Items != nil {
					cat, err := cfg.catalog(ctx)
					if err != nil {
						return answer{}, err
					}
					items, total, err := orders.Price(cat, itemInputs(a.Items))
					if err != nil {
						return answer{}, err
					}
					ch.Items, ch.Total = &items, total
				}
				ch.Notes = a.Notes
				o, err := st().UpdateDraft(ctx, a.OrderID, owner, ch)
				if err != nil {
					return answer{}, err
				}
				return viewOrder(id, o)
			}),
		define("order_status", "Show an order of this customer and its status. Without order_id, lists the latest orders of this customer.",
			core.EffectRead, core.TrustCustomer, false, false,
			object(nil, map[string]any{"order_id": str("Order id; empty lists the latest orders")}),
			func(ctx context.Context, id core.Identity, a statusArgs) (answer, error) {
				owner, err := ownerScope(id)
				if err != nil {
					return answer{}, err
				}
				if a.OrderID != "" {
					o, err := st().Get(ctx, a.OrderID, owner)
					if err != nil {
						return answer{}, err
					}
					return viewOrder(id, o)
				}
				list, err := st().List(ctx, orders.OrderFilter{Contact: string(owner)})
				if err != nil {
					return answer{}, err
				}
				if len(list) > 5 {
					list = list[:5]
				}
				out := make([]any, 0, len(list))
				trust := core.TrustSystem
				for _, o := range list {
					v, _ := viewOrder(id, o)
					out = append(out, v.value)
					trust = min(trust, v.trust)
				}
				return answer{value: map[string]any{"orders": out}, trust: trust}, nil
			}),
		define("order_confirm", "Confirm a draft order so the business starts preparing it. Staff only: for a customer, say that a person will confirm.",
			core.EffectWriteSensitive, core.TrustStaff, false, false,
			object([]string{"order_id"}, map[string]any{"order_id": str("Order id")}),
			func(ctx context.Context, id core.Identity, a statusArgs) (answer, error) {
				if DryRun(ctx) {
					return ok("Dry run: the order would be confirmed.")
				}
				o, _, err := st().SetStatus(ctx, a.OrderID, "", orders.OrderConfirmed)
				if err != nil {
					return answer{}, err
				}
				cfg.publish(ctx, id, OrderStatusEvent, o.ID, o.Status)
				return viewOrder(id, o)
			}),
		define("appointment_request", "Request an appointment for this customer. The time must be inside business hours and free; a person confirms it afterwards. "+
			"Never say the appointment is confirmed.",
			core.EffectWriteInternal, core.TrustCustomer, false, false,
			object([]string{"service", "starts_at"}, map[string]any{
				"service":          str("What the appointment is for"),
				"starts_at":        str("Start, YYYY-MM-DD HH:MM in the agent time zone"),
				"duration_minutes": map[string]any{"type": "integer", "minimum": 5, "maximum": 480, "description": "Length in minutes; 30 when omitted"},
				"notes":            str("Notes from the customer"),
			}),
			func(ctx context.Context, id core.Identity, a apptArgs) (answer, error) {
				start, err := time.ParseInLocation("2006-01-02 15:04", strings.TrimSpace(a.StartsAt), d.Location)
				if err != nil {
					return answer{}, fmt.Errorf("%w: starts_at must be YYYY-MM-DD HH:MM", errInput)
				}
				mins := a.DurationMinutes
				if mins == 0 {
					mins = 30
				}
				req := orders.AppointmentRequest{Identity: id, Service: a.Service, Start: start, End: start.Add(time.Duration(mins) * time.Minute),
					Notes: a.Notes, Location: d.Location}
				if cfg.Hours != nil {
					if h, set := cfg.Hours(); set {
						req.Hours = &h
					}
				}
				if DryRun(ctx) {
					return ok("Dry run: an appointment would be requested.")
				}
				ap, err := st().RequestAppointment(ctx, req)
				if err != nil {
					return answer{}, err
				}
				cfg.publish(ctx, id, AppointmentRequestedEvent, ap.ID, orders.ApptRequested)
				return ok(viewAppt(d.Location, ap))
			}),
		define("appointment_confirm", "Confirm a requested appointment. Staff only.",
			core.EffectWriteSensitive, core.TrustStaff, false, false,
			object([]string{"appointment_id"}, map[string]any{"appointment_id": str("Appointment id")}),
			func(ctx context.Context, _ core.Identity, a apptIDArgs) (answer, error) {
				return setAppt(ctx, d, a.AppointmentID, orders.ApptConfirmed)
			}),
		define("appointment_cancel", "Cancel an appointment. Staff only.",
			core.EffectWriteSensitive, core.TrustStaff, false, false,
			object([]string{"appointment_id"}, map[string]any{"appointment_id": str("Appointment id")}),
			func(ctx context.Context, _ core.Identity, a apptIDArgs) (answer, error) {
				return setAppt(ctx, d, a.AppointmentID, orders.ApptCancelled)
			}),
		define("suggest_related", "Suggest up to 3 products related to a catalog product (same category or tags), to offer with an order the customer is building. "+
			"Mention them briefly and never push.",
			core.EffectRead, core.TrustCustomer, false, false,
			object([]string{"sku"}, map[string]any{"sku": str("Catalog product code")}),
			func(ctx context.Context, _ core.Identity, a relatedArgs) (answer, error) {
				cat, err := cfg.catalog(ctx)
				if err != nil {
					return answer{}, err
				}
				out := []map[string]string{}
				for _, p := range cat.Related(a.SKU, 3) {
					out = append(out, map[string]string{"sku": p.SKU, "name": p.Name, "price": money(p.Price), "currency": cfg.currency()})
				}
				return ok(map[string]any{"related": out})
			}),
	}
	if cfg.Home != nil && cfg.Guard != nil && cfg.Send != nil {
		out = append(out, sendOrderPDFTool(d))
	}
	return out
}

func sendOrderPDFTool(d Deps) core.Tool {
	cfg := d.Orders
	st := func() *orders.Store { return orders.New(d.DB) }
	t := tool{def: core.ToolDef{
		Name: "send_order_pdf", Permission: "send_order_pdf", Effect: core.EffectWriteSensitive, MinTrust: core.TrustCustomer,
		Description: "Generate a PDF quote (for a draft) or receipt (for a confirmed/paid order) from the stored order with catalog prices " +
			"and send it as a document in this conversation. Customers can only send PDFs for their own orders; staff can send for any order.",
		Schema: object([]string{"order_id"}, map[string]any{
			"order_id": str("Order id"),
		}),
	}}
	t.run = func(ctx context.Context, inv core.Invocation) (answer, error) {
		var a struct {
			OrderID string `json:"order_id"`
		}
		if err := decode(inv.Args, &a); err != nil {
			return answer{}, err
		}
		orderID := strings.TrimSpace(a.OrderID)
		if orderID == "" {
			return answer{}, fmt.Errorf("%w: order_id is required", errInput)
		}
		id := inv.Identity
		owner, err := ownerScope(id)
		if err != nil {
			return answer{}, err
		}
		o, err := st().Get(ctx, orderID, owner)
		if err != nil {
			return answer{}, err
		}
		if DryRun(ctx) {
			return ok("Dry run: order PDF would be generated and sent.")
		}
		pdfBytes, err := orders.RenderOrderPDF(o, cfg.businessName(), d.Location)
		if err != nil {
			return answer{}, err
		}
		safeID := strings.Map(func(r rune) rune {
			if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-' || r == '_' {
				return r
			}
			return '_'
		}, o.ID)
		if safeID == "" {
			safeID = "order"
		}
		if id.Tenant != d.Tenant {
			return answer{}, core.ErrPermissionDenied
		}
		att, err := outbound.WriteUniqueTenantFile(cfg.Home, id.Tenant, cfg.Guard, "files/orders", safeID, ".pdf", pdfBytes)
		if err != nil {
			return answer{}, err
		}
		key := inv.IdempotencyKey
		if key == "" {
			key = rand.Text()
		}
		msg := core.OutboundMessage{
			IdempotencyKey: "send_order_pdf:" + key,
			Attachments:    []core.Attachment{att},
		}
		if err := queueToConversation(ctx, d, id, &msg, cfg.Send); err != nil {
			return answer{}, err
		}
		return ok(map[string]any{"order_id": o.ID, "file": att.Name, "status": "queued"})
	}
	return t
}

func setAppt(ctx context.Context, d Deps, apptID, to string) (answer, error) {
	if DryRun(ctx) {
		return ok("Dry run: the appointment would change.")
	}
	ap, _, err := orders.New(d.DB).SetAppointmentStatus(ctx, apptID, to)
	if err != nil {
		return answer{}, err
	}
	return ok(viewAppt(d.Location, ap))
}
