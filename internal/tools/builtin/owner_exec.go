package builtin

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Owner executive tools: read-only business figures for the owner chat. They read
// only the agent database of the invoking tenant, never take a tenant, agent or
// contact argument, and never print contact names or phone numbers: customers
// appear only as conversation ids.

const ownerPendingLimit = 10

var ownerPeriods = []string{"today", "7d", "30d"}

// ownerSince returns the start of the period: midnight in the agent time zone for
// "today", otherwise a rolling window.
func ownerSince(period string, now time.Time, loc *time.Location) (time.Time, error) {
	switch period {
	case "today":
		n := now.In(loc)
		return time.Date(n.Year(), n.Month(), n.Day(), 0, 0, 0, 0, loc), nil
	case "7d":
		return now.AddDate(0, 0, -7), nil
	case "30d":
		return now.AddDate(0, 0, -30), nil
	}
	return time.Time{}, fmt.Errorf("%w: period must be today, 7d or 30d", errInput)
}

type ownerMoney struct {
	Currency string `json:"currency"`
	Amount   string `json:"amount"`
}

type ownerSummary struct {
	Period            string       `json:"period"`
	Conversations     int          `json:"conversations_active"`
	InboundMessages   int          `json:"messages_inbound"`
	OutboundMessages  int          `json:"messages_outbound"`
	NewContacts       int          `json:"new_contacts"`
	HandoffsOpen      int          `json:"handoffs_open"`
	HandoffsClosed    int          `json:"handoffs_closed_in_period"`
	ApprovalsPending  int          `json:"approvals_pending"`
	PaymentsPending   int          `json:"payments_pending"`
	PaymentsPriority  int          `json:"payments_priority"`
	PaymentsConfirmed int          `json:"payments_confirmed_in_period"`
	ConfirmedAmounts  []ownerMoney `json:"payments_confirmed_amounts"`
	ModelCostUSD      string       `json:"model_cost_usd"`
}

func scalar(ctx context.Context, db *sql.DB, query string, args ...any) (int64, error) {
	var n sql.NullInt64
	if err := db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
		return 0, fmt.Errorf("builtin: owner summary: %w", err)
	}
	return n.Int64, nil
}

func buildOwnerSummary(ctx context.Context, db *sql.DB, period string, since, now time.Time) (ownerSummary, error) {
	s := ownerSummary{Period: period, ConfirmedAmounts: []ownerMoney{}}
	ms, nowMs := since.UnixMilli(), now.UnixMilli()
	// Every query is bounded by the period or by a state, in SQL.
	counts := []struct {
		dst   *int
		query string
		args  []any
	}{
		{&s.Conversations, "SELECT COUNT(*) FROM conversations WHERE last_activity_at >= ?", []any{ms}},
		{&s.InboundMessages, "SELECT COUNT(*) FROM messages WHERE role = 'user' AND created_at >= ?", []any{ms}},
		{&s.OutboundMessages, "SELECT COUNT(*) FROM messages WHERE role = 'assistant' AND created_at >= ?", []any{ms}},
		{&s.NewContacts, "SELECT COUNT(*) FROM contacts WHERE trust IN ('untrusted', 'customer') AND created_at >= ?", []any{ms}},
		{&s.HandoffsOpen, "SELECT COUNT(*) FROM handoffs", nil},
		{&s.HandoffsClosed, "SELECT COUNT(*) FROM audit_log WHERE stage = 'handoff' AND reason LIKE '%: returned to the bot%' AND at >= ?", []any{ms}},
		{&s.ApprovalsPending, "SELECT COUNT(*) FROM approvals WHERE state = 'pending' AND expires_at > ?", []any{nowMs}},
		{&s.PaymentsPending, "SELECT COUNT(*) FROM payment_reviews WHERE status = 'pending'", nil},
		{&s.PaymentsPriority, "SELECT COUNT(*) FROM payment_reviews WHERE status = 'pending' AND priority = 'high'", nil},
		{&s.PaymentsConfirmed, "SELECT COUNT(*) FROM payment_reviews WHERE status = 'confirmed' AND decided_at >= ?", []any{ms}},
	}
	for _, c := range counts {
		n, err := scalar(ctx, db, c.query, c.args...)
		if err != nil {
			return s, err
		}
		*c.dst = int(n)
	}
	rows, err := db.QueryContext(ctx, `SELECT currency, SUM(amount_minor) FROM payment_reviews
		WHERE status = 'confirmed' AND decided_at >= ? GROUP BY currency ORDER BY currency`, ms)
	if err != nil {
		return s, fmt.Errorf("builtin: owner summary: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var cur string
		var minor int64
		if err := rows.Scan(&cur, &minor); err != nil {
			return s, fmt.Errorf("builtin: owner summary: %w", err)
		}
		s.ConfirmedAmounts = append(s.ConfirmedAmounts, ownerMoney{cur, fmt.Sprintf("%d.%02d", minor/100, minor%100)})
	}
	if err := rows.Err(); err != nil {
		return s, fmt.Errorf("builtin: owner summary: %w", err)
	}
	micro, err := scalar(ctx, db, "SELECT SUM(cost_micro_usd) FROM usage WHERE created_at >= ?", ms)
	if err != nil {
		return s, err
	}
	s.ModelCostUSD = fmt.Sprintf("%d.%06d", micro/1_000_000, micro%1_000_000)
	return s, nil
}

type ownerPayment struct {
	ID         string `json:"id"`
	Amount     string `json:"amount"`
	Currency   string `json:"currency"`
	Priority   string `json:"priority"`
	AgeMinutes int64  `json:"age_minutes"`
}

type ownerHandoff struct {
	Conversation string `json:"conversation"`
	AgeMinutes   int64  `json:"age_minutes"`
	Reason       string `json:"reason"`
}

type ownerApproval struct {
	ID         string `json:"id"`
	Tool       string `json:"tool"`
	AgeMinutes int64  `json:"age_minutes"`
}

type ownerPending struct {
	Payments  []ownerPayment  `json:"payment_reviews"`
	Handoffs  []ownerHandoff  `json:"open_handoffs"`
	Approvals []ownerApproval `json:"pending_approvals"`
}

func ageMinutes(now time.Time, createdMs int64) int64 {
	return max(0, (now.UnixMilli()-createdMs)/60_000)
}

func buildOwnerPending(ctx context.Context, db *sql.DB, now time.Time) (ownerPending, error) {
	p := ownerPending{Payments: []ownerPayment{}, Handoffs: []ownerHandoff{}, Approvals: []ownerApproval{}}
	nowMs := now.UnixMilli()
	fail := func(err error) (ownerPending, error) { return p, fmt.Errorf("builtin: owner pending: %w", err) }

	rows, err := db.QueryContext(ctx, `SELECT id, amount_minor, currency, priority, created_at FROM payment_reviews
		WHERE status = 'pending' ORDER BY (priority = 'high') DESC, created_at, id LIMIT ?`, ownerPendingLimit)
	if err != nil {
		return fail(err)
	}
	for rows.Next() {
		var r ownerPayment
		var minor, at int64
		if err := rows.Scan(&r.ID, &minor, &r.Currency, &r.Priority, &at); err != nil {
			rows.Close()
			return fail(err)
		}
		r.Amount, r.AgeMinutes = fmt.Sprintf("%d.%02d", minor/100, minor%100), ageMinutes(now, at)
		p.Payments = append(p.Payments, r)
	}
	if err := rows.Close(); err != nil {
		return fail(err)
	}

	rows, err = db.QueryContext(ctx, "SELECT conversation_id, cause, started_at FROM handoffs ORDER BY started_at, rowid LIMIT ?", ownerPendingLimit)
	if err != nil {
		return fail(err)
	}
	for rows.Next() {
		var h ownerHandoff
		var at int64
		if err := rows.Scan(&h.Conversation, &h.Reason, &at); err != nil {
			rows.Close()
			return fail(err)
		}
		h.AgeMinutes = ageMinutes(now, at)
		p.Handoffs = append(p.Handoffs, h)
	}
	if err := rows.Close(); err != nil {
		return fail(err)
	}

	rows, err = db.QueryContext(ctx, `SELECT id, tool, created_at FROM approvals
		WHERE state = 'pending' AND expires_at > ? ORDER BY created_at, id LIMIT ?`, nowMs, ownerPendingLimit)
	if err != nil {
		return fail(err)
	}
	for rows.Next() {
		var a ownerApproval
		var at int64
		if err := rows.Scan(&a.ID, &a.Tool, &at); err != nil {
			rows.Close()
			return fail(err)
		}
		a.AgeMinutes = ageMinutes(now, at)
		p.Approvals = append(p.Approvals, a)
	}
	if err := rows.Close(); err != nil {
		return fail(err)
	}
	return p, nil
}

// ownerExecTools registers owner_business_summary, owner_pending_items and owner_sales_report.
//
// EffectRead: both only run SELECTs on the agent database of this tenant. They
// need TrustOwner, are not offered to subagents or jobs, and the closed schema
// has no tenant, agent or contact selector.
func ownerExecTools(d Deps) []core.Tool {
	type summaryArgs struct {
		Period string `json:"period"`
	}
	type noArgs struct{}
	periods := append([]string(nil), ownerPeriods...)
	sort.Strings(periods)
	return []core.Tool{
		define("owner_business_summary", "Business figures of this agent for the owner: conversations, messages, new contacts, handoffs, "+
			"pending approvals, payments (pending, priority, confirmed with totals per currency) and model cost for a period. "+
			"Owner only; customers are never named.",
			core.EffectRead, core.TrustOwner, false, false,
			object([]string{"period"}, map[string]any{"period": str("today (since midnight), 7d or 30d", periods...)}),
			func(ctx context.Context, _ core.Identity, a summaryArgs) (answer, error) {
				now := time.Now()
				since, err := ownerSince(a.Period, now, d.Location)
				if err != nil {
					return answer{}, err
				}
				s, err := buildOwnerSummary(ctx, d.DB, a.Period, since, now)
				if err != nil {
					return answer{}, err
				}
				return ok(s)
			}),
		define("owner_pending_items", "List what waits for the owner: up to 10 payment reviews, open handoffs and pending approvals, "+
			"identified by id and age only (no customer names or phone numbers).",
			core.EffectRead, core.TrustOwner, false, false, object(nil, map[string]any{}),
			func(ctx context.Context, _ core.Identity, _ noArgs) (answer, error) {
				p, err := buildOwnerPending(ctx, d.DB, time.Now())
				if err != nil {
					return answer{}, err
				}
				return ok(p)
			}),
		define("owner_sales_report", "Latest daily sales report of this agent for the owner: conversations, orders started and confirmed "+
			"with the conversion percentage, top products, unanswered and abandoned conversations, handoffs and the review average. "+
			"Counts and product codes only; no customer text. Empty until the sales analyst has run.",
			core.EffectRead, core.TrustOwner, false, false, object(nil, map[string]any{}),
			func(ctx context.Context, _ core.Identity, _ noArgs) (answer, error) {
				r, found, err := analyst.Latest(ctx, d.DB)
				if err != nil {
					return answer{}, err
				}
				if !found {
					return ok(map[string]any{"report": nil, "note": "no sales report yet"})
				}
				return ok(map[string]any{"report": r.Metrics, "stored_at": r.CreatedAt.Format(time.RFC3339)})
			}),
	}
}
