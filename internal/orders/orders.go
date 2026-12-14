// Package orders holds the structured orders and appointments of one agent
// (agent.db). A customer builds a draft order in chat; prices come from the
// catalog files of the agent, never from the model. Only a person (or an
// approved call) moves an order past "draft", and every status change follows
// a fixed state machine. Appointments are requested by the customer inside
// business hours without overlapping another one, and confirmed by a person.
package orders

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Order states.
const (
	OrderDraft     = "draft"
	OrderConfirmed = "confirmed"
	OrderPaid      = "paid"
	OrderShipped   = "shipped"
	OrderDelivered = "delivered"
	OrderCancelled = "cancelled"
)

// Appointment states.
const (
	ApptRequested = "requested"
	ApptConfirmed = "confirmed"
	ApptCancelled = "cancelled"
	ApptDone      = "done"
)

// Limits.
const (
	MaxItems        = 30
	MaxQty          = 99
	MaxNotes        = 500
	MaxService      = 100
	maxOpenDrafts   = 5
	maxOpenAppts    = 3
	minApptMinutes  = 5
	maxApptMinutes  = 480
	maxApptAhead    = 365 * 24 * time.Hour
	hoursSampleStep = 15 * time.Minute
	listLimit       = 200
)

var (
	// ErrInvalid marks input the caller can fix. Its text is safe to show a model.
	ErrInvalid = errors.New("invalid order data")
	// ErrNotFound is returned for an unknown id and for an id that belongs to
	// someone else, so it is no existence oracle.
	ErrNotFound = fmt.Errorf("order or appointment not found: %w", core.ErrNotFound)
)

func invalid(format string, a ...any) error {
	return fmt.Errorf("%w: %s", ErrInvalid, fmt.Sprintf(format, a...))
}

func errUnknown(what string) error { return invalid("unknown %s: check the catalog", what) }

func errChoose(options []string) error {
	return invalid("this product has variants: choose one of %s", strings.Join(options, ", "))
}

var orderTransitions = map[string][]string{
	OrderDraft:     {OrderConfirmed, OrderCancelled},
	OrderConfirmed: {OrderPaid, OrderShipped, OrderCancelled},
	OrderPaid:      {OrderShipped, OrderCancelled},
	OrderShipped:   {OrderDelivered},
}

var apptTransitions = map[string][]string{
	ApptRequested: {ApptConfirmed, ApptCancelled},
	ApptConfirmed: {ApptCancelled, ApptDone},
}

// ValidOrderStatus reports whether s is an order state.
func ValidOrderStatus(s string) bool {
	switch s {
	case OrderDraft, OrderConfirmed, OrderPaid, OrderShipped, OrderDelivered, OrderCancelled:
		return true
	}
	return false
}

// ValidApptStatus reports whether s is an appointment state.
func ValidApptStatus(s string) bool {
	switch s {
	case ApptRequested, ApptConfirmed, ApptCancelled, ApptDone:
		return true
	}
	return false
}

func canMove(table map[string][]string, from, to string) bool {
	for _, t := range table[from] {
		if t == to {
			return true
		}
	}
	return false
}

// CanMoveOrder reports whether the state machine allows from -> to.
func CanMoveOrder(from, to string) bool { return canMove(orderTransitions, from, to) }

// CanMoveAppointment reports whether the state machine allows from -> to.
func CanMoveAppointment(from, to string) bool { return canMove(apptTransitions, from, to) }

// Item is one priced line of an order. UnitPrice is in minor units.
type Item struct {
	SKU       string `json:"sku"`
	Variant   string `json:"variant,omitempty"`
	Name      string `json:"name,omitempty"`
	Qty       int    `json:"qty"`
	UnitPrice int64  `json:"unit_price"`
}

// ItemInput is what the customer asks for: no price.
type ItemInput struct {
	SKU     string
	Variant string
	Qty     int
}

// Order is one row of orders.
type Order struct {
	ID           string
	Conversation string
	Contact      string
	Status       string
	Items        []Item
	Total        int64
	Currency     string
	Notes        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// Appointment is one row of appointments.
type Appointment struct {
	ID           string
	Conversation string
	Contact      string
	Service      string
	StartsAt     time.Time
	EndsAt       time.Time
	Status       string
	Notes        string
	CreatedAt    time.Time
	UpdatedAt    time.Time
}

// writeMu serialises the check-then-insert of appointments (SQLite has one
// writer, but the overlap check and the insert must not interleave).
var writeMu sync.Mutex

// Store reads and writes the order tables of one agent database.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// New returns a Store over agent.db.
func New(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// SetClock replaces the clock; tests only.
func (s *Store) SetClock(now func() time.Time) { s.now = now }

func newID(prefix string) string { return prefix + "_" + strings.ToLower(rand.Text()[:20]) }

func cleanNotes(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > MaxNotes {
		return "", invalid("notes are at most %d characters", MaxNotes)
	}
	return s, nil
}

// Price turns requested items into priced lines using the catalog. With a
// catalog every SKU and variant must exist and the price is the catalog's; with
// an empty catalog the lines carry no price (a person quotes them). Repeated
// lines are merged.
func Price(cat Catalog, in []ItemInput) ([]Item, int64, error) {
	if len(in) == 0 || len(in) > MaxItems {
		return nil, 0, invalid("an order has 1 to %d items", MaxItems)
	}
	var out []Item
	index := map[string]int{}
	var total int64
	for _, it := range in {
		sku, variant := strings.TrimSpace(it.SKU), strings.TrimSpace(it.Variant)
		if sku == "" || len(sku) > 64 || len(variant) > 64 || !utf8.ValidString(sku+variant) {
			return nil, 0, invalid("each item needs a sku (and optionally a variant) of at most 64 characters")
		}
		if it.Qty < 1 || it.Qty > MaxQty {
			return nil, 0, invalid("qty must be between 1 and %d", MaxQty)
		}
		line := Item{SKU: sku, Variant: variant, Qty: it.Qty}
		if !cat.Empty() {
			p, err := cat.Lookup(sku, variant)
			if err != nil {
				return nil, 0, err
			}
			line.SKU, line.Variant, line.Name, line.UnitPrice = p.SKU, p.Variant, p.Name, p.Price
		}
		key := fold(line.SKU) + "\x00" + fold(line.Variant)
		if i, ok := index[key]; ok {
			out[i].Qty += line.Qty
			if out[i].Qty > MaxQty {
				return nil, 0, invalid("qty must be between 1 and %d", MaxQty)
			}
			continue
		}
		index[key] = len(out)
		out = append(out, line)
	}
	for _, l := range out {
		total += int64(l.Qty) * l.UnitPrice
	}
	return out, total, nil
}

const orderCols = "id, conversation_id, contact_id, status, items, total_minor, currency, notes, created_at, updated_at"

type scanner interface{ Scan(...any) error }

func scanOrder(r scanner) (Order, error) {
	var o Order
	var items string
	var c, u int64
	if err := r.Scan(&o.ID, &o.Conversation, &o.Contact, &o.Status, &items, &o.Total, &o.Currency, &o.Notes, &c, &u); err != nil {
		return Order{}, err
	}
	if err := json.Unmarshal([]byte(items), &o.Items); err != nil {
		return Order{}, fmt.Errorf("orders: stored items: %w", err)
	}
	o.CreatedAt, o.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	return o, nil
}

// CreateDraft stores a new draft for the invoking contact. Identity,
// conversation and contact come from the invocation.
func (s *Store) CreateDraft(ctx context.Context, id core.Identity, items []Item, total int64, currency, notes string) (Order, error) {
	if !id.Valid() || id.Conversation == "" {
		return Order{}, core.ErrInvalidIdentity
	}
	notes, err := cleanNotes(notes)
	if err != nil {
		return Order{}, err
	}
	b, err := json.Marshal(items)
	if err != nil {
		return Order{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback()
	var open int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM orders WHERE contact_id = ? AND status = 'draft'", string(id.Principal)).Scan(&open); err != nil {
		return Order{}, err
	}
	if open >= maxOpenDrafts {
		return Order{}, invalid("there are already %d draft orders: update or cancel one first", open)
	}
	now := s.now().UTC()
	o := Order{ID: newID("ord"), Conversation: string(id.Conversation), Contact: string(id.Principal), Status: OrderDraft,
		Items: items, Total: total, Currency: currency, Notes: notes, CreatedAt: now, UpdatedAt: now}
	if _, err := tx.ExecContext(ctx, "INSERT INTO orders ("+orderCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		o.ID, o.Conversation, o.Contact, o.Status, string(b), o.Total, o.Currency, o.Notes, now.UnixMilli(), now.UnixMilli()); err != nil {
		return Order{}, err
	}
	return o, tx.Commit()
}

// Change is an edit of a draft. Nil fields stay as they are.
type Change struct {
	Items *[]Item
	Total int64 // with Items
	Notes *string
}

// UpdateDraft edits a draft. owner restricts the order to one contact; empty
// means any contact (staff). A draft of another contact is ErrNotFound.
func (s *Store) UpdateDraft(ctx context.Context, orderID string, owner core.PrincipalID, ch Change) (Order, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, err
	}
	defer tx.Rollback()
	o, err := getOrder(ctx, tx, orderID, owner)
	if err != nil {
		return Order{}, err
	}
	if o.Status != OrderDraft {
		return Order{}, invalid("only a draft order can be changed; this one is %s", o.Status)
	}
	if ch.Items != nil {
		o.Items, o.Total = *ch.Items, ch.Total
	}
	if ch.Notes != nil {
		n, err := cleanNotes(*ch.Notes)
		if err != nil {
			return Order{}, err
		}
		o.Notes = n
	}
	b, err := json.Marshal(o.Items)
	if err != nil {
		return Order{}, err
	}
	o.UpdatedAt = s.now().UTC()
	res, err := tx.ExecContext(ctx, "UPDATE orders SET items = ?, total_minor = ?, notes = ?, updated_at = ? WHERE id = ? AND status = 'draft'",
		string(b), o.Total, o.Notes, o.UpdatedAt.UnixMilli(), o.ID)
	if err != nil {
		return Order{}, err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Order{}, invalid("the order changed meanwhile; read it again")
	}
	return o, tx.Commit()
}

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func getOrder(ctx context.Context, q queryer, id string, owner core.PrincipalID) (Order, error) {
	query, args := "SELECT "+orderCols+" FROM orders WHERE id = ?", []any{id}
	if owner != "" {
		query += " AND contact_id = ?"
		args = append(args, string(owner))
	}
	o, err := scanOrder(q.QueryRowContext(ctx, query, args...))
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, ErrNotFound
	}
	return o, err
}

// Get returns one order. owner restricts it to one contact; empty means any.
func (s *Store) Get(ctx context.Context, id string, owner core.PrincipalID) (Order, error) {
	return getOrder(ctx, s.db, id, owner)
}

// OrderFilter narrows List. Empty fields match everything.
type OrderFilter struct {
	Status  string
	Contact string
}

// List returns orders, newest first, at most 200.
func (s *Store) List(ctx context.Context, f OrderFilter) ([]Order, error) {
	q, args := "SELECT "+orderCols+" FROM orders WHERE 1 = 1", []any{}
	if f.Status != "" {
		q += " AND status = ?"
		args = append(args, f.Status)
	}
	if f.Contact != "" {
		q += " AND contact_id = ?"
		args = append(args, f.Contact)
	}
	rows, err := s.db.QueryContext(ctx, q+fmt.Sprintf(" ORDER BY created_at DESC, id LIMIT %d", listLimit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Order{}
	for rows.Next() {
		o, err := scanOrder(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, o)
	}
	return out, rows.Err()
}

// DraftFor returns the newest draft of a contact, if any.
func (s *Store) DraftFor(ctx context.Context, contact core.PrincipalID) (Order, bool, error) {
	o, err := scanOrder(s.db.QueryRowContext(ctx, "SELECT "+orderCols+" FROM orders WHERE contact_id = ? AND status = 'draft' ORDER BY created_at DESC LIMIT 1", string(contact)))
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, false, nil
	}
	return o, err == nil, err
}

// SetStatus moves an order along the state machine and returns it with its
// previous status. owner restricts the order to one contact; empty means any.
func (s *Store) SetStatus(ctx context.Context, id string, owner core.PrincipalID, to string) (Order, string, error) {
	return s.SetStatusFrom(ctx, id, owner, "", to)
}

// SetStatusFrom is SetStatus that only applies when the order is currently in
// the status from (empty means any), checked and written in one statement.
func (s *Store) SetStatusFrom(ctx context.Context, id string, owner core.PrincipalID, from, to string) (Order, string, error) {
	if !ValidOrderStatus(to) {
		return Order{}, "", invalid("status must be draft, confirmed, paid, shipped, delivered or cancelled")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Order{}, "", err
	}
	defer tx.Rollback()
	o, err := getOrder(ctx, tx, id, owner)
	if err != nil {
		return Order{}, "", err
	}
	if from != "" && o.Status != from {
		return Order{}, "", invalid("only a %s order can be moved to %s here; this one is %s", from, to, o.Status)
	}
	from = o.Status
	if !CanMoveOrder(from, to) {
		return Order{}, "", invalid("an order cannot move from %s to %s", from, to)
	}
	if to == OrderConfirmed && len(o.Items) == 0 {
		return Order{}, "", invalid("an order without items cannot be confirmed")
	}
	o.Status, o.UpdatedAt = to, s.now().UTC()
	res, err := tx.ExecContext(ctx, "UPDATE orders SET status = ?, updated_at = ? WHERE id = ? AND status = ?", to, o.UpdatedAt.UnixMilli(), id, from)
	if err != nil {
		return Order{}, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Order{}, "", invalid("the order changed meanwhile; read it again")
	}
	return o, from, tx.Commit()
}

// WithinHours reports whether [start, end) lies entirely inside opening hours,
// sampled every 15 minutes. Hours that were never set mean always open; hours
// that cannot be read are treated as open, like the rest of the engine.
func WithinHours(hours config.WeekHours, loc *time.Location, start, end time.Time) error {
	closedErr := invalid("the business is closed during that time")
	check := func(t time.Time) error {
		open, _, err := config.IsOpen(hours, loc, t)
		if err == nil && !open {
			return closedErr
		}
		return nil
	}
	for t := start; t.Before(end); t = t.Add(hoursSampleStep) {
		if err := check(t); err != nil {
			return err
		}
	}
	return check(end.Add(-time.Second))
}

// AppointmentRequest is what appointment_request records. Identity and
// conversation come from the invocation, never from the model's arguments.
type AppointmentRequest struct {
	Identity core.Identity
	Service  string
	Start    time.Time
	End      time.Time
	Notes    string
	// Hours, when set, must contain the whole slot (in Location).
	Hours    *config.WeekHours
	Location *time.Location
}

const apptCols = "id, conversation_id, contact_id, service, starts_at, ends_at, status, notes, created_at, updated_at"

func scanAppt(r scanner) (Appointment, error) {
	var a Appointment
	var st, en, c, u int64
	if err := r.Scan(&a.ID, &a.Conversation, &a.Contact, &a.Service, &st, &en, &a.Status, &a.Notes, &c, &u); err != nil {
		return Appointment{}, err
	}
	a.StartsAt, a.EndsAt = time.UnixMilli(st).UTC(), time.UnixMilli(en).UTC()
	a.CreatedAt, a.UpdatedAt = time.UnixMilli(c).UTC(), time.UnixMilli(u).UTC()
	return a, nil
}

// RequestAppointment stores a requested appointment after checking the time
// window, business hours and overlap with every requested or confirmed one.
func (s *Store) RequestAppointment(ctx context.Context, in AppointmentRequest) (Appointment, error) {
	id := in.Identity
	if !id.Valid() || id.Conversation == "" {
		return Appointment{}, core.ErrInvalidIdentity
	}
	service := strings.TrimSpace(in.Service)
	if service == "" || !utf8.ValidString(service) || utf8.RuneCountInString(service) > MaxService {
		return Appointment{}, invalid("service is required and at most %d characters", MaxService)
	}
	notes, err := cleanNotes(in.Notes)
	if err != nil {
		return Appointment{}, err
	}
	now := s.now().UTC()
	start, end := in.Start.UTC().Truncate(time.Minute), in.End.UTC().Truncate(time.Minute)
	if d := end.Sub(start); d < minApptMinutes*time.Minute || d > maxApptMinutes*time.Minute {
		return Appointment{}, invalid("an appointment lasts between %d and %d minutes", minApptMinutes, maxApptMinutes)
	}
	if !start.After(now) || start.After(now.Add(maxApptAhead)) {
		return Appointment{}, invalid("the start must be in the future and within a year")
	}
	if in.Hours != nil {
		if err := WithinHours(*in.Hours, in.Location, start, end); err != nil {
			return Appointment{}, err
		}
	}
	writeMu.Lock()
	defer writeMu.Unlock()
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Appointment{}, err
	}
	defer tx.Rollback()
	var open int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM appointments WHERE contact_id = ? AND status IN ('requested', 'confirmed') AND ends_at > ?",
		string(id.Principal), now.UnixMilli()).Scan(&open); err != nil {
		return Appointment{}, err
	}
	if open >= maxOpenAppts {
		return Appointment{}, invalid("there are already %d upcoming appointments for this customer", open)
	}
	var clash int
	if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM appointments WHERE status IN ('requested', 'confirmed') AND starts_at < ? AND ends_at > ?",
		end.UnixMilli(), start.UnixMilli()).Scan(&clash); err != nil {
		return Appointment{}, err
	}
	if clash > 0 {
		// Same text whoever holds the slot: no oracle on other customers' bookings.
		return Appointment{}, invalid("that time is not available: offer another one")
	}
	a := Appointment{ID: newID("apt"), Conversation: string(id.Conversation), Contact: string(id.Principal), Service: service,
		StartsAt: start, EndsAt: end, Status: ApptRequested, Notes: notes, CreatedAt: now, UpdatedAt: now}
	if _, err := tx.ExecContext(ctx, "INSERT INTO appointments ("+apptCols+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		a.ID, a.Conversation, a.Contact, a.Service, start.UnixMilli(), end.UnixMilli(), a.Status, a.Notes, now.UnixMilli(), now.UnixMilli()); err != nil {
		return Appointment{}, err
	}
	return a, tx.Commit()
}

// GetAppointment returns one appointment.
func (s *Store) GetAppointment(ctx context.Context, id string) (Appointment, error) {
	a, err := scanAppt(s.db.QueryRowContext(ctx, "SELECT "+apptCols+" FROM appointments WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Appointment{}, ErrNotFound
	}
	return a, err
}

// SetAppointmentStatus moves an appointment along its state machine and
// returns it with its previous status.
func (s *Store) SetAppointmentStatus(ctx context.Context, id, to string) (Appointment, string, error) {
	if !ValidApptStatus(to) {
		return Appointment{}, "", invalid("status must be requested, confirmed, cancelled or done")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return Appointment{}, "", err
	}
	defer tx.Rollback()
	a, err := scanAppt(tx.QueryRowContext(ctx, "SELECT "+apptCols+" FROM appointments WHERE id = ?", id))
	if errors.Is(err, sql.ErrNoRows) {
		return Appointment{}, "", ErrNotFound
	}
	if err != nil {
		return Appointment{}, "", err
	}
	from := a.Status
	if !CanMoveAppointment(from, to) {
		return Appointment{}, "", invalid("an appointment cannot move from %s to %s", from, to)
	}
	now := s.now().UTC()
	if to == ApptConfirmed && !a.StartsAt.After(now) {
		return Appointment{}, "", invalid("the appointment time has already passed")
	}
	a.Status, a.UpdatedAt = to, now
	res, err := tx.ExecContext(ctx, "UPDATE appointments SET status = ?, updated_at = ? WHERE id = ? AND status = ?", to, now.UnixMilli(), id, from)
	if err != nil {
		return Appointment{}, "", err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return Appointment{}, "", invalid("the appointment changed meanwhile; read it again")
	}
	return a, from, tx.Commit()
}

// ApptFilter narrows ListAppointments. Empty fields match everything.
type ApptFilter struct {
	Status  string
	Contact string
}

// ListAppointments returns appointments by start time, soonest first, at most 200.
func (s *Store) ListAppointments(ctx context.Context, f ApptFilter) ([]Appointment, error) {
	q, args := "SELECT "+apptCols+" FROM appointments WHERE 1 = 1", []any{}
	if f.Status != "" {
		q += " AND status = ?"
		args = append(args, f.Status)
	}
	if f.Contact != "" {
		q += " AND contact_id = ?"
		args = append(args, f.Contact)
	}
	rows, err := s.db.QueryContext(ctx, q+fmt.Sprintf(" ORDER BY starts_at, id LIMIT %d", listLimit), args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Appointment{}
	for rows.Next() {
		a, err := scanAppt(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// SubjectData returns every order and appointment of a data subject.
func SubjectData(ctx context.Context, db *sql.DB, principal core.PrincipalID) ([]Order, []Appointment, error) {
	st := New(db)
	os, err := st.List(ctx, OrderFilter{Contact: string(principal)})
	if err != nil {
		return nil, nil, err
	}
	as, err := st.ListAppointments(ctx, ApptFilter{Contact: string(principal)})
	return os, as, err
}

// EraseSubject deletes the orders and appointments of a data subject.
func EraseSubject(ctx context.Context, db *sql.DB, principal core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Also rows linked to the subject's direct conversations, whoever the contact
	// column says (for example after a merge).
	const linked = " OR conversation_id IN (SELECT id FROM conversations WHERE principal_id = ? AND group_id = '')"
	for _, q := range []string{"DELETE FROM orders WHERE contact_id = ?" + linked, "DELETE FROM appointments WHERE contact_id = ?" + linked} {
		if _, err := tx.ExecContext(ctx, q, string(principal), string(principal)); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// MergeSubject moves orders and appointments when two contacts are merged.
func MergeSubject(ctx context.Context, db *sql.DB, from, to core.PrincipalID) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, q := range []string{"UPDATE orders SET contact_id = ? WHERE contact_id = ?", "UPDATE appointments SET contact_id = ? WHERE contact_id = ?"} {
		if _, err := tx.ExecContext(ctx, q, string(to), string(from)); err != nil {
			return err
		}
	}
	return tx.Commit()
}
