package scheduler_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/channels/webrelay"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
)

func (f *followUpFixture) seedOrder(t *testing.T, id, contact, conv, status string, updated time.Time) {
	t.Helper()
	if _, err := f.db.Exec(`INSERT INTO orders (id, conversation_id, contact_id, status, items, currency, created_at, updated_at)
		VALUES (?, ?, ?, ?, '[]', 'COP', ?, ?)`, id, conv, contact, status, updated.Add(-time.Hour).UnixMilli(), updated.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) seedAppointment(t *testing.T, id, contact, conv, status string, updated time.Time) {
	t.Helper()
	if _, err := f.db.Exec(`INSERT INTO appointments (id, conversation_id, contact_id, service, starts_at, ends_at, status, created_at, updated_at)
		VALUES (?, ?, ?, 'corte', ?, ?, ?, ?, ?)`, id, conv, contact, updated.UnixMilli()-7200000, updated.UnixMilli()-3600000, status,
		updated.Add(-time.Hour).UnixMilli(), updated.UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) reviewsHandler(t *testing.T, mut func(*scheduler.ReviewsConfig)) scheduler.Handler {
	t.Helper()
	cfg := scheduler.ReviewsConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.Reviews{Enabled: true, DelayHours: 48},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	}
	if mut != nil {
		mut(&cfg)
	}
	h, err := scheduler.ReviewsHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func (f *followUpFixture) runReviews(t *testing.T, h scheduler.Handler) {
	t.Helper()
	if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindReviewRequest}); err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) reviewState(t *testing.T, ref string) (state, reason string) {
	t.Helper()
	if err := f.db.QueryRow("SELECT state, skip_reason FROM reviews WHERE ref = ?", ref).Scan(&state, &reason); err != nil {
		t.Fatal(err)
	}
	return
}

func TestReviews_RequestedOncePerOrderAfterTheDelay(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f.clock.Add(-time.Hour))
	f.seedOrder(t, "ord-old", "c1", "conv-1", "delivered", f.clock.Add(-49*time.Hour))
	f.seedOrder(t, "ord-new", "c1", "conv-1", "delivered", f.clock.Add(-2*time.Hour))
	f.seedOrder(t, "ord-open", "c1", "conv-1", "shipped", f.clock.Add(-60*time.Hour))
	h := f.reviewsHandler(t, nil)
	for range 3 {
		f.runReviews(t, h)
	}
	msgs := f.outboxMessages(t)
	if len(msgs) != 1 || msgs[0].IdempotencyKey != "review:order:ord-old" || msgs[0].Text != config.DefaultReviewText {
		t.Fatalf("outbox after the delay: %+v", msgs)
	}
	if st, _ := f.reviewState(t, "order:ord-old"); st != "requested" {
		t.Fatalf("state %q", st)
	}
	// ord-new waits for its own delay and is then asked exactly once.
	f.clock = f.clock.Add(47 * time.Hour)
	f.seedMessage(t, "m2", "conv-1", "c1", "user", "hola", f.clock.Add(-time.Hour))
	f.runReviews(t, h)
	f.runReviews(t, h)
	if got := len(f.outboxMessages(t)); got != 2 {
		t.Fatalf("%d requests, want one per delivered order (2)", got)
	}
	var n int
	if err := f.db.QueryRow("SELECT COUNT(*) FROM reviews").Scan(&n); err != nil || n != 2 {
		t.Fatalf("review rows %d %v", n, err)
	}
}

func TestReviews_ResendAfterMarkRequestedFailureIsDeduplicatedByOutboxKey(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f.clock.Add(-time.Hour))
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-49*time.Hour))
	h := f.reviewsHandler(t, nil)
	f.runReviews(t, h)
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("%d requests after the first run, want 1", got)
	}
	// MarkRequested failed after the send: the review is still pending.
	if _, err := f.db.Exec("UPDATE reviews SET state = 'pending', requested_at = NULL WHERE ref = 'order:ord-1'"); err != nil {
		t.Fatal(err)
	}
	f.runReviews(t, h)
	msgs := f.outboxMessages(t)
	if len(msgs) != 1 || msgs[0].IdempotencyKey != "review:order:ord-1" {
		t.Fatalf("outbox after the retry: %+v, want one row keyed review:order:ord-1", msgs)
	}
	if st, _ := f.reviewState(t, "order:ord-1"); st != "requested" {
		t.Fatalf("state %q after the retry", st)
	}
}

func TestReviews_AppointmentDoneIsAsked(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f.clock.Add(-time.Hour))
	f.seedAppointment(t, "apt-1", "c1", "conv-1", "done", f.clock.Add(-50*time.Hour))
	f.seedAppointment(t, "apt-2", "c1", "conv-1", "confirmed", f.clock.Add(-50*time.Hour))
	f.runReviews(t, f.reviewsHandler(t, func(c *scheduler.ReviewsConfig) { c.Policy.DelayHours = 24 }))
	msgs := f.outboxMessages(t)
	if len(msgs) != 1 || msgs[0].IdempotencyKey != "review:appointment:apt-1" {
		t.Fatalf("outbox: %+v", msgs)
	}
}

func TestReviews_OptedOutContactIsNeverAskedAndAuditedOnce(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", true)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "baja", f.clock.Add(-time.Hour))
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-72*time.Hour))
	h := f.reviewsHandler(t, nil)
	for range 3 {
		f.runReviews(t, h)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("an opted-out contact got %d review requests", got)
	}
	if st, reason := f.reviewState(t, "order:ord-1"); st != "skipped" || reason != "opted_out" {
		t.Fatalf("state %q reason %q", st, reason)
	}
	if rows := f.stageRows(t, "review_request"); len(rows) != 1 || rows[0].Decision != "deny" || !strings.Contains(rows[0].Reason, "opted_out") {
		t.Fatalf("audit rows: %+v", rows)
	}
}

func TestReviews_ConsentOffDeniesTemplateOutsideWindow(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", cloudapi.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f.clock.Add(-60*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112233", f.clock.Add(-60*time.Hour))
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-50*time.Hour))
	f.seedOrder(t, "ord-2", "c1", "conv-1", "delivered", f.clock.Add(-50*time.Hour))
	denied := func(c *scheduler.ReviewsConfig) {
		c.Policy.Template = "resena_pedido"
		c.CanSendTemplate = func(context.Context, string, string) (bool, error) { return false, nil }
	}
	f.runReviews(t, f.reviewsHandler(t, denied))
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("template sent with consent off: %d", got)
	}
	if st, reason := f.reviewState(t, "order:ord-1"); st != "skipped" || reason != "outside_window_template_unavailable" {
		t.Fatalf("state %q reason %q", st, reason)
	}
	// No CanSendTemplate at all also denies (fail closed), and so does no template.
	f2 := newFollowUpFixture(t)
	f2.seedContact(t, "c1", false)
	f2.seedConversation(t, "conv-1", cloudapi.Kind, "main", "573001112233", "", "public", "c1")
	f2.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f2.clock.Add(-60*time.Hour))
	f2.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f2.clock.Add(-50*time.Hour))
	f2.runReviews(t, f2.reviewsHandler(t, func(c *scheduler.ReviewsConfig) { c.Policy.Template = "resena_pedido" }))
	if got := len(f2.outboxMessages(t)); got != 0 {
		t.Fatalf("template sent without an opt-in check: %d", got)
	}
}

func TestReviews_TemplateGoesOutsideWindowOnlyWhenOptedIn(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", cloudapi.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "gracias", f.clock.Add(-60*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112233", f.clock.Add(-60*time.Hour))
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-50*time.Hour))
	f.runReviews(t, f.reviewsHandler(t, func(c *scheduler.ReviewsConfig) {
		c.Policy.Template = "resena_pedido"
		c.CanSendTemplate = func(context.Context, string, string) (bool, error) { return true, nil }
	}))
	msgs := f.outboxMessages(t)
	if len(msgs) != 1 || msgs[0].Template == nil || msgs[0].Template.Name != "resena_pedido" || msgs[0].Text != "" {
		t.Fatalf("outbox: %+v", msgs)
	}
}

func TestReviews_GroupAndHandoffConversationsAreNotAsked(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "hola", f.clock.Add(-time.Hour))
	if _, err := f.db.Exec("INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('conv-1', 'request', ?)", f.clock.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-72*time.Hour))
	f.seedConversation(t, "conv-g", wabridge.Kind, "main", "12@g.us", "12@g.us", "public", "c1")
	f.seedOrder(t, "ord-2", "c1", "conv-g", "delivered", f.clock.Add(-72*time.Hour))
	f.runReviews(t, f.reviewsHandler(t, nil))
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("%d requests to a handoff or group conversation", got)
	}
}

func TestReviews_DisabledAndOtherTenantSendNothing(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", wabridge.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "hola", f.clock.Add(-time.Hour))
	f.seedOrder(t, "ord-1", "c1", "conv-1", "delivered", f.clock.Add(-72*time.Hour))
	f.runReviews(t, f.reviewsHandler(t, func(c *scheduler.ReviewsConfig) { c.Policy = config.Reviews{} }))
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("disabled reviews sent %d", got)
	}
	// A handler of another tenant database never sees this tenant's orders.
	other := newFollowUpFixture(t)
	other.runReviews(t, other.reviewsHandler(t, nil))
	if got := len(other.outboxMessages(t)); got != 0 {
		t.Fatalf("other tenant sent %d", got)
	}
}

// The 24h service window and templates are Cloud API rules: on the linked-device
// bridge and the web relay a review request goes out as text at any time.
func TestReviews_LinkedDeviceAndWebRelayAskOutsideTheWindowWithoutTemplate(t *testing.T) {
	f := newFollowUpFixture(t)
	for i, ch := range []string{wabridge.Kind, webrelay.Kind, cloudapi.Kind} {
		c, conv := fmt.Sprintf("c%d", i), fmt.Sprintf("conv-%d", i)
		f.seedContact(t, c, false)
		f.seedConversation(t, conv, ch, "main", fmt.Sprintf("57300111220%d", i), "", "public", c)
		f.seedMessage(t, "m"+c, conv, c, "user", "gracias", f.clock.Add(-60*time.Hour))
		f.seedOrder(t, "ord-"+c, c, conv, "delivered", f.clock.Add(-49*time.Hour))
	}
	f.runReviews(t, f.reviewsHandler(t, nil))
	msgs := f.outboxMessages(t)
	got := map[string]string{}
	for _, m := range msgs {
		if m.Template != nil {
			t.Fatalf("template sent without one configured: %+v", m)
		}
		got[m.Channel] = m.Text
	}
	if len(msgs) != 2 || got[wabridge.Kind] != config.DefaultReviewText || got[webrelay.Kind] != config.DefaultReviewText {
		t.Fatalf("outbox: %+v, want text on wa-bridge and webrelay only", msgs)
	}
	if st, reason := f.reviewState(t, "order:ord-c2"); st != "skipped" || reason != "outside_window_no_template" {
		t.Fatalf("cloudapi review %q %q, want outside_window_no_template", st, reason)
	}
}
