package scheduler_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func (f *followUpFixture) stageRows(t *testing.T, stage string) []auditRow {
	t.Helper()
	rows, err := f.db.Query(`SELECT stage, decision, reason FROM audit_log WHERE stage = ? ORDER BY id`, stage)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []auditRow
	for rows.Next() {
		var r auditRow
		if err := rows.Scan(&r.Stage, &r.Decision, &r.Reason); err != nil {
			t.Fatal(err)
		}
		out = append(out, r)
	}
	return out
}

func (f *followUpFixture) makeOwner(t *testing.T, id string) {
	t.Helper()
	if _, err := f.db.Exec("UPDATE contacts SET trust = 'owner' WHERE id = ?", id); err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) briefing(t *testing.T) scheduler.Handler {
	t.Helper()
	h, err := scheduler.BriefingHandler(scheduler.BriefingConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.Briefing{Enabled: true, Time: "08:00"},
		Summarize: func(ctx context.Context, now time.Time) (string, error) {
			return builtin.OwnerBriefing(ctx, f.db, now)
		},
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

var jobID = core.Identity{Tenant: "shop-fu", Profile: "owner", Principal: "system", Origin: core.OriginJob}

func TestBriefing_SendsOwnerSummaryOncePerDayWithoutCustomerText(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "owner-1", false)
	f.makeOwner(t, "owner-1")
	f.seedContact(t, "cust-1", false)
	f.seedConversation(t, "conv-owner", wabridge.Kind, "main", "573000000001", "", "owner", "owner-1")
	f.seedConversation(t, "conv-cust", wabridge.Kind, "main", "573000000002", "", "public", "cust-1")
	f.seedMessage(t, "m1", "conv-cust", "cust-1", "user", "SECRETO-CLIENTE-TEXTO quiero hablar con alguien", f.clock.Add(-2*time.Hour))
	if _, err := f.db.Exec("INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('conv-cust', 'request', ?)", f.clock.Add(-time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}
	h := f.briefing(t)
	for range 3 {
		if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindBriefing}); err != nil {
			t.Fatal(err)
		}
	}
	msgs := f.outboxMessages(t)
	if len(msgs) != 1 {
		t.Fatalf("got %d messages, want exactly one a day", len(msgs))
	}
	m := msgs[0]
	if m.ChatID != "573000000001" || m.Channel != wabridge.Kind {
		t.Fatalf("briefing went to %s/%s, want the owner's direct chat", m.Channel, m.ChatID)
	}
	if !strings.Contains(m.Text, "conv-cust") || !strings.Contains(m.Text, "conversaciones con un asesor 1") {
		t.Fatalf("briefing lacks the open handoff id and count: %q", m.Text)
	}
	if strings.Contains(m.Text, "SECRETO") || strings.Contains(m.Text, "Cliente Prueba") || strings.Contains(m.Text, "573000000002") {
		t.Fatalf("briefing leaks customer text, name or phone: %q", m.Text)
	}
	// The next local day sends again.
	f.clock = f.clock.Add(24 * time.Hour)
	if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindBriefing}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 2 {
		t.Fatalf("after a day: %d messages, want 2", got)
	}
}

func TestBriefing_NoOwnerChatIsAuditedOnceAndNeverGoesToCustomers(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "cust-1", false)
	f.seedConversation(t, "conv-cust", wabridge.Kind, "main", "573000000002", "", "public", "cust-1")
	// An owner who only wrote in a group has no direct chat either.
	f.seedContact(t, "owner-1", false)
	f.makeOwner(t, "owner-1")
	f.seedConversation(t, "conv-grp", wabridge.Kind, "main", "120363@g.us", "120363@g.us", "owner", "owner-1")
	h := f.briefing(t)
	for range 3 {
		if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindBriefing}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("%d messages sent without an owner direct chat", got)
	}
	rows := f.stageRows(t, "briefing")
	if len(rows) != 1 || rows[0].Decision != "deny" || !strings.Contains(rows[0].Reason, "no_owner_chat") {
		t.Fatalf("audit rows: %+v, want one no_owner_chat skip", rows)
	}
}

func TestBriefing_DisabledSendsNothing(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "owner-1", false)
	f.makeOwner(t, "owner-1")
	f.seedConversation(t, "conv-owner", wabridge.Kind, "main", "573000000001", "", "owner", "owner-1")
	h, err := scheduler.BriefingHandler(scheduler.BriefingConfig{
		DB: f.db, Tenant: f.tenant, Policy: config.Briefing{},
		Summarize: func(context.Context, time.Time) (string, error) { return "x", nil },
		Outbox:    f.outbox, Audit: f.audit, Now: func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindBriefing}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("disabled briefing sent %d messages", got)
	}
}

func TestBriefing_CloudAPIOutsideWindowIsSkippedOnce(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "owner-1", false)
	f.makeOwner(t, "owner-1")
	f.seedConversation(t, "conv-owner", cloudapi.Kind, "main", "573000000001", "", "owner", "owner-1")
	f.seedMessage(t, "m1", "conv-owner", "owner-1", "user", "hola", f.clock.Add(-30*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573000000001", f.clock.Add(-30*time.Hour))
	h := f.briefing(t)
	for range 2 {
		if err := h(context.Background(), jobID, scheduler.Job{Kind: scheduler.KindBriefing}); err != nil {
			t.Fatal(err)
		}
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("%d free-form messages sent outside the 24h window", got)
	}
	if rows := f.stageRows(t, "briefing"); len(rows) != 1 || !strings.Contains(rows[0].Reason, "outside_window") {
		t.Fatalf("audit rows: %+v", rows)
	}
}

func TestBriefing_EnsureNamedRunsAtConfiguredLocalTime(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "owner-1", false)
	f.makeOwner(t, "owner-1")
	f.seedConversation(t, "conv-owner", wabridge.Kind, "main", "573000000001", "", "owner", "owner-1")
	sched, err := scheduler.New(scheduler.Config{DB: f.db, Tenant: f.tenant, Timezone: "UTC", Now: func() time.Time { return f.clock }})
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindBriefing, f.briefing(t))
	prof := core.Profile{ID: "public", TenantID: f.tenant, Kind: core.ProfilePublic}
	sys, err := core.NewIdentity(f.tenant, prof, "system", core.TrustUntrusted, core.OriginAdmin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	// 12:00 UTC is 07:00 in Bogota: the 08:00 briefing is still an hour away.
	if err := sched.EnsureNamed(t.Context(), sys, scheduler.KindBriefing, "daily", "0 8 * * *", "America/Bogota", []byte("{}")); err != nil {
		t.Fatal(err)
	}
	f.clock = f.clock.Add(30 * time.Minute)
	if n, err := sched.RunDue(t.Context()); err != nil || n != 0 {
		t.Fatalf("ran %d jobs before 08:00 local: %v", n, err)
	}
	f.clock = f.clock.Add(time.Hour)
	if n, err := sched.RunDue(t.Context()); err != nil || n != 1 {
		t.Fatalf("ran %d jobs after 08:00 local: %v", n, err)
	}
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("%d briefings, want 1", got)
	}
}
