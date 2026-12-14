// Package analyst computes the deterministic daily sales report of one agent
// from its own database and stores one row per local day. It never calls a
// model and never reads or stores message text, names, contact data or order
// notes: the report holds counts, catalog product codes and one rating average.
package analyst

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

const (
	// UnansweredAfter is how long a customer message may wait with no reply
	// before its conversation counts as unanswered.
	UnansweredAfter = time.Hour
	// AbandonedAfter is how long a draft order may stay a draft before it
	// counts as abandoned.
	AbandonedAfter = 2 * time.Hour
	// MaxTopProducts bounds the top products list.
	MaxTopProducts = 5
	// StaleAfter is how old a report may be to still be quoted in the briefing.
	StaleAfter = 36 * time.Hour
)

// Product is a catalog line sold in the window.
type Product struct {
	SKU  string `json:"sku"`
	Name string `json:"name,omitempty"`
	Qty  int    `json:"qty"`
}

// Metrics is the content of one daily report.
type Metrics struct {
	Day string `json:"day"`
	// Conversations had a customer message in the window.
	Conversations int `json:"conversations"`
	// Drafts is the number of orders started in the window; Confirmed how many
	// of them reached confirmed or later; ConversionPercent is Confirmed over
	// Drafts (0 when there are no drafts).
	Drafts            int `json:"drafts"`
	Confirmed         int `json:"confirmed"`
	ConversionPercent int `json:"conversion_percent"`
	// TopProducts counts units of confirmed orders of the window.
	TopProducts []Product `json:"top_products"`
	// Unanswered counts direct conversations active in the window whose last
	// message is the customer's, older than UnansweredAfter, with no person on
	// them. Abandoned counts drafts of the window still draft after AbandonedAfter.
	Unanswered int `json:"unanswered"`
	Abandoned  int `json:"abandoned"`
	// Handoffs started and returned to the bot in the window, and open at the end.
	HandoffsStarted  int `json:"handoffs_started"`
	HandoffsReturned int `json:"handoffs_returned"`
	HandoffsOpen     int `json:"handoffs_open"`
	// Reviews answered in the window and their average rating (0 with none).
	Reviews   int     `json:"reviews"`
	ReviewAvg float64 `json:"review_avg"`
}

// Report is a stored daily report.
type Report struct {
	Day       string
	CreatedAt time.Time
	Metrics   Metrics
}

// Compute builds the metrics of the window [from, to) for the given local day.
// Every figure is one SQL aggregate over this agent's database.
func Compute(ctx context.Context, db *sql.DB, day string, from, to time.Time) (Metrics, error) {
	m := Metrics{Day: day, TopProducts: []Product{}}
	f, t := from.UnixMilli(), to.UnixMilli()
	unans, aband := to.Add(-UnansweredAfter).UnixMilli(), to.Add(-AbandonedAfter).UnixMilli()
	const confirmedOrLater = "('confirmed', 'paid', 'shipped', 'delivered')"
	counts := []struct {
		dst   *int
		query string
		args  []any
	}{
		{&m.Conversations, `SELECT COUNT(DISTINCT m.conversation_id) FROM messages m JOIN conversations c ON c.id = m.conversation_id
			WHERE m.role = 'user' AND c.group_id = '' AND m.created_at >= ? AND m.created_at < ?`, []any{f, t}},
		{&m.Drafts, "SELECT COUNT(*) FROM orders WHERE created_at >= ? AND created_at < ?", []any{f, t}},
		{&m.Confirmed, "SELECT COUNT(*) FROM orders WHERE created_at >= ? AND created_at < ? AND status IN " + confirmedOrLater, []any{f, t}},
		{&m.Unanswered, `SELECT COUNT(*) FROM conversations c
			WHERE c.group_id = '' AND c.last_activity_at >= ? AND c.last_activity_at <= ?
			AND c.principal_id IN (SELECT id FROM contacts WHERE trust IN ('untrusted', 'customer'))
			AND NOT EXISTS (SELECT 1 FROM handoffs h WHERE h.conversation_id = c.id)
			AND (SELECT m.role FROM messages m WHERE m.conversation_id = c.id ORDER BY m.seq DESC LIMIT 1) = 'user'`, []any{f, unans}},
		{&m.Abandoned, "SELECT COUNT(*) FROM orders WHERE status = 'draft' AND created_at >= ? AND created_at < ? AND updated_at <= ?", []any{f, t, aband}},
		{&m.HandoffsStarted, "SELECT COUNT(*) FROM audit_log WHERE stage = 'handoff' AND reason LIKE '%: taken by a person%' AND at >= ? AND at < ?", []any{f, t}},
		{&m.HandoffsReturned, "SELECT COUNT(*) FROM audit_log WHERE stage = 'handoff' AND reason LIKE '%: returned to the bot%' AND at >= ? AND at < ?", []any{f, t}},
		{&m.HandoffsOpen, "SELECT COUNT(*) FROM handoffs", nil},
		{&m.Reviews, "SELECT COUNT(*) FROM reviews WHERE state = 'answered' AND rating IS NOT NULL AND answered_at >= ? AND answered_at < ?", []any{f, t}},
	}
	for _, c := range counts {
		if err := db.QueryRowContext(ctx, c.query, c.args...).Scan(c.dst); err != nil {
			return Metrics{}, fmt.Errorf("analyst: %w", err)
		}
	}
	if m.Drafts > 0 {
		m.ConversionPercent = int(math.Round(float64(m.Confirmed) * 100 / float64(m.Drafts)))
	}
	if m.Reviews > 0 {
		var avg float64
		if err := db.QueryRowContext(ctx, "SELECT AVG(rating) FROM reviews WHERE state = 'answered' AND rating IS NOT NULL AND answered_at >= ? AND answered_at < ?", f, t).Scan(&avg); err != nil {
			return Metrics{}, fmt.Errorf("analyst: %w", err)
		}
		m.ReviewAvg = math.Round(avg*100) / 100
	}
	rows, err := db.QueryContext(ctx, `SELECT json_extract(j.value, '$.sku'), COALESCE(json_extract(j.value, '$.name'), ''), SUM(json_extract(j.value, '$.qty'))
		FROM orders o, json_each(o.items) j
		WHERE o.created_at >= ? AND o.created_at < ? AND o.status IN `+confirmedOrLater+`
		GROUP BY 1, 2 ORDER BY 3 DESC, 1, 2 LIMIT ?`, f, t, MaxTopProducts)
	if err != nil {
		return Metrics{}, fmt.Errorf("analyst: top products: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p Product
		var sku sql.NullString
		if err := rows.Scan(&sku, &p.Name, &p.Qty); err != nil {
			return Metrics{}, fmt.Errorf("analyst: top products: %w", err)
		}
		if p.SKU = sku.String; p.SKU != "" {
			m.TopProducts = append(m.TopProducts, p)
		}
	}
	return m, rows.Err()
}

// Save stores the report of a local day. A day that already has a report keeps
// it and Save reports false, so a retried or doubled job changes nothing.
func Save(ctx context.Context, db *sql.DB, m Metrics, now time.Time) (bool, error) {
	if len(m.Day) != 10 {
		return false, errors.New("analyst: day must be YYYY-MM-DD")
	}
	raw, err := json.Marshal(m)
	if err != nil {
		return false, err
	}
	res, err := db.ExecContext(ctx, `INSERT INTO sales_reports (day, created_at, metrics) VALUES (?, ?, ?)
		ON CONFLICT (day) DO NOTHING`, m.Day, now.UnixMilli(), string(raw))
	if err != nil {
		return false, fmt.Errorf("analyst: save: %w", err)
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// Latest returns the newest stored report, or false when there is none.
func Latest(ctx context.Context, db *sql.DB) (Report, bool, error) {
	var r Report
	var at int64
	var raw string
	err := db.QueryRowContext(ctx, "SELECT day, created_at, metrics FROM sales_reports ORDER BY day DESC LIMIT 1").Scan(&r.Day, &at, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return Report{}, false, nil
	}
	if err != nil {
		return Report{}, false, fmt.Errorf("analyst: latest: %w", err)
	}
	r.CreatedAt = time.UnixMilli(at).UTC()
	if err := json.Unmarshal([]byte(raw), &r.Metrics); err != nil {
		return Report{}, false, fmt.Errorf("analyst: stored report: %w", err)
	}
	return r, true, nil
}

// Line renders the report as one Spanish line for the owner briefing.
func Line(r Report) string {
	m := r.Metrics
	var b strings.Builder
	fmt.Fprintf(&b, "Ventas (informe %s): %d conversaciones, %d pedidos iniciados y %d confirmados (%d%%)", r.Day, m.Conversations, m.Drafts, m.Confirmed, m.ConversionPercent)
	if len(m.TopProducts) > 0 {
		codes := make([]string, 0, len(m.TopProducts))
		for _, p := range m.TopProducts {
			codes = append(codes, fmt.Sprintf("%s x%d", p.SKU, p.Qty))
		}
		b.WriteString(", más vendidos: " + strings.Join(codes, ", "))
	}
	fmt.Fprintf(&b, ". Sin respuesta: %d, abandonados: %d, con un asesor: %d", m.Unanswered, m.Abandoned, m.HandoffsOpen)
	if m.Reviews > 0 {
		fmt.Fprintf(&b, ", calificación media %.2f (%d)", m.ReviewAvg, m.Reviews)
	}
	b.WriteString(".")
	return b.String()
}
