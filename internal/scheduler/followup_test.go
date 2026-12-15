package scheduler_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/channels/webrelay"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type followUpFixture struct {
	db     *sql.DB
	tenant core.TenantID
	router *router.DB
	outbox *outbox.DB
	audit  *audit.Log
	clock  time.Time
}

func newFollowUpFixture(t *testing.T) *followUpFixture {
	t.Helper()
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	tenant := core.TenantID("shop-fu")
	rt, err := router.New(db, &router.Config{Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	ob, err := outbox.New(db, tenant)
	if err != nil {
		t.Fatal(err)
	}
	al, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatal(err)
	}
	return &followUpFixture{
		db:     db,
		tenant: tenant,
		router: rt,
		outbox: ob,
		audit:  al,
		clock:  time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC),
	}
}

func (f *followUpFixture) seedContact(t *testing.T, id string, optedOut bool) {
	t.Helper()
	var optOut any
	if optedOut {
		optOut = f.clock.Add(-2 * time.Hour).UnixMilli()
	}
	_, err := f.db.Exec(`INSERT INTO contacts (id, display_name, trust, opt_out_at, created_at)
		VALUES (?, 'Cliente Prueba', 'customer', ?, ?)`, id, optOut, f.clock.Add(-48*time.Hour).UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) seedConversation(t *testing.T, convID, channel, account, chatID, groupID, profileID, principalID string) {
	t.Helper()
	now := f.clock.UnixMilli()
	_, err := f.db.Exec(`INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		convID, channel, account, chatID, groupID, profileID, principalID, now, now)
	if err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) seedMessage(t *testing.T, msgID, convID, contactID, role, text string, at time.Time) {
	t.Helper()
	parts, _ := json.Marshal([]map[string]string{{"type": "text", "text": text}})
	var cid any
	if contactID != "" {
		cid = contactID
	}
	_, err := f.db.Exec(`INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?)`, msgID, convID, cid, role, string(parts), at.UnixMilli())
	if err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) seedCloudAPIWindow(t *testing.T, account, phoneID, chatID string, lastInbound time.Time) {
	t.Helper()
	_, err := f.db.Exec(`INSERT INTO cloudapi_windows (account, phone_number_id, chat_id, last_inbound_at)
		VALUES (?, ?, ?, ?)`, account, phoneID, chatID, lastInbound.Unix())
	if err != nil {
		t.Fatal(err)
	}
}

func (f *followUpFixture) outboxMessages(t *testing.T) []core.OutboundMessage {
	t.Helper()
	rows, err := f.db.Query(`SELECT payload_json FROM outbox ORDER BY id`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []core.OutboundMessage
	for rows.Next() {
		var raw string
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		var m core.OutboundMessage
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

type auditRow struct {
	Stage    string
	Decision string
	Reason   string
}

func (f *followUpFixture) auditRows(t *testing.T) []auditRow {
	t.Helper()
	rows, err := f.db.Query(`SELECT stage, decision, reason FROM audit_log WHERE stage = 'follow_up' ORDER BY id`)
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
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *followUpFixture) runThroughScheduler(t *testing.T, cfg scheduler.FollowUpConfig) {
	t.Helper()
	ctx := context.Background()
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatalf("FollowUpHandler: %v", err)
	}
	sched, err := scheduler.New(scheduler.Config{
		DB:       f.db,
		Tenant:   f.tenant,
		Timezone: "UTC",
		Now:      func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindFollowUp, h)
	prof := core.Profile{ID: "public", TenantID: f.tenant, Kind: core.ProfilePublic}
	sysID, err := core.NewIdentity(f.tenant, prof, "system", core.TrustUntrusted, core.OriginAdmin, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if err := sched.Ensure(ctx, sysID, scheduler.KindFollowUp, "*/15 * * * *"); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	f.clock = f.clock.Add(16 * time.Minute)
	ran, err := sched.RunDue(ctx)
	if err != nil {
		t.Fatalf("RunDue: %v", err)
	}
	if ran != 1 {
		t.Fatalf("ran = %d, want 1", ran)
	}
}

func TestFollowUp_SendsOnceInsideWindow(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-1", cloudapi.Kind, "main", "573001112233", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "Hola, precio?", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-1", "", "assistant", "Vale $50.000 COP", f.clock.Add(-20*time.Hour-30*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112233", f.clock.Add(-21*time.Hour))

	cfg := scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	}
	f.runThroughScheduler(t, cfg)

	msgs := f.outboxMessages(t)
	if len(msgs) != 1 {
		t.Fatalf("got %d outbox messages, want 1", len(msgs))
	}
	if msgs[0].Text != "¿Le podemos ayudar con algo más? Quedamos atentos." {
		t.Fatalf("unexpected follow-up text: %q", msgs[0].Text)
	}
	if msgs[0].Template != nil {
		t.Fatalf("expected free-form text inside 24h window, got template %+v", msgs[0].Template)
	}

	// Second run must be idempotent and not send a second follow-up.
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("expected idempotent single send, got %d", got)
	}

	// Audit must record sent and skipped without leaking message text.
	aud := f.auditRows(t)
	if len(aud) < 2 {
		t.Fatalf("expected at least 2 audit rows, got %+v", aud)
	}
	if aud[0].Decision != "allow" {
		t.Fatalf("first audit decision = %q, want allow", aud[0].Decision)
	}
	for _, r := range aud {
		if strings.Contains(r.Reason, "Quedamos atentos") || strings.Contains(r.Reason, "50.000") {
			t.Fatalf("audit reason leaked message text: %q", r.Reason)
		}
	}
}

func TestFollowUp_RespectsMax(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedConversation(t, "conv-max", wabridge.Kind, "main", "573001112244", "", "public", "c1")
	f.seedMessage(t, "m1", "conv-max", "c1", "user", "Info por favor", f.clock.Add(-6*time.Hour))
	f.seedMessage(t, "m2", "conv-max", "", "assistant", "Claro, aquí tienes", f.clock.Add(-5*time.Hour))

	cfg := scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              2 * time.Hour,
			MaxPerConversation: 2,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	}
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	id := core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}
	job := scheduler.Job{Kind: scheduler.KindFollowUp}

	// 1st follow-up sends.
	if err := h(context.Background(), id, job); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("after 1st run: got %d, want 1", got)
	}

	// Running immediately again must respect cooldown (not send 2nd yet).
	f.clock = f.clock.Add(30 * time.Minute)
	if err := h(context.Background(), id, job); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("during cooldown: got %d, want 1", got)
	}

	// After another 2h (still inside 24h window), 2nd follow-up sends.
	f.clock = f.clock.Add(2 * time.Hour)
	if err := h(context.Background(), id, job); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 2 {
		t.Fatalf("after 2nd interval: got %d, want 2", got)
	}

	// After another 2h, max=2 is reached; no 3rd follow-up.
	f.clock = f.clock.Add(3 * time.Hour)
	if err := h(context.Background(), id, job); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 2 {
		t.Fatalf("after max reached: got %d, want 2", got)
	}
	aud := f.auditRows(t)
	last := aud[len(aud)-1]
	if last.Decision != "deny" || !strings.Contains(last.Reason, "max_reached") {
		t.Fatalf("expected max_reached deny audit, got %+v", last)
	}
}

func TestFollowUp_SkipsOptedOut(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-optout", true)
	f.seedConversation(t, "conv-optout", cloudapi.Kind, "main", "573001112255", "", "public", "c-optout")
	f.seedMessage(t, "m1", "conv-optout", "c-optout", "user", "Hola", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-optout", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-10*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112255", f.clock.Add(-21*time.Hour))

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("opted-out contact received %d follow-ups, want 0", got)
	}
	aud := f.auditRows(t)
	if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "opted_out") {
		t.Fatalf("expected opted_out deny audit, got %+v", aud)
	}
}

func TestFollowUp_SkipsHandoff(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-ho", false)
	f.seedConversation(t, "conv-ho", cloudapi.Kind, "main", "573001112266", "", "public", "c-ho")
	f.seedMessage(t, "m1", "conv-ho", "c-ho", "user", "Quiero hablar con un humano", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-ho", "", "assistant", "Te comunico con un asesor", f.clock.Add(-20*time.Hour-10*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112266", f.clock.Add(-21*time.Hour))
	if _, err := f.db.Exec(`INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('conv-ho', 'request', ?)`, f.clock.Add(-20*time.Hour).UnixMilli()); err != nil {
		t.Fatal(err)
	}

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("handoff conversation received %d follow-ups, want 0", got)
	}
	aud := f.auditRows(t)
	if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "handoff") {
		t.Fatalf("expected handoff deny audit, got %+v", aud)
	}
}

func TestFollowUp_SkipsGroups(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-grp", false)
	f.seedConversation(t, "conv-grp", wabridge.Kind, "main", "120363000000@g.us", "120363000000@g.us", "public", "c-grp")
	f.seedMessage(t, "m1", "conv-grp", "c-grp", "user", "Hola grupo", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-grp", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-10*time.Minute))

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("group conversation received %d follow-ups, want 0", got)
	}
	aud := f.auditRows(t)
	if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "group") {
		t.Fatalf("expected group deny audit, got %+v", aud)
	}
}

func TestFollowUp_SkipsUntrustedChannel(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-unk", false)
	f.seedConversation(t, "conv-unk", "unknown_chan", "main", "chat-1", "", "public", "c-unk")
	f.seedMessage(t, "m1", "conv-unk", "c-unk", "user", "Hola", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-unk", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-10*time.Minute))

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("untrusted channel received %d follow-ups, want 0", got)
	}
	aud := f.auditRows(t)
	if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "untrusted_channel") {
		t.Fatalf("expected untrusted_channel deny audit, got %+v", aud)
	}
}

func TestFollowUp_OutsideWindowUsesTemplateOrSkips(t *testing.T) {
	t.Run("cloudapi_with_template_sends_template", func(t *testing.T) {
		f := newFollowUpFixture(t)
		f.seedContact(t, "c-tpl", false)
		f.seedConversation(t, "conv-tpl", cloudapi.Kind, "main", "573001112277", "", "public", "c-tpl")
		f.seedMessage(t, "m1", "conv-tpl", "c-tpl", "user", "Hola", f.clock.Add(-26*time.Hour))
		f.seedMessage(t, "m2", "conv-tpl", "", "assistant", "Aquí tienes", f.clock.Add(-25*time.Hour))
		f.seedCloudAPIWindow(t, "main", "pn1", "573001112277", f.clock.Add(-26*time.Hour))

		h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
			DB:     f.db,
			Tenant: f.tenant,
			Policy: config.FollowUp{
				Enabled:            true,
				After:              20 * time.Hour,
				MaxPerConversation: 1,
				Template:           "seguimiento_24h",
				TemplateLanguage:   "es_CO",
			},
			Router: f.router,
			Outbox: f.outbox,
			Audit:  f.audit,
			CanSendTemplate: func(context.Context, string, string) (bool, error) {
				return true, nil
			},
			Now: func() time.Time { return f.clock },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
			t.Fatal(err)
		}
		msgs := f.outboxMessages(t)
		if len(msgs) != 1 {
			t.Fatalf("got %d outbox messages, want 1", len(msgs))
		}
		if msgs[0].Text != "" {
			t.Fatalf("template message must have empty Text, got %q", msgs[0].Text)
		}
		if msgs[0].Template == nil || msgs[0].Template.Name != "seguimiento_24h" || msgs[0].Template.Language != "es_CO" {
			t.Fatalf("unexpected template: %+v", msgs[0].Template)
		}
	})

	t.Run("cloudapi_without_template_skips", func(t *testing.T) {
		f := newFollowUpFixture(t)
		f.seedContact(t, "c-notpl", false)
		f.seedConversation(t, "conv-notpl", cloudapi.Kind, "main", "573001112288", "", "public", "c-notpl")
		f.seedMessage(t, "m1", "conv-notpl", "c-notpl", "user", "Hola", f.clock.Add(-26*time.Hour))
		f.seedMessage(t, "m2", "conv-notpl", "", "assistant", "Aquí tienes", f.clock.Add(-25*time.Hour))
		f.seedCloudAPIWindow(t, "main", "pn1", "573001112288", f.clock.Add(-26*time.Hour))

		h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
			DB:     f.db,
			Tenant: f.tenant,
			Policy: config.FollowUp{
				Enabled:            true,
				After:              20 * time.Hour,
				MaxPerConversation: 1,
			},
			Router: f.router,
			Outbox: f.outbox,
			Audit:  f.audit,
			Now:    func() time.Time { return f.clock },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
			t.Fatal(err)
		}
		if got := len(f.outboxMessages(t)); got != 0 {
			t.Fatalf("expected 0 messages without template outside 24h, got %d", got)
		}
		aud := f.auditRows(t)
		if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "outside_window") {
			t.Fatalf("expected outside_window deny audit, got %+v", aud)
		}
	})

	t.Run("cloudapi_template_unavailable_skips", func(t *testing.T) {
		f := newFollowUpFixture(t)
		f.seedContact(t, "c-nooptin", false)
		f.seedConversation(t, "conv-nooptin", cloudapi.Kind, "main", "573001112299", "", "public", "c-nooptin")
		f.seedMessage(t, "m1", "conv-nooptin", "c-nooptin", "user", "Hola", f.clock.Add(-26*time.Hour))
		f.seedMessage(t, "m2", "conv-nooptin", "", "assistant", "Aquí tienes", f.clock.Add(-25*time.Hour))
		f.seedCloudAPIWindow(t, "main", "pn1", "573001112299", f.clock.Add(-26*time.Hour))

		h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
			DB:     f.db,
			Tenant: f.tenant,
			Policy: config.FollowUp{
				Enabled:            true,
				After:              20 * time.Hour,
				MaxPerConversation: 1,
				Template:           "seguimiento_24h",
			},
			Router: f.router,
			Outbox: f.outbox,
			Audit:  f.audit,
			CanSendTemplate: func(context.Context, string, string) (bool, error) {
				return false, nil
			},
			Now: func() time.Time { return f.clock },
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
			t.Fatal(err)
		}
		if got := len(f.outboxMessages(t)); got != 0 {
			t.Fatalf("expected 0 messages when template unavailable, got %d", got)
		}
		aud := f.auditRows(t)
		if len(aud) != 1 || aud[0].Decision != "deny" || !strings.Contains(aud[0].Reason, "outside_window") {
			t.Fatalf("expected outside_window deny audit, got %+v", aud)
		}
	})
}

// The 24h service window is a Cloud API rule: linked-device and web relay
// follow-ups go out as plain text whenever they are due.
func TestFollowUp_LinkedDeviceAndWebRelaySendOutsideTheWindowWithoutTemplate(t *testing.T) {
	for _, ch := range []string{wabridge.Kind, webrelay.Kind} {
		t.Run(ch, func(t *testing.T) {
			f := newFollowUpFixture(t)
			f.seedContact(t, "c-out", false)
			f.seedConversation(t, "conv-out", ch, "main", "573001112266", "", "public", "c-out")
			f.seedMessage(t, "m1", "conv-out", "c-out", "user", "Hola", f.clock.Add(-50*time.Hour))
			f.seedMessage(t, "m2", "conv-out", "", "assistant", "Aquí tienes", f.clock.Add(-49*time.Hour))
			h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
				DB:     f.db,
				Tenant: f.tenant,
				Policy: config.FollowUp{Enabled: true, After: 20 * time.Hour, MaxPerConversation: 1},
				Router: f.router,
				Outbox: f.outbox,
				Audit:  f.audit,
				Now:    func() time.Time { return f.clock },
			})
			if err != nil {
				t.Fatal(err)
			}
			if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
				t.Fatal(err)
			}
			msgs := f.outboxMessages(t)
			if len(msgs) != 1 || msgs[0].Text == "" || msgs[0].Template != nil {
				t.Fatalf("want one plain-text follow-up, got %+v", msgs)
			}
		})
	}
}

func TestFollowUp_DisabledByDefault(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-dis", false)
	f.seedConversation(t, "conv-dis", cloudapi.Kind, "main", "573001112200", "", "public", "c-dis")
	f.seedMessage(t, "m1", "conv-dis", "c-dis", "user", "Hola", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-dis", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-10*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112200", f.clock.Add(-21*time.Hour))

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{}, // zero value: disabled
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 0 {
		t.Fatalf("disabled follow-up sent %d messages, want 0", got)
	}
}

func TestFollowUp_InvalidConfigFailsClosed(t *testing.T) {
	f := newFollowUpFixture(t)
	_, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              30 * time.Minute, // below 1h minimum
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	})
	if err == nil {
		t.Fatal("expected error for invalid follow-up policy")
	}
}

type singleTenantStore struct {
	db *sql.DB
}

func (s singleTenantStore) Engine() *sql.DB { return nil }
func (s singleTenantStore) Tenant(_ context.Context, _ core.TenantID) (*sql.DB, func(), error) {
	return s.db, func() {}, nil
}
func (s singleTenantStore) SyncTenant(_ context.Context, _ core.Tenant) error { return nil }
func (s singleTenantStore) Close() error                                      { return nil }

type staticPlanCatalog struct {
	spec ext.PlanSpec
}

func (c staticPlanCatalog) Get(name string) (ext.PlanSpec, bool) {
	if name == c.spec.Name {
		return c.spec, true
	}
	return ext.PlanSpec{}, false
}
func (c staticPlanCatalog) All() []ext.PlanSpec { return []ext.PlanSpec{c.spec} }

func TestFollowUp_RespectsPlanQuota(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-q1", false)
	f.seedContact(t, "c-q2", false)
	f.seedConversation(t, "conv-q1", cloudapi.Kind, "main", "573001112301", "", "public", "c-q1")
	f.seedMessage(t, "m1", "conv-q1", "c-q1", "user", "Hola", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m2", "conv-q1", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-10*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112301", f.clock.Add(-21*time.Hour))

	f.seedConversation(t, "conv-q2", cloudapi.Kind, "main", "573001112302", "", "public", "c-q2")
	f.seedMessage(t, "m3", "conv-q2", "c-q2", "user", "Hola", f.clock.Add(-21*time.Hour))
	f.seedMessage(t, "m4", "conv-q2", "", "assistant", "Hola!", f.clock.Add(-20*time.Hour-5*time.Minute))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112302", f.clock.Add(-21*time.Hour))

	enf, err := plan.New(
		singleTenantStore{db: f.db},
		staticPlanCatalog{spec: ext.PlanSpec{Name: "tiny", DailyAIRequests: 1}},
		core.Tenant{ID: f.tenant, Timezone: "UTC", Plan: "tiny"},
		plan.Config{Development: true},
	)
	if err != nil {
		t.Fatal(err)
	}

	h, err := scheduler.FollowUpHandler(scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{
			Enabled:            true,
			After:              20 * time.Hour,
			MaxPerConversation: 1,
		},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Plan:   enf,
		Now:    func() time.Time { return f.clock },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}, scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if got := len(f.outboxMessages(t)); got != 1 {
		t.Fatalf("expected 1 follow-up within daily quota of 1, got %d", got)
	}
	aud := f.auditRows(t)
	if len(aud) != 2 || aud[0].Decision != "allow" || aud[1].Decision != "deny" || !strings.Contains(aud[1].Reason, "plan_limit") {
		t.Fatalf("expected [allow, deny(plan_limit)], got %+v", aud)
	}
}

func (f *followUpFixture) seedInWindowConv(t *testing.T, n int, channel string) {
	t.Helper()
	id := "c-" + string(rune('a'+n))
	conv := "conv-" + string(rune('a'+n))
	f.seedContact(t, id, false)
	f.seedConversation(t, conv, channel, "main", "57300111"+string(rune('0'+n))+"000", "", "public", id)
	f.seedMessage(t, "u-"+conv, conv, id, "user", "Hola", f.clock.Add(-3*time.Hour))
	f.seedMessage(t, "a-"+conv, conv, "", "assistant", "Hola!", f.clock.Add(-2*time.Hour-time.Minute))
}

func baseFollowUpCfg(f *followUpFixture) scheduler.FollowUpConfig {
	return scheduler.FollowUpConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Policy: config.FollowUp{Enabled: true, After: 2 * time.Hour, MaxPerConversation: 1},
		Router: f.router,
		Outbox: f.outbox,
		Audit:  f.audit,
		Now:    func() time.Time { return f.clock },
	}
}

var followUpIdentity = func(f *followUpFixture) core.Identity {
	return core.Identity{Tenant: f.tenant, Profile: "public", Principal: "system", Origin: core.OriginJob}
}

func TestFollowUp_OneFailingCandidateDoesNotAbortBatch(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedInWindowConv(t, 1, wabridge.Kind)
	f.seedInWindowConv(t, 2, wabridge.Kind)
	cfg := baseFollowUpCfg(f)
	calls := 0
	cfg.Send = func(ctx context.Context, _ core.Identity, msg core.OutboundMessage) error {
		calls++
		if calls == 1 {
			return errors.New("boom")
		}
		return f.outbox.Enqueue(ctx, msg)
	}
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), followUpIdentity(f), scheduler.Job{Kind: scheduler.KindFollowUp}); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want joined error with the failure, got %v", err)
	}
	if calls != 2 || len(f.outboxMessages(t)) != 1 {
		t.Fatalf("batch aborted: calls=%d outbox=%d", calls, len(f.outboxMessages(t)))
	}
}

func TestFollowUp_RetryAfterSaveFailureChargesAndEnqueuesOnce(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedInWindowConv(t, 1, wabridge.Kind)
	enf, err := plan.New(singleTenantStore{db: f.db},
		staticPlanCatalog{spec: ext.PlanSpec{Name: "tiny", DailyAIRequests: 5}},
		core.Tenant{ID: f.tenant, Timezone: "UTC", Plan: "tiny"}, plan.Config{Development: true})
	if err != nil {
		t.Fatal(err)
	}
	cfg := baseFollowUpCfg(f)
	cfg.Plan = enf
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	// Only the final state save (count 1) fails; the intent save (count 0) passes.
	if _, err := f.db.Exec(`CREATE TRIGGER fail_final BEFORE UPDATE ON agent_state
		WHEN NEW.value LIKE '%"count":1%' BEGIN SELECT RAISE(ABORT, 'save failed'); END`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`CREATE TRIGGER fail_final_ins BEFORE INSERT ON agent_state
		WHEN NEW.value LIKE '%"count":1%' BEGIN SELECT RAISE(ABORT, 'save failed'); END`); err != nil {
		t.Fatal(err)
	}
	job := scheduler.Job{Kind: scheduler.KindFollowUp}
	if err := h(context.Background(), followUpIdentity(f), job); err == nil {
		t.Fatal("first run must fail on the state save")
	}
	if _, err := f.db.Exec(`DROP TRIGGER fail_final`); err != nil {
		t.Fatal(err)
	}
	if _, err := f.db.Exec(`DROP TRIGGER fail_final_ins`); err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), followUpIdentity(f), job); err != nil {
		t.Fatalf("retry: %v", err)
	}
	var used int
	if err := f.db.QueryRow(`SELECT COALESCE(SUM(count), 0) FROM plan_counters WHERE kind = 'ai_requests'`).Scan(&used); err != nil {
		t.Fatal(err)
	}
	if used != 1 || len(f.outboxMessages(t)) != 1 {
		t.Fatalf("quota used=%d outbox=%d, want 1 and 1", used, len(f.outboxMessages(t)))
	}
}

func TestFollowUp_SkipIsAuditedOncePerLastMessage(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedInWindowConv(t, 1, wabridge.Kind)
	cfg := baseFollowUpCfg(f)
	cfg.TrustedChannels = map[string]bool{}
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if err := h(context.Background(), followUpIdentity(f), scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
			t.Fatal(err)
		}
	}
	if rows := f.auditRows(t); len(rows) != 1 || !strings.Contains(rows[0].Reason, "untrusted_channel") {
		t.Fatalf("want one skip row, got %+v", rows)
	}
}

func TestFollowUp_TemplateOptInErrorRetriesInsteadOfSkipping(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-e", false)
	f.seedConversation(t, "conv-e", cloudapi.Kind, "main", "573001112266", "", "public", "c-e")
	f.seedMessage(t, "m1", "conv-e", "c-e", "user", "Hola", f.clock.Add(-26*time.Hour))
	f.seedMessage(t, "m2", "conv-e", "", "assistant", "Aquí", f.clock.Add(-25*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112266", f.clock.Add(-26*time.Hour))
	cfg := baseFollowUpCfg(f)
	cfg.Policy.After = 20 * time.Hour
	cfg.Policy.Template = "seguimiento_24h"
	cfg.CanSendTemplate = func(context.Context, string, string) (bool, error) { return false, errors.New("db down") }
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), followUpIdentity(f), scheduler.Job{Kind: scheduler.KindFollowUp}); err == nil || !strings.Contains(err.Error(), "db down") {
		t.Fatalf("want the opt-in error, got %v", err)
	}
	if rows := f.auditRows(t); len(rows) != 0 {
		t.Fatalf("an opt-in error must not be audited as a skip: %+v", rows)
	}
}

func TestFollowUp_TemplateDeniedWhenConsentDisabled(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-n", false)
	f.seedConversation(t, "conv-n", cloudapi.Kind, "main", "573001112255", "", "public", "c-n")
	f.seedMessage(t, "m1", "conv-n", "c-n", "user", "Hola", f.clock.Add(-26*time.Hour))
	f.seedMessage(t, "m2", "conv-n", "", "assistant", "Aquí", f.clock.Add(-25*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112255", f.clock.Add(-26*time.Hour))
	// Consent disabled: the runtime wires an empty version.
	optIn := assemble.ConsentOptIn{Tenant: f.tenant, Version: ""}
	for name, can := range map[string]func(context.Context, string, string) (bool, error){
		"consent_disabled": func(ctx context.Context, a, c string) (bool, error) {
			return optIn.TemplateOptIn(ctx, f.db, cloudapi.OptInQuery{Tenant: f.tenant, Account: a, ChatID: c})
		},
		"nil_checker": nil,
	} {
		cfg := baseFollowUpCfg(f)
		cfg.Policy.After = 20 * time.Hour
		cfg.Policy.Template = "seguimiento_24h"
		cfg.CanSendTemplate = can
		h, err := scheduler.FollowUpHandler(cfg)
		if err != nil {
			t.Fatal(err)
		}
		if err := h(context.Background(), followUpIdentity(f), scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(f.outboxMessages(t)) != 0 {
			t.Fatalf("%s: template sent without consent", name)
		}
	}
	rows := f.auditRows(t)
	if len(rows) != 1 || !strings.Contains(rows[0].Reason, "template_unavailable") {
		t.Fatalf("want one template_unavailable skip, got %+v", rows)
	}
}

func TestFollowUp_NewerMessageBeforeEnqueueSkips(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c-r", false)
	f.seedConversation(t, "conv-r", cloudapi.Kind, "main", "573001112244", "", "public", "c-r")
	f.seedMessage(t, "m1", "conv-r", "c-r", "user", "Hola", f.clock.Add(-26*time.Hour))
	f.seedMessage(t, "m2", "conv-r", "", "assistant", "Aquí", f.clock.Add(-25*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112244", f.clock.Add(-26*time.Hour))
	cfg := baseFollowUpCfg(f)
	cfg.Policy.After = 20 * time.Hour
	cfg.Policy.Template = "seguimiento_24h"
	cfg.CanSendTemplate = func(context.Context, string, string) (bool, error) {
		// The customer writes after the candidates were read.
		f.seedMessage(t, "m3", "conv-r", "c-r", "user", "Ya decidí", f.clock.Add(-time.Minute))
		return true, nil
	}
	h, err := scheduler.FollowUpHandler(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := h(context.Background(), followUpIdentity(f), scheduler.Job{Kind: scheduler.KindFollowUp}); err != nil {
		t.Fatal(err)
	}
	if len(f.outboxMessages(t)) != 0 {
		t.Fatal("follow-up sent after a newer message")
	}
	if rows := f.auditRows(t); len(rows) != 1 || !strings.Contains(rows[0].Reason, "newer_inbound") {
		t.Fatalf("want newer_inbound skip, got %+v", rows)
	}
}

func TestFollowUp_PermanentFailureHandlerParksJob(t *testing.T) {
	h := scheduler.PermanentFailureHandler(errors.New("bad policy"))
	if err := h(context.Background(), core.Identity{}, scheduler.Job{}); !errors.Is(err, scheduler.ErrPermanent) {
		t.Fatalf("want ErrPermanent, got %v", err)
	}
}
