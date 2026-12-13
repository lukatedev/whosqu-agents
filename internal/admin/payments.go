package admin

import (
	"encoding/json"
	"net/http"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// statusResult lets a handler answer with a success status other than 200.
type statusResult struct {
	code int
	body any
}

type paymentJSON struct {
	ID                  string  `json:"id"`
	Status              string  `json:"status"`
	Priority            string  `json:"priority"`
	Method              string  `json:"method"`
	Amount              string  `json:"amount"`
	AmountMinor         int64   `json:"amount_minor"`
	Currency            string  `json:"currency"`
	Reference           string  `json:"reference"`
	PaidAt              string  `json:"paid_at"`
	Profile             string  `json:"profile"`
	Principal           string  `json:"principal"`
	ConversationID      string  `json:"conversation_id"`
	ProofRef            string  `json:"proof_ref"`
	ProofName           string  `json:"proof_name"`
	ProofMIME           string  `json:"proof_mime"`
	ConfirmationMatched bool    `json:"confirmation_matched"`
	CreatedAt           string  `json:"created_at"`
	DecidedAt           *string `json:"decided_at,omitempty"`
	DecidedBy           string  `json:"decided_by,omitempty"`
	Note                string  `json:"note,omitempty"`
}

// paymentClientJSON is what a client token or device sees: no customer
// identifiers, proof file details or reviewer notes.
type paymentClientJSON struct {
	ID        string  `json:"id"`
	Status    string  `json:"status"`
	Priority  string  `json:"priority"`
	Method    string  `json:"method"`
	Amount    string  `json:"amount"`
	Currency  string  `json:"currency"`
	Reference string  `json:"reference"`
	PaidAt    string  `json:"paid_at"`
	CreatedAt string  `json:"created_at"`
	DecidedAt *string `json:"decided_at,omitempty"`
}

func redactPaymentForClient(v paymentJSON) paymentClientJSON {
	return paymentClientJSON{ID: v.ID, Status: v.Status, Priority: v.Priority, Method: v.Method, Amount: v.Amount,
		Currency: v.Currency, Reference: v.Reference, PaidAt: v.PaidAt, CreatedAt: v.CreatedAt, DecidedAt: v.DecidedAt}
}

// paymentFor shapes a review for the caller: clients get the redacted view.
func paymentFor(r *http.Request, rv payments.Review) any {
	v := paymentView(rv)
	if isClient(r) {
		return redactPaymentForClient(v)
	}
	return v
}

func paymentView(r payments.Review) paymentJSON {
	v := paymentJSON{
		ID: r.ID, Status: r.Status, Priority: r.Priority, Method: r.Method,
		Amount: payments.FormatAmount(r.AmountMinor), AmountMinor: r.AmountMinor, Currency: r.Currency, Reference: r.Reference,
		PaidAt: r.PaidAt.Format(time.RFC3339), Profile: r.Profile, Principal: r.Principal, ConversationID: r.Conversation,
		ProofRef: r.ProofRef, ProofName: r.ProofName, ProofMIME: r.ProofMIME,
		ConfirmationMatched: r.MatchedConfirmationID != "", CreatedAt: r.CreatedAt.Format(time.RFC3339),
		DecidedBy: r.DecidedBy, Note: r.Note,
	}
	if r.DecidedAt != nil {
		s := r.DecidedAt.Format(time.RFC3339)
		v.DecidedAt = &s
	}
	return v
}

// publishPayment announces a payment event. Like every bus event it carries
// identifiers and a short code, never amounts, references or names.
func (s *Server) publishPayment(kind string, tid core.TenantID, profile, conversation, ref, reason string) {
	src, ok := s.opts.Engine.(interface{ Events() *bus.Events })
	if !ok || src.Events() == nil {
		s.opts.Log.Warn("payment event not published: the engine exposes no event bus", "kind", kind)
		return
	}
	src.Events().Publish(bus.Event{
		Kind: kind, Identity: core.Identity{Tenant: tid, Profile: core.ProfileID(profile)},
		Conversation: conversation, Reason: reason, Ref: ref,
	})
}

func (s *Server) handleListPayments(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	q := r.URL.Query()
	f := payments.Filter{Status: q.Get("status"), Priority: q.Get("priority")}
	if !payments.ValidStatus(f.Status) || !payments.ValidPriority(f.Priority) {
		return nil, errStatus(http.StatusBadRequest, "status must be pending, confirmed or rejected and priority normal or high")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	list, err := payments.New(db).List(r.Context(), f)
	if err != nil {
		return nil, err
	}
	out := make([]any, 0, len(list))
	for _, rv := range list {
		out = append(out, paymentFor(r, rv))
	}
	return map[string]any{"payments": out}, nil
}

func (s *Server) handleGetPayment(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rv, err := payments.New(db).Get(r.Context(), r.PathValue("payment"))
	if err != nil {
		return nil, err
	}
	return paymentFor(r, rv), nil
}

func (s *Server) handleDecidePayment(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	p := principalFrom(r)
	// Same rule as approvals: only an operator-level credential decides.
	if !p.IsUnscopedStudio() {
		return nil, errStatus(http.StatusForbidden, "only an unscoped studio token may decide payments")
	}
	var body struct {
		Decision string `json:"decision"`
		Note     string `json:"note"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Decision != payments.StatusConfirmed && body.Decision != payments.StatusRejected {
		return nil, errStatus(http.StatusBadRequest, "decision must be confirmed or rejected")
	}
	if len(body.Note) > 500 {
		return nil, errStatus(http.StatusBadRequest, "note is at most 500 bytes")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rv, err := payments.New(db).Decide(r.Context(), r.PathValue("payment"), body.Decision, body.Note, p.TokenID)
	if err != nil {
		return nil, err
	}
	s.auditDecision(r.Context(), p, "payments.decision", r.URL.Path+" decision="+body.Decision, http.StatusOK)
	s.publishPayment(bus.PaymentReview, tid, rv.Profile, rv.Conversation, rv.ID, body.Decision)
	return paymentView(rv), nil
}

// handleIngestPaymentConfirmation takes a parsed bank email (from an operator or
// a mail connector). Every well-formed request gets the same 202 body whether
// the sender is trusted, matched a review or matched nothing, so the route is no
// oracle for the trusted sender list or for the open reviews.
func (s *Server) handleIngestPaymentConfirmation(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body struct {
		Sender     string      `json:"sender"`
		ReceivedAt string      `json:"received_at"`
		Amount     json.Number `json:"amount"`
		Currency   string      `json:"currency"`
		Reference  string      `json:"reference"`
		Subject    string      `json:"subject"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		return nil, core.ErrNotFound
	}
	if a.Payments == nil {
		return nil, errStatus(http.StatusBadRequest, "payments are not configured for this agent")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	raised, err := payments.New(db).Ingest(r.Context(), a.Payments, payments.Confirmation{
		Sender: body.Sender, ReceivedAt: body.ReceivedAt, Amount: body.Amount.String(),
		Currency: body.Currency, Reference: body.Reference, Subject: body.Subject,
	})
	if err != nil {
		return nil, err
	}
	if raised != nil {
		s.publishPayment(bus.PaymentPriority, tid, raised.Profile, raised.Conversation, raised.ID, "matched")
	}
	return statusResult{code: http.StatusAccepted, body: map[string]bool{"accepted": true}}, nil
}

func (s *Server) registerPaymentRoutes() {
	s.handle("GET /v1/agents/{agent}/payments", "studio,client", s.handleListPayments)
	s.handle("GET /v1/agents/{agent}/payments/{payment}", "studio,client", s.handleGetPayment)
	s.handle("POST /v1/agents/{agent}/payments/{payment}/decision", "studio-unscoped", s.handleDecidePayment)
	s.handle("POST /v1/agents/{agent}/payments/confirmations", "studio-unscoped", s.handleIngestPaymentConfirmation)
}
