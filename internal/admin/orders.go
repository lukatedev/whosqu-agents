package admin

import (
	"fmt"
	"net/http"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type orderJSON struct {
	ID             string        `json:"id"`
	Status         string        `json:"status"`
	Items          []orders.Item `json:"items"`
	Total          string        `json:"total"`
	TotalMinor     int64         `json:"total_minor"`
	Currency       string        `json:"currency"`
	Notes          string        `json:"notes"`
	ConversationID string        `json:"conversation_id,omitempty"`
	ContactID      string        `json:"contact_id,omitempty"`
	CreatedAt      string        `json:"created_at"`
	UpdatedAt      string        `json:"updated_at"`
}

// orderFor shapes an order for the caller: a client token or device does not
// see customer identifiers, only what it needs to prepare the order.
func orderFor(r *http.Request, o orders.Order) orderJSON {
	v := orderJSON{ID: o.ID, Status: o.Status, Items: o.Items, Total: formatMinor(o.Total), TotalMinor: o.Total, Currency: o.Currency,
		Notes: o.Notes, CreatedAt: o.CreatedAt.Format(time.RFC3339), UpdatedAt: o.UpdatedAt.Format(time.RFC3339)}
	if !isClient(r) {
		v.ConversationID, v.ContactID = o.Conversation, o.Contact
	}
	return v
}

type appointmentJSON struct {
	ID             string `json:"id"`
	Status         string `json:"status"`
	Service        string `json:"service"`
	StartsAt       string `json:"starts_at"`
	EndsAt         string `json:"ends_at"`
	Notes          string `json:"notes"`
	ConversationID string `json:"conversation_id,omitempty"`
	ContactID      string `json:"contact_id,omitempty"`
	CreatedAt      string `json:"created_at"`
	UpdatedAt      string `json:"updated_at"`
}

func appointmentFor(r *http.Request, a orders.Appointment) appointmentJSON {
	v := appointmentJSON{ID: a.ID, Status: a.Status, Service: a.Service, StartsAt: a.StartsAt.Format(time.RFC3339), EndsAt: a.EndsAt.Format(time.RFC3339),
		Notes: a.Notes, CreatedAt: a.CreatedAt.Format(time.RFC3339), UpdatedAt: a.UpdatedAt.Format(time.RFC3339)}
	if !isClient(r) {
		v.ConversationID, v.ContactID = a.Conversation, a.Contact
	}
	return v
}

func formatMinor(minor int64) string { return fmt.Sprintf("%d.%02d", minor/100, minor%100) }

// registerOrderRoutes lists orders and appointments (studio and client) and
// moves them along their state machines. A client token is scoped to its own
// agent by the route's {agent} parameter.
func (s *Server) registerOrderRoutes() {
	s.handle("GET /v1/agents/{agent}/orders", "studio,client", s.handleListOrders)
	s.handle("GET /v1/agents/{agent}/appointments", "studio,client", s.handleListAppointments)
	s.handle("PUT /v1/agents/{agent}/orders/{order}/status", "studio,client", s.handlePutOrderStatus)
	s.handle("PUT /v1/agents/{agent}/appointments/{appointment}/status", "studio,client", s.handlePutAppointmentStatus)
}

func (s *Server) handleListOrders(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	status := r.URL.Query().Get("status")
	if status != "" && !orders.ValidOrderStatus(status) {
		return nil, errStatus(http.StatusBadRequest, "status must be draft, confirmed, paid, shipped, delivered or cancelled")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	list, err := orders.New(db).List(r.Context(), orders.OrderFilter{Status: status})
	if err != nil {
		return nil, err
	}
	out := make([]orderJSON, 0, len(list))
	for _, o := range list {
		out = append(out, orderFor(r, o))
	}
	return map[string]any{"orders": out}, nil
}

func (s *Server) handleListAppointments(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	status := r.URL.Query().Get("status")
	if status != "" && !orders.ValidApptStatus(status) {
		return nil, errStatus(http.StatusBadRequest, "status must be requested, confirmed, cancelled or done")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	list, err := orders.New(db).ListAppointments(r.Context(), orders.ApptFilter{Status: status})
	if err != nil {
		return nil, err
	}
	out := make([]appointmentJSON, 0, len(list))
	for _, a := range list {
		out = append(out, appointmentFor(r, a))
	}
	return map[string]any{"appointments": out}, nil
}

// clientMayMove lets a client token only cancel; every other transition
// (confirming, paying, shipping, marking done) is a studio decision.
func clientMayMove(r *http.Request, to string) error {
	if isClient(r) && to != orders.OrderCancelled {
		return errStatus(http.StatusForbidden, "a client token can only cancel; other status changes need studio")
	}
	return nil
}

type statusBody struct {
	Status string `json:"status"`
}

func (s *Server) handlePutOrderStatus(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body statusBody
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if err := clientMayMove(r, body.Status); err != nil {
		return nil, err
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	o, from, err := orders.New(db).SetStatus(r.Context(), r.PathValue("order"), "", body.Status)
	if err != nil {
		return nil, err
	}
	s.auditDecision(r.Context(), principalFrom(r), "orders.status", r.URL.Path+" "+from+"->"+o.Status, http.StatusOK)
	s.publishPayment(bus.OrderStatus, tid, "", o.Conversation, o.ID, o.Status)
	return orderFor(r, o), nil
}

func (s *Server) handlePutAppointmentStatus(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body statusBody
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if err := clientMayMove(r, body.Status); err != nil {
		return nil, err
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	a, from, err := orders.New(db).SetAppointmentStatus(r.Context(), r.PathValue("appointment"), body.Status)
	if err != nil {
		return nil, err
	}
	s.auditDecision(r.Context(), principalFrom(r), "appointments.status", r.URL.Path+" "+from+"->"+a.Status, http.StatusOK)
	return appointmentFor(r, a), nil
}
