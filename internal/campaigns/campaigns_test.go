package campaigns_test

import (
	"database/sql"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/campaigns"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var now = time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)

const version = "v1"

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

// contact seeds a contact with a direct conversation last active at "active".
func contact(t *testing.T, db *sql.DB, id, trust string, vip int, consented bool, optedOut bool, active time.Time) {
	t.Helper()
	var consent, ver, opt any
	if consented {
		consent, ver = now.Add(-72*time.Hour).UnixMilli(), version
	}
	if optedOut {
		opt = now.Add(-time.Hour).UnixMilli()
	}
	exec(t, db, "INSERT INTO contacts (id, trust, vip, consent_at, consent_version, opt_out_at, created_at) VALUES (?, ?, ?, ?, ?, ?, 1)", id, trust, vip, consent, ver, opt)
	exec(t, db, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'wabridge', 'main', ?, 'public', ?, 1, ?)`, "conv-"+id, "chat-"+id, id, active.UnixMilli())
}

func ids(r []campaigns.Recipient) []string {
	out := []string{}
	for _, x := range r {
		out = append(out, string(x.Contact))
	}
	return out
}

func tag(t *testing.T, db *sql.DB, id string, tags ...string) {
	t.Helper()
	if err := campaigns.SetTags(t.Context(), db, core.PrincipalID(id), tags); err != nil {
		t.Fatal(err)
	}
}

func TestCampaigns_SelectNeverReturnsOptedOutOrContactsWithoutConsent(t *testing.T) {
	db := open(t)
	contact(t, db, "a-ok", "customer", 0, true, false, now.Add(-time.Hour))
	contact(t, db, "b-optout", "customer", 0, true, true, now.Add(-time.Hour))
	contact(t, db, "c-noconsent", "customer", 0, false, false, now.Add(-time.Hour))
	contact(t, db, "d-staff", "staff", 0, true, false, now.Add(-time.Hour))
	contact(t, db, "e-owner", "owner", 0, true, false, now.Add(-time.Hour))
	exec(t, db, "UPDATE contacts SET consent_version = 'v0' WHERE id = 'c-noconsent'")
	for _, id := range []string{"a-ok", "b-optout", "c-noconsent", "d-staff", "e-owner"} {
		tag(t, db, id, "mayorista")
	}
	got, err := campaigns.Select(t.Context(), db, campaigns.Segment{Tag: "mayorista"}, version, now, 100)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(ids(got), []string{"a-ok"}) {
		t.Fatalf("selected %v, want only the consenting, non-opted-out customer", ids(got))
	}
	// Without a configured notice version nobody may be contacted (fail closed).
	none, err := campaigns.Select(t.Context(), db, campaigns.Segment{Tag: "mayorista"}, "", now, 100)
	if err != nil || len(none) != 0 {
		t.Fatalf("empty consent version selected %v %v", ids(none), err)
	}
	// Opting out later removes the contact from the next selection.
	exec(t, db, "UPDATE contacts SET opt_out_at = ? WHERE id = 'a-ok'", now.UnixMilli())
	got, _ = campaigns.Select(t.Context(), db, campaigns.Segment{Tag: "mayorista"}, version, now, 100)
	if len(got) != 0 {
		t.Fatalf("an opted-out contact was selected: %v", ids(got))
	}
}

func TestCampaigns_SegmentFiltersCombineWithAnd(t *testing.T) {
	db := open(t)
	contact(t, db, "vip-recent", "customer", 1, true, false, now.Add(-24*time.Hour))
	contact(t, db, "vip-old", "customer", 1, true, false, now.Add(-90*24*time.Hour))
	contact(t, db, "plain-recent", "customer", 0, true, false, now.Add(-24*time.Hour))
	contact(t, db, "buyer", "untrusted", 0, true, false, now.Add(-5*24*time.Hour))
	exec(t, db, "INSERT INTO orders (id, conversation_id, contact_id, status, items, currency, created_at, updated_at) VALUES ('o1', 'conv-buyer', 'buyer', 'delivered', '[]', 'COP', 1, 1)")
	exec(t, db, "INSERT INTO orders (id, conversation_id, contact_id, status, items, currency, created_at, updated_at) VALUES ('o2', 'conv-plain-recent', 'plain-recent', 'draft', '[]', 'COP', 1, 1)")
	tag(t, db, "plain-recent", "nuevo")
	yes, no := true, false
	for name, c := range map[string]struct {
		seg  campaigns.Segment
		want []string
	}{
		"vip":              {campaigns.Segment{VIP: &yes}, []string{"vip-old", "vip-recent"}},
		"not vip":          {campaigns.Segment{VIP: &no}, []string{"buyer", "plain-recent"}},
		"vip and recent":   {campaigns.Segment{VIP: &yes, ContactedWithinDays: 30}, []string{"vip-recent"}},
		"recent":           {campaigns.Segment{ContactedWithinDays: 30}, []string{"buyer", "plain-recent", "vip-recent"}},
		"delivered orders": {campaigns.Segment{OrderStatus: "delivered"}, []string{"buyer"}},
		"draft orders":     {campaigns.Segment{OrderStatus: "draft"}, []string{"plain-recent"}},
		"tag":              {campaigns.Segment{Tag: "nuevo"}, []string{"plain-recent"}},
		"tag and vip":      {campaigns.Segment{Tag: "nuevo", VIP: &yes}, []string{}},
	} {
		got, err := campaigns.Select(t.Context(), db, c.seg, version, now, 100)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if !reflect.DeepEqual(ids(got), c.want) {
			t.Errorf("%s: selected %v, want %v", name, ids(got), c.want)
		}
	}
	if got, _ := campaigns.Select(t.Context(), db, campaigns.Segment{ContactedWithinDays: 30}, version, now, 2); len(got) != 2 {
		t.Fatalf("limit ignored: %v", ids(got))
	}
}

func TestCampaigns_SegmentValidation(t *testing.T) {
	yes := true
	for name, s := range map[string]campaigns.Segment{
		"empty":        {},
		"bad status":   {OrderStatus: "refunded"},
		"negative":     {ContactedWithinDays: -1},
		"too many":     {ContactedWithinDays: 99999},
		"bad tag":      {Tag: "Con Espacios"},
		"long tag":     {Tag: strings.Repeat("a", 33)},
		"vip is valid": {},
	} {
		if name == "vip is valid" {
			s = campaigns.Segment{VIP: &yes}
			if err := s.Validate(); err != nil {
				t.Errorf("%s: %v", name, err)
			}
			continue
		}
		if err := s.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	if _, err := campaigns.Select(t.Context(), open(t), campaigns.Segment{}, version, now, 10); err == nil {
		t.Error("Select ran with an empty segment")
	}
}

func TestCampaigns_CreateIsIdempotentAndStatusHasCountsOnly(t *testing.T) {
	db := open(t)
	st := campaigns.New(db)
	to := []campaigns.Recipient{{Contact: "a"}, {Contact: "b"}, {Contact: "c"}}
	camp := campaigns.Campaign{ID: campaigns.NewID("black-friday"), Segment: campaigns.Segment{Tag: "x"}, Text: "Hola"}
	if camp.ID != "cmp_black-friday" {
		t.Fatalf("id %q", camp.ID)
	}
	if created, err := st.Create(t.Context(), camp, to); err != nil || !created {
		t.Fatalf("first create: %v %v", created, err)
	}
	if created, err := st.Create(t.Context(), camp, to[:1]); err != nil || created {
		t.Fatalf("second create with the same key: %v %v", created, err)
	}
	for c, state := range map[core.PrincipalID][2]string{"a": {"queued", ""}, "b": {"skipped", "opted_out"}} {
		if err := st.Mark(t.Context(), camp.ID, c, state[0], state[1]); err != nil {
			t.Fatal(err)
		}
	}
	// A row that already moved does not move again.
	if err := st.Mark(t.Context(), camp.ID, "a", "skipped", "late"); err != nil {
		t.Fatal(err)
	}
	status, err := st.StatusOf(t.Context(), camp.ID)
	if err != nil {
		t.Fatal(err)
	}
	if status.Total != 3 || status.Queued != 1 || status.Skipped != 1 || status.Pending != 1 || status.Reasons["opted_out"] != 1 || status.Status != "sending" {
		t.Fatalf("status: %+v", status)
	}
	pending, _ := st.Pending(t.Context(), camp.ID)
	if !reflect.DeepEqual(pending, []core.PrincipalID{"c"}) {
		t.Fatalf("pending %v", pending)
	}
	if err := st.Finish(t.Context(), camp.ID); err != nil {
		t.Fatal(err)
	}
	if s, _ := st.StatusOf(t.Context(), camp.ID); s.Status != "sending" {
		t.Fatal("finished with a pending recipient")
	}
	_ = st.Mark(t.Context(), camp.ID, "c", "queued", "")
	_ = st.Finish(t.Context(), camp.ID)
	if s, _ := st.StatusOf(t.Context(), camp.ID); s.Status != "done" {
		t.Fatalf("status %q, want done", s.Status)
	}
	if _, err := st.StatusOf(t.Context(), "cmp_other"); err == nil {
		t.Fatal("unknown campaign has a status")
	}
}

func TestCampaigns_TransientFailureRetriesUntilTheCapThenSkips(t *testing.T) {
	db := open(t)
	st := campaigns.New(db)
	if _, err := st.Create(t.Context(), campaigns.Campaign{ID: "cmp_x", Segment: campaigns.Segment{Tag: "t"}, Text: "Hola"},
		[]campaigns.Recipient{{Contact: "a"}, {Contact: "b"}}); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 3; i++ {
		gaveUp, err := st.Fail(t.Context(), "cmp_x", "a", 3)
		if err != nil || gaveUp != (i == 3) {
			t.Fatalf("failure %d: gave up %v %v", i, gaveUp, err)
		}
	}
	s, err := st.StatusOf(t.Context(), "cmp_x")
	if err != nil || s.Skipped != 1 || s.Reasons["send_failed"] != 1 || s.Pending != 1 {
		t.Fatalf("status %+v %v", s, err)
	}
	// A row that already moved is never counted again.
	if gaveUp, err := st.Fail(t.Context(), "cmp_x", "a", 3); err != nil || gaveUp {
		t.Fatalf("fail on a skipped row: %v %v", gaveUp, err)
	}
}
