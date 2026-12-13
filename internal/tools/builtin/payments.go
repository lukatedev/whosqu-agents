package builtin

import (
	"context"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// PaymentReviewEvent is the event kind published when a proof is queued. It is
// the same string as bus.PaymentReview; the engine passes the publisher.
const PaymentReviewEvent = "payment.review"

// Payments enables payment_proof_submit for an agent whose agent.yaml has a
// payments block. Nil leaves the tool out.
type Payments struct {
	Config *config.Payments
	// Publish announces a queued review (kind, review id) to admin clients. Optional.
	Publish func(ctx context.Context, id core.Identity, kind, ref string)
}

const paymentReceived = "The payment proof was received and is now waiting for a person to verify it. " +
	"Never tell the customer that the payment is confirmed or approved: say that the team is verifying it and will follow up."

// paymentTools registers payment_proof_submit.
//
// EffectWriteInternal on purpose: the tool only appends a pending row for a
// person to review; it sends nothing, approves nothing and calls nothing
// external. The engine never moves a review out of "pending".
func paymentTools(d Deps) []core.Tool {
	cfg := d.Payments.Config
	type args struct {
		Method    string `json:"method"`
		Amount    string `json:"amount"`
		Currency  string `json:"currency"`
		Reference string `json:"reference"`
		PaidAt    string `json:"paid_at"`
		ProofRef  string `json:"proof_ref"`
	}
	methods := make([]string, 0, len(cfg.Methods))
	ids := make([]string, 0, len(cfg.Methods))
	for _, m := range cfg.Methods {
		line := m.ID + " (" + m.Label + ")"
		if m.Instructions != "" {
			line += ": " + m.Instructions
		}
		methods = append(methods, line)
		ids = append(ids, m.ID)
	}
	desc := "Record a payment proof the customer sent (screenshot or PDF) so a person verifies it. " +
		"Ask the customer for the proof first, then call this with the data you can read from it. " +
		"This never confirms a payment: a person always reviews it. Accepted methods: " + strings.Join(methods, "; ") + ". " +
		"Amount is a plain number in " + cfg.Currency + " without symbols or separators (125000 or 125000.50); paid_at is YYYY-MM-DD."
	return []core.Tool{define("payment_proof_submit", desc, core.EffectWriteInternal, core.TrustCustomer, false, false,
		object([]string{"method", "amount", "paid_at"}, map[string]any{
			"method":    str("Payment method id", ids...),
			"amount":    str("Amount paid, plain number"),
			"currency":  str("Currency code; defaults to " + cfg.Currency),
			"reference": str("Transaction or reference number shown on the proof, if any"),
			"paid_at":   str("Date of the payment, YYYY-MM-DD"),
			"proof_ref": str("Reference of the attachment the customer sent; empty uses the latest one in this chat"),
		}),
		func(ctx context.Context, id core.Identity, a args) (answer, error) {
			if a.Currency == "" {
				a.Currency = cfg.Currency
			}
			in := payments.Submission{Identity: id, Method: a.Method, Amount: a.Amount, Currency: a.Currency,
				Reference: a.Reference, PaidAt: a.PaidAt, ProofRef: a.ProofRef}
			if DryRun(ctx) {
				return ok("Dry run: a payment proof would be queued for human review.")
			}
			r, dup, err := payments.New(d.DB).Submit(ctx, cfg, in)
			if err != nil {
				return answer{}, err
			}
			// A repeated proof returns the existing review: announce only new ones.
			if !dup && d.Payments.Publish != nil {
				d.Payments.Publish(ctx, id, PaymentReviewEvent, r.ID)
			}
			return ok(paymentReceived)
		})}
}
