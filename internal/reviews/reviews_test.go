package reviews_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestReviews_ParseReplyRatingAndComment(t *testing.T) {
	for _, c := range []struct {
		in      string
		rating  int
		comment string
		ok      bool
	}{
		{"5", 5, "", true},
		{" 4 ", 4, "", true},
		{"4/5", 4, "", true},
		{"5 estrellas", 5, "", true},
		{"4 estrellas, muy bueno", 4, "muy bueno", true},
		{"4, muy buen servicio", 4, "muy buen servicio", true},
		{"3. llegó tarde", 3, "llegó tarde", true},
		{"3 - llegó tarde", 3, "llegó tarde", true},
		{"1, no sirvió", 1, "no sirvió", true},
		{"5!", 5, "", true},
		// Ordinary conversation is never a review answer.
		{"hola", 0, "", false},
		{"Muy buen servicio", 0, "", false},
		{"necesito cambiar mi cita", 0, "", false},
		{"quiero 2 cajas", 0, "", false},
		{"3 camisas", 0, "", false},
		{"2 cajas", 0, "", false},
		{"1 pedido más", 0, "", false},
		{"10 pedidos", 0, "", false},
		{"10 pedidos de camisas", 0, "", false},
		{"5estrellasx", 0, "", false},
		{"25", 0, "", false},
		{"0", 0, "", false},
		{"6", 0, "", false},
		{"¿cuándo llega mi pedido?", 0, "", false},
		{"", 0, "", false},
	} {
		r, cm, ok := reviews.ParseReply(c.in)
		if r != c.rating || cm != c.comment || ok != c.ok {
			t.Errorf("ParseReply(%q) = %d %q %v, want %d %q %v", c.in, r, cm, ok, c.rating, c.comment, c.ok)
		}
	}
	if _, _, ok := reviews.ParseReply(string(make([]byte, 600))); ok {
		t.Error("a long text is not a review answer")
	}
}

func TestReviews_StoreOneReviewPerRefAndOneAnswer(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	st := reviews.New(db)
	st.SetClock(func() time.Time { return now })
	d := reviews.Due{Ref: "order:o1", Contact: "c1", Conversation: "conv-1"}
	a, err := st.Begin(t.Context(), d)
	if err != nil {
		t.Fatal(err)
	}
	b, err := st.Begin(t.Context(), d)
	if err != nil || a.ID != b.ID {
		t.Fatalf("second Begin created another review: %v %v", err, b.ID)
	}
	if _, found, _ := st.Awaiting(t.Context(), "c1", now); found {
		t.Fatal("a pending review is not awaiting an answer")
	}
	if err := st.MarkRequested(t.Context(), a.ID, now); err != nil {
		t.Fatal(err)
	}
	if _, found, _ := st.Awaiting(t.Context(), "c2", now); found {
		t.Fatal("another contact's request is awaiting")
	}
	if _, found, _ := st.Awaiting(t.Context(), "c1", now.Add(reviews.AnswerWindow+time.Hour)); found {
		t.Fatal("an expired request is still awaiting")
	}
	rv, found, err := st.Awaiting(t.Context(), "c1", now.Add(time.Hour))
	if err != nil || !found {
		t.Fatalf("awaiting: %v %v", found, err)
	}
	if ok, err := st.Answer(t.Context(), rv.ID, 4, "bien", now); err != nil || !ok {
		t.Fatalf("answer: %v %v", ok, err)
	}
	if ok, _ := st.Answer(t.Context(), rv.ID, 1, "otra", now); ok {
		t.Fatal("a second answer replaced the first")
	}
	got, err := st.ByRef(t.Context(), "order:o1")
	if err != nil || got.Rating != 4 || got.Comment != "bien" || got.State != reviews.StateAnswered {
		t.Fatalf("stored review: %+v %v", got, err)
	}
	if _, err := st.Answer(t.Context(), rv.ID, 9, "", now); err == nil {
		t.Fatal("rating 9 accepted")
	}
}
