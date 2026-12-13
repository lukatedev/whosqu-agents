package payments_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const tenant = "shop"

var cfg = &config.Payments{
	Currency:       "COP",
	Methods:        []config.PaymentMethod{{ID: "nequi", Label: "Nequi"}, {ID: "bancolombia", Label: "Bancolombia transfer"}},
	TrustedSenders: []string{"alertas@bank.example.test"},
}

func openDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func newStore(t *testing.T) (*payments.Store, *sql.DB) {
	db := openDB(t)
	s := payments.New(db)
	now := time.Date(2030, 3, 10, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { now = now.Add(time.Second); return now })
	return s, db
}

func exec(t *testing.T, db *sql.DB, q string, args ...any) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), q, args...); err != nil {
		t.Fatal(err)
	}
}

// chat creates a direct conversation of principal and returns the identity of a turn in it.
func chat(t *testing.T, db *sql.DB, conv, principal string) core.Identity {
	t.Helper()
	exec(t, db, "INSERT OR IGNORE INTO contacts (id, created_at) VALUES (?, 1)", principal)
	exec(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'fake', 'a', ?, 'customer', ?, 1, 1)`, conv, conv, principal)
	p := core.Profile{ID: "customer", TenantID: tenant, Kind: core.ProfileCustomer}
	id, err := core.NewIdentity(tenant, p, core.PrincipalID(principal), core.TrustCustomer, core.OriginDirect, core.ConversationID(conv), core.TurnID("t-"+conv))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

var msgSeq int

// send stores an inbound user message that carries an attachment.
func send(t *testing.T, db *sql.DB, conv, principal, ref, mime string) {
	t.Helper()
	parts, err := json.Marshal([]core.Part{{Attachment: &core.Attachment{Ref: ref, Name: ref + ".png", MIME: mime}, Trust: core.TrustCustomer}})
	if err != nil {
		t.Fatal(err)
	}
	msgSeq++
	exec(t, db, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES (?, ?, ?, 'user', ?, 1)`,
		"m"+string(rune('a'+msgSeq)), conv, principal, string(parts))
}

func sub(id core.Identity) payments.Submission {
	return payments.Submission{Identity: id, Method: "nequi", Amount: "125000", Currency: "COP", Reference: "TX-9981", PaidAt: "2030-03-09"}
}

func conf(sender, amount, ref string) payments.Confirmation {
	return payments.Confirmation{Sender: sender, ReceivedAt: "2030-03-09T18:00:00Z", Amount: amount, Currency: "COP", Reference: ref, Subject: "Transferencia recibida"}
}

func TestPAY01_SubmitOnlyEverCreatesPendingNormalReviews(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	r, dup, err := s.Submit(t.Context(), cfg, sub(id))
	if err != nil || dup {
		t.Fatalf("submit: %v dup=%v", err, dup)
	}
	if r.Status != payments.StatusPending || r.Priority != payments.PriorityNormal || r.DecidedAt != nil || r.AmountMinor != 12500000 {
		t.Fatalf("unexpected review %+v", r)
	}
	if r.ProofRef != "media-1" || r.Principal != "alice" || r.Conversation != "c1" {
		t.Fatalf("identity or proof not taken from the invocation: %+v", r)
	}
	// A matching trusted bank email raises priority and still leaves it pending.
	if _, err := s.Ingest(t.Context(), cfg, conf("alertas@bank.example.test", "125000", "TX-9981")); err != nil {
		t.Fatal(err)
	}
	got, err := s.Get(t.Context(), r.ID)
	if err != nil || got.Status != payments.StatusPending || got.Priority != payments.PriorityHigh {
		t.Fatalf("after confirmation: %+v %v", got, err)
	}
	var confirmed int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews WHERE status <> 'pending'`).Scan(&confirmed); err != nil || confirmed != 0 {
		t.Fatalf("a review left pending without a person: %d %v", confirmed, err)
	}
}

func TestPAY01_SubmitValidatesAgainstConfig(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	for name, mut := range map[string]func(*payments.Submission){
		"unknown method": func(x *payments.Submission) { x.Method = "bitcoin" },
		"wrong currency": func(x *payments.Submission) { x.Currency = "USD" },
		"zero amount":    func(x *payments.Submission) { x.Amount = "0" },
		"symbol amount":  func(x *payments.Submission) { x.Amount = "$125.000" },
		"future date":    func(x *payments.Submission) { x.PaidAt = "2031-01-01" },
		"bad date":       func(x *payments.Submission) { x.PaidAt = "yesterday" },
		"hostile ref":    func(x *payments.Submission) { x.Reference = "<script>" },
	} {
		in := sub(id)
		mut(&in)
		if _, _, err := s.Submit(t.Context(), cfg, in); !errors.Is(err, payments.ErrInvalid) {
			t.Errorf("%s: err=%v, want ErrInvalid", name, err)
		}
	}
	if _, _, err := s.Submit(t.Context(), nil, sub(id)); !errors.Is(err, core.ErrPermissionDenied) {
		t.Errorf("no payments config: err=%v", err)
	}
}

func TestPAY01_PerChatRateLimitAndDuplicateProof(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	first, _, err := s.Submit(t.Context(), cfg, sub(id))
	if err != nil {
		t.Fatal(err)
	}
	again, dup, err := s.Submit(t.Context(), cfg, sub(id))
	if err != nil || !dup || again.ID != first.ID {
		t.Fatalf("the same proof must not create a second review: %+v dup=%v err=%v", again, dup, err)
	}
	for i := 2; i <= 5; i++ {
		ref := "media-" + string(rune('0'+i))
		send(t, db, "c1", "alice", ref, "image/png")
		in := sub(id)
		in.ProofRef = ref
		if _, _, err := s.Submit(t.Context(), cfg, in); err != nil {
			t.Fatalf("submission %d: %v", i, err)
		}
	}
	send(t, db, "c1", "alice", "media-6", "image/png")
	in := sub(id)
	in.ProofRef = "media-6"
	if _, _, err := s.Submit(t.Context(), cfg, in); !errors.Is(err, core.ErrRateLimited) {
		t.Fatalf("sixth proof in an hour: err=%v, want ErrRateLimited", err)
	}
	// Another chat is not affected.
	other := chat(t, db, "c2", "bob")
	send(t, db, "c2", "bob", "media-b", "application/pdf")
	if _, _, err := s.Submit(t.Context(), cfg, sub(other)); err != nil {
		t.Fatalf("other chat: %v", err)
	}
}

func TestPAY02_UntrustedSenderNeverRaisesPriority(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	r, _, err := s.Submit(t.Context(), cfg, sub(id))
	if err != nil {
		t.Fatal(err)
	}
	for _, sender := range []string{
		"alertas@bank.example.test.evil.test", "x+alertas@bank.example.test", "alertas@sub.bank.example.test",
		"evil@bank.example.test", "bank.example.test", "@bank.example.test", "alertas@bank.example.tes",
	} {
		raised, err := s.Ingest(t.Context(), cfg, conf(sender, "125000", "TX-9981"))
		if err != nil && !errors.Is(err, payments.ErrInvalid) {
			t.Fatalf("%s: %v", sender, err)
		}
		if raised != nil {
			t.Fatalf("sender %q raised a review", sender)
		}
	}
	// A display-name form is not an exact address: refused outright.
	if _, err := s.Ingest(t.Context(), cfg, conf("Bank <alertas@bank.example.test>", "125000", "TX-9981")); !errors.Is(err, payments.ErrInvalid) {
		t.Fatalf("display-name sender accepted: %v", err)
	}
	got, _ := s.Get(t.Context(), r.ID)
	if got.Priority != payments.PriorityNormal || got.MatchedConfirmationID != "" {
		t.Fatalf("untrusted mail changed the review: %+v", got)
	}
	// A matching untrusted email arriving before the proof does not raise it either.
	if _, err := s.Ingest(t.Context(), cfg, conf("attacker@evil.test", "99000", "TX-1")); err != nil {
		t.Fatal(err)
	}
	send(t, db, "c1", "alice", "media-2", "image/png")
	in := sub(id)
	in.ProofRef, in.Amount, in.Reference = "media-2", "99000", "TX-1"
	r2, _, err := s.Submit(t.Context(), cfg, in)
	if err != nil || r2.Priority != payments.PriorityNormal {
		t.Fatalf("early untrusted mail raised a later review: %+v %v", r2, err)
	}
}

func TestPAY03_TrustedConfirmationMatchingRules(t *testing.T) {
	type tc struct {
		name               string
		reviewRef, mailRef string
		amount, mailAmount string
		mailAt             string
		want               bool
	}
	for _, c := range []tc{
		{"reference and amount", "TX-9981", "tx 9981", "125000", "125000", "2030-03-09T18:00:00Z", true},
		{"reference matches, date far away", "TX-9981", "TX9981", "125000", "125000", "2029-12-01T00:00:00Z", true},
		{"amount and date, no references", "", "", "125000", "125000.00", "2030-03-09T18:00:00Z", true},
		{"amount and date, mail has no reference", "TX-9981", "", "125000", "125000", "2030-03-09T18:00:00Z", true},
		{"different references", "TX-9981", "TX-0000", "125000", "125000", "2030-03-09T18:00:00Z", false},
		{"different amount", "TX-9981", "TX-9981", "125000", "125001", "2030-03-09T18:00:00Z", false},
		{"no reference and date out of window", "", "", "125000", "125000", "2030-03-01T18:00:00Z", false},
	} {
		for _, mailFirst := range []bool{false, true} {
			s, db := newStore(t)
			id := chat(t, db, "c1", "alice")
			send(t, db, "c1", "alice", "media-1", "image/png")
			in := sub(id)
			in.Reference, in.Amount = c.reviewRef, c.amount
			mail := conf("alertas@bank.example.test", c.mailAmount, c.mailRef)
			mail.ReceivedAt = c.mailAt
			var raised *payments.Review
			var r payments.Review
			var err error
			if mailFirst {
				if raised, err = s.Ingest(t.Context(), cfg, mail); err != nil {
					t.Fatal(err)
				}
				r, _, err = s.Submit(t.Context(), cfg, in)
			} else {
				r, _, err = s.Submit(t.Context(), cfg, in)
				if err == nil {
					raised, err = s.Ingest(t.Context(), cfg, mail)
				}
			}
			if err != nil {
				t.Fatalf("%s: %v", c.name, err)
			}
			got, _ := s.Get(t.Context(), r.ID)
			high := got.Priority == payments.PriorityHigh
			if high != c.want || got.Status != payments.StatusPending || (!mailFirst && (raised != nil) != c.want) {
				t.Errorf("%s (mailFirst=%v): priority=%s status=%s raised=%v, want high=%v", c.name, mailFirst, got.Priority, got.Status, raised != nil, c.want)
			}
		}
	}
}

func TestPAY03_OneConfirmationRaisesOneReviewAndRedeliveryIsNoop(t *testing.T) {
	s, db := newStore(t)
	a := chat(t, db, "c1", "alice")
	b := chat(t, db, "c2", "bob")
	send(t, db, "c1", "alice", "media-a", "image/png")
	send(t, db, "c2", "bob", "media-b", "image/png")
	ra, _, _ := s.Submit(t.Context(), cfg, sub(a))
	rb, _, _ := s.Submit(t.Context(), cfg, sub(b))
	raised, err := s.Ingest(t.Context(), cfg, conf("alertas@bank.example.test", "125000", "TX-9981"))
	if err != nil || raised == nil || raised.ID != ra.ID {
		t.Fatalf("oldest review must be raised: %+v %v", raised, err)
	}
	if again, err := s.Ingest(t.Context(), cfg, conf("alertas@bank.example.test", "125000", "TX-9981")); err != nil || again != nil {
		t.Fatalf("redelivery raised something: %+v %v", again, err)
	}
	if got, _ := s.Get(t.Context(), rb.ID); got.Priority != payments.PriorityNormal {
		t.Fatalf("second review raised by the same email: %+v", got)
	}
}

func TestPAY06_ProofMustBelongToThisConversation(t *testing.T) {
	s, db := newStore(t)
	mine := chat(t, db, "c1", "alice")
	_ = chat(t, db, "c2", "alice") // same customer, another chat
	_ = chat(t, db, "c3", "bob")
	send(t, db, "c2", "alice", "media-other-chat", "image/png")
	send(t, db, "c3", "bob", "media-bob", "image/png")
	for _, ref := range []string{"media-other-chat", "media-bob", "does-not-exist", ""} {
		in := sub(mine)
		in.ProofRef = ref
		if _, _, err := s.Submit(t.Context(), cfg, in); !errors.Is(err, payments.ErrInvalid) {
			t.Errorf("proof %q: err=%v, want ErrInvalid", ref, err)
		}
	}
	// Not an image or PDF.
	send(t, db, "c1", "alice", "media-audio", "audio/ogg")
	in := sub(mine)
	in.ProofRef = "media-audio"
	if _, _, err := s.Submit(t.Context(), cfg, in); !errors.Is(err, payments.ErrInvalid) {
		t.Errorf("audio proof accepted: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_reviews`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("rejected proofs left %d rows (%v)", n, err)
	}
	// The latest attachment of this chat is used when no reference is given.
	send(t, db, "c1", "alice", "media-mine", "image/jpeg")
	r, _, err := s.Submit(t.Context(), cfg, sub(mine))
	if err != nil || r.ProofRef != "media-mine" {
		t.Fatalf("default proof: %+v %v", r, err)
	}
}

func TestPAY07_SubjectErasureRemovesReviewsAndMatchedConfirmations(t *testing.T) {
	s, db := newStore(t)
	a := chat(t, db, "c1", "alice")
	b := chat(t, db, "c2", "bob")
	send(t, db, "c1", "alice", "media-a", "image/png")
	send(t, db, "c2", "bob", "media-b", "image/png")
	in := sub(b)
	in.Amount = "50000"
	ra, _, _ := s.Submit(t.Context(), cfg, sub(a))
	rb, _, _ := s.Submit(t.Context(), cfg, in)
	if _, err := s.Ingest(t.Context(), cfg, conf("alertas@bank.example.test", "125000", "TX-9981")); err != nil {
		t.Fatal(err)
	}
	rows, err := payments.SubjectRows(t.Context(), db, "alice")
	if err != nil || len(rows) != 1 || rows[0].ID != ra.ID {
		t.Fatalf("export: %+v %v", rows, err)
	}
	if err := payments.EraseSubject(t.Context(), db, "alice"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Get(t.Context(), ra.ID); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("erased review still readable: %v", err)
	}
	if _, err := s.Get(t.Context(), rb.ID); err != nil {
		t.Fatalf("another subject's review was erased: %v", err)
	}
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM payment_confirmations WHERE matched_review_id IS NOT NULL`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("matched confirmation survived erasure: %d %v", n, err)
	}
}

func TestPAY05_OnlyPendingReviewsCanBeDecided(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	r, _, _ := s.Submit(t.Context(), cfg, sub(id))
	if _, err := s.Decide(t.Context(), r.ID, "approved", "", "x"); !errors.Is(err, core.ErrInvalidArgs) {
		t.Fatalf("unknown decision accepted: %v", err)
	}
	got, err := s.Decide(t.Context(), r.ID, payments.StatusConfirmed, "seen in bank app", "tok_1")
	if err != nil || got.Status != payments.StatusConfirmed || got.DecidedAt == nil || got.DecidedBy != "tok_1" {
		t.Fatalf("decide: %+v %v", got, err)
	}
	if _, err := s.Decide(t.Context(), r.ID, payments.StatusRejected, "", "tok_2"); !errors.Is(err, core.ErrConflict) {
		t.Fatalf("a decided review was decided again: %v", err)
	}
	if _, err := s.Decide(t.Context(), "pay_missing", payments.StatusRejected, "", "tok"); !errors.Is(err, core.ErrNotFound) {
		t.Fatalf("missing review: %v", err)
	}
}

func TestParseAmount(t *testing.T) {
	for in, want := range map[string]int64{"125000": 12500000, "125000.5": 12500050, "0.01": 1, "7.25": 725} {
		if got, err := payments.ParseAmount(in); err != nil || got != want {
			t.Errorf("%q: %d %v, want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "0", "0.00", "-5", "1,000", "$5", "1e3", "1.234", "99999999999999999", " "} {
		if _, err := payments.ParseAmount(in); err == nil {
			t.Errorf("%q accepted", in)
		}
	}
}

var _ = context.Background

func TestPAY08_PendingProofIsUniqueInTheDatabase(t *testing.T) {
	s, db := newStore(t)
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	first, _, err := s.Submit(t.Context(), cfg, sub(id))
	if err != nil {
		t.Fatal(err)
	}
	dupSQL := `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, paid_at, proof_ref, created_at)
		SELECT ?, conversation_id, profile_id, principal_id, method, amount_minor, currency, paid_at, proof_ref, created_at FROM payment_reviews WHERE id = ?`
	if _, err := db.ExecContext(t.Context(), dupSQL, "pay_dup", first.ID); err == nil {
		t.Fatal("a second pending review of the same proof was accepted")
	}
	// Once decided, the proof may be submitted again.
	if _, err := s.Decide(t.Context(), first.ID, payments.StatusRejected, "", "tok"); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(t.Context(), dupSQL, "pay_again", first.ID); err != nil {
		t.Fatalf("a decided review must not block a new one: %v", err)
	}
}

func TestPAY08_ConcurrentSubmitsOfOneProofCreateOneReview(t *testing.T) {
	s, db := newStore(t)
	fixed := time.Date(2030, 3, 10, 12, 0, 0, 0, time.UTC)
	s.SetClock(func() time.Time { return fixed })
	id := chat(t, db, "c1", "alice")
	send(t, db, "c1", "alice", "media-1", "image/png")
	var wg sync.WaitGroup
	ids := make([]string, 6)
	errs := make([]error, 6)
	for i := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r, _, err := s.Submit(t.Context(), cfg, sub(id))
			ids[i], errs[i] = r.ID, err
		}()
	}
	wg.Wait()
	for i := range ids {
		if errs[i] != nil || ids[i] != ids[0] {
			t.Fatalf("submit %d: id=%q err=%v (first %q)", i, ids[i], errs[i], ids[0])
		}
	}
	var n int
	if err := db.QueryRow("SELECT COUNT(*) FROM payment_reviews").Scan(&n); err != nil || n != 1 {
		t.Fatalf("rows=%d %v", n, err)
	}
}
