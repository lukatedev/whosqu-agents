package analyst_test

import (
	"database/sql"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/analyst"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

var (
	now  = time.Date(2026, 12, 14, 23, 55, 0, 0, time.UTC)
	from = time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
)

const secretText = "SECRET-MESSAGE-TEXT-4111"

func open(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

func at(h int) int64 { return from.Add(time.Duration(h) * time.Hour).UnixMilli() }

func conv(t *testing.T, db *sql.DB, id, principal string, last int64) {
	t.Helper()
	exec(t, db, "INSERT OR IGNORE INTO contacts (id, display_name, trust, created_at) VALUES (?, 'Maria Perez', 'customer', 1)", principal)
	exec(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'fake', 'a', ?, 'public', ?, 1, ?)`, id, "chat-"+id, principal, last)
}

func msg(t *testing.T, db *sql.DB, id, conv, role string, created int64) {
	t.Helper()
	parts, _ := json.Marshal([]map[string]string{{"text": secretText}})
	exec(t, db, "INSERT INTO messages (id, conversation_id, role, parts_json, created_at) VALUES (?, ?, ?, ?, ?)", id, conv, role, string(parts), created)
}

func order(t *testing.T, db *sql.DB, id, status string, created int64, items string) {
	t.Helper()
	exec(t, db, `INSERT INTO orders (id, conversation_id, contact_id, status, items, total_minor, currency, notes, created_at, updated_at)
		VALUES (?, 'c1', 'p1', ?, ?, 100, 'COP', ?, ?, ?)`, id, status, items, secretText, created, created)
}

// seed builds a known day: 4 conversations with customer messages in the window
// (one answered, one unanswered, one with a person, one old), 4 orders (2 confirmed
// or later, 1 abandoned draft, 1 cancelled) and 2 reviews.
func seed(t *testing.T, db *sql.DB) {
	t.Helper()
	conv(t, db, "c1", "p1", at(10))
	msg(t, db, "m1", "c1", "user", at(9))
	msg(t, db, "m2", "c1", "assistant", at(10)) // answered
	conv(t, db, "c2", "p2", at(12))
	msg(t, db, "m3", "c2", "user", at(12)) // unanswered, older than an hour at 23:55
	conv(t, db, "c3", "p3", at(13))
	msg(t, db, "m4", "c3", "user", at(13))
	exec(t, db, "INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('c3', 'request', ?)", at(13)) // with a person: not unanswered
	conv(t, db, "c4", "p4", from.Add(-30*time.Hour).UnixMilli())
	msg(t, db, "m5", "c4", "user", from.Add(-30*time.Hour).UnixMilli()) // outside the window
	conv(t, db, "c5", "p5", at(23)+50*60_000)
	msg(t, db, "m6", "c5", "user", at(23)+50*60_000) // waiting 5 minutes only: not unanswered yet

	order(t, db, "o1", "confirmed", at(9), `[{"sku":"PIZZA","name":"Pizza","qty":2,"unit_price":100},{"sku":"COLA","name":"Cola","qty":1,"unit_price":50}]`)
	order(t, db, "o2", "delivered", at(11), `[{"sku":"PIZZA","name":"Pizza","qty":3,"unit_price":100}]`)
	order(t, db, "o3", "draft", at(8), `[{"sku":"TORTA","name":"Torta","qty":9,"unit_price":100}]`) // abandoned
	order(t, db, "o4", "cancelled", at(7), `[{"sku":"TORTA","name":"Torta","qty":9,"unit_price":100}]`)

	exec(t, db, "INSERT INTO reviews (id, ref, contact_id, conversation_id, state, rating, comment, created_at, answered_at) VALUES ('r1', 'order:o1', 'p1', 'c1', 'answered', 5, ?, 1, ?)", secretText, at(15))
	exec(t, db, "INSERT INTO reviews (id, ref, contact_id, conversation_id, state, rating, created_at, answered_at) VALUES ('r2', 'order:o2', 'p1', 'c1', 'answered', 4, 1, ?)", at(16))
	exec(t, db, "INSERT INTO reviews (id, ref, contact_id, conversation_id, state, created_at) VALUES ('r3', 'order:o3', 'p1', 'c1', 'requested', 1)")
	exec(t, db, "INSERT INTO audit_log (at, stage, decision, reason) VALUES (?, 'handoff', 'allow', 'conversation c3: taken by a person, cause request')", at(13))
	exec(t, db, "INSERT INTO audit_log (at, stage, decision, reason) VALUES (?, 'handoff', 'allow', 'conversation c9: returned to the bot')", at(14))
	exec(t, db, "INSERT INTO audit_log (at, stage, decision, reason) VALUES (?, 'handoff', 'allow', 'conversation c8: taken by a person, cause request')", from.Add(-48*time.Hour).UnixMilli())
}

func TestSalesAnalyst_MetricsAreCorrectOnSyntheticData(t *testing.T) {
	db := open(t)
	seed(t, db)
	m, err := analyst.Compute(t.Context(), db, "2026-12-14", from, now)
	if err != nil {
		t.Fatal(err)
	}
	want := analyst.Metrics{
		Day: "2026-12-14", Conversations: 4, Drafts: 4, Confirmed: 2, ConversionPercent: 50,
		TopProducts: []analyst.Product{{SKU: "PIZZA", Name: "Pizza", Qty: 5}, {SKU: "COLA", Name: "Cola", Qty: 1}},
		Unanswered:  1, Abandoned: 1, HandoffsStarted: 1, HandoffsReturned: 1, HandoffsOpen: 1, Reviews: 2, ReviewAvg: 4.5,
	}
	got, _ := json.Marshal(m)
	exp, _ := json.Marshal(want)
	if string(got) != string(exp) {
		t.Fatalf("metrics\n got %s\nwant %s", got, exp)
	}
}

func TestSalesAnalyst_EmptyDayIsZeroNotAnError(t *testing.T) {
	m, err := analyst.Compute(t.Context(), open(t), "2026-12-14", from, now)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(m)
	if m.ConversionPercent != 0 || m.ReviewAvg != 0 || !strings.Contains(string(raw), `"top_products":[]`) {
		t.Fatalf("empty day: %s", raw)
	}
}

func TestSalesAnalyst_SaveIsIdempotentPerDay(t *testing.T) {
	db := open(t)
	seed(t, db)
	m, _ := analyst.Compute(t.Context(), db, "2026-12-14", from, now)
	if ok, err := analyst.Save(t.Context(), db, m, now); err != nil || !ok {
		t.Fatalf("first save: %v %v", ok, err)
	}
	m.Conversations = 99
	if ok, err := analyst.Save(t.Context(), db, m, now.Add(time.Hour)); err != nil || ok {
		t.Fatalf("second save of the same day: %v %v", ok, err)
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM sales_reports").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows = %d %v", n, err)
	}
	r, found, err := analyst.Latest(t.Context(), db)
	if err != nil || !found || r.Day != "2026-12-14" || r.Metrics.Conversations != 4 {
		t.Fatalf("latest = %+v %v %v", r, found, err)
	}
	if _, ok, _ := analyst.Latest(t.Context(), open(t)); ok {
		t.Fatal("empty database reported a report")
	}
}

func TestSalesAnalyst_ReportHoldsNoMessageTextOrContactData(t *testing.T) {
	db := open(t)
	seed(t, db)
	m, _ := analyst.Compute(t.Context(), db, "2026-12-14", from, now)
	if _, err := analyst.Save(t.Context(), db, m, now); err != nil {
		t.Fatal(err)
	}
	var stored string
	if err := db.QueryRow("SELECT metrics FROM sales_reports").Scan(&stored); err != nil {
		t.Fatal(err)
	}
	r, _, _ := analyst.Latest(t.Context(), db)
	for _, s := range []string{stored, analyst.Line(r)} {
		for _, bad := range []string{secretText, "Maria", "Perez", "chat-c", "p1", "p2"} {
			if strings.Contains(s, bad) {
				t.Fatalf("report leaks %q: %s", bad, s)
			}
		}
	}
	if line := analyst.Line(r); !strings.Contains(line, "PIZZA x5") || !strings.Contains(line, "2026-12-14") {
		t.Fatalf("line = %q", line)
	}
}
