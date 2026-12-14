package scheduler_test

import (
	"context"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestCampaigns_OutreachDeniesTemplatesWithoutOptInAndNeverMessagesOptedOut(t *testing.T) {
	f := newFollowUpFixture(t)
	f.seedContact(t, "c1", false)
	f.seedContact(t, "c-out", true)
	f.seedConversation(t, "conv-1", cloudapi.Kind, "main", "573001112233", "", "public", "c1")
	f.seedConversation(t, "conv-out", cloudapi.Kind, "main", "573001112244", "", "public", "c-out")
	f.seedMessage(t, "m1", "conv-1", "c1", "user", "hola", f.clock.Add(-60*time.Hour))
	f.seedCloudAPIWindow(t, "main", "pn1", "573001112233", f.clock.Add(-60*time.Hour))
	tpl := &core.Template{Name: "promo_navidad", Language: "es_CO"}
	allow := func(context.Context, string, string) (bool, error) { return true, nil }
	deny := func(context.Context, string, string) (bool, error) { return false, nil }
	compose := func(o scheduler.Outreach, conv, principal string, tpl *core.Template) (core.OutboundMessage, string) {
		t.Helper()
		tg, err := o.Target(t.Context(), conv, principal)
		if err != nil {
			t.Fatal(err)
		}
		m, reason, err := o.Compose(t.Context(), tg, f.clock, "campaign:x:"+principal, "Hola", tpl)
		if err != nil {
			t.Fatal(err)
		}
		return m, reason
	}
	base := scheduler.Outreach{DB: f.db, Router: f.router}

	// Outside the 24h window a template needs the opt-in check to say yes.
	for name, o := range map[string]scheduler.Outreach{
		"no check":  base,
		"check off": {DB: f.db, Router: f.router, CanSendTemplate: deny},
	} {
		if _, reason := compose(o, "conv-1", "c1", tpl); reason != "outside_window_template_unavailable" {
			t.Errorf("%s: reason %q, want template denied", name, reason)
		}
	}
	allowed := scheduler.Outreach{DB: f.db, Router: f.router, CanSendTemplate: allow}
	if m, reason := compose(allowed, "conv-1", "c1", tpl); reason != "" || m.Template == nil || m.Text != "" {
		t.Fatalf("opted-in template: %+v %q", m, reason)
	}
	if _, reason := compose(allowed, "conv-1", "c1", nil); reason != "outside_window_no_template" {
		t.Errorf("no template configured: %q", reason)
	}
	// An opted-out contact is never messaged, whatever the opt-in check says.
	if _, reason := compose(allowed, "conv-out", "c-out", tpl); reason != "opted_out" {
		t.Errorf("opted-out contact: %q", reason)
	}
	// A required privacy notice version must have been accepted.
	strict := scheduler.Outreach{DB: f.db, Router: f.router, CanSendTemplate: allow, ConsentVersion: "v1"}
	if _, reason := compose(strict, "conv-1", "c1", tpl); reason != "no_consent" {
		t.Errorf("no consent: %q", reason)
	}
	if _, err := f.db.Exec("UPDATE contacts SET consent_at = ?, consent_version = 'v1' WHERE id = 'c1'", f.clock.UnixMilli()); err != nil {
		t.Fatal(err)
	}
	if _, reason := compose(strict, "conv-1", "c1", tpl); reason != "" {
		t.Errorf("consenting contact: %q", reason)
	}
	// Inside the window free text goes out as text.
	f.seedMessage(t, "m2", "conv-1", "c1", "user", "otra vez", f.clock.Add(-time.Hour))
	if _, err := f.db.Exec("UPDATE cloudapi_windows SET last_inbound_at = ?", f.clock.Add(-time.Hour).Unix()); err != nil {
		t.Fatal(err)
	}
	if m, reason := compose(base, "conv-1", "c1", nil); reason != "" || m.Text != "Hola" || m.Template != nil {
		t.Fatalf("in window: %+v %q", m, reason)
	}
}
