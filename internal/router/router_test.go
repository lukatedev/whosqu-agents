package router_test

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func openAgentDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("open agent db: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestProfileTrustCeiling_OwnerOnPublicProfileDowngraded verifies Security Test #15:
// Routing an owner's WhatsApp JID to a ProfilePublic profile clamps Identity.Trust <= TrustCustomer
// and ensures owner-only tools (memory_save, send_message, pc_exec, lead_*) are unavailable and denied.
func TestProfileTrustCeiling_OwnerOnPublicProfileDowngraded(t *testing.T) {
	ctx := context.Background()
	db := openAgentDB(t)

	tenant := core.TenantID("shop-alpha")
	pubProfile := core.Profile{
		ID:       "public",
		TenantID: tenant,
		Kind:     core.ProfilePublic,
		Channels: []string{"whatsmeow", "cloudapi"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		// Even if misconfigured with owner tool names in Tools, MinTrust + ProfileMaxTrust MUST deny them.
		Tools: []string{"kb_search", "memory_save", "send_message", "pc_exec", "lead_create"},
	}

	r, err := router.New(db, &router.Config{
		Tenant:   tenant,
		Profiles: map[core.ProfileID]core.Profile{"public": pubProfile},
		Routes: []router.Route{
			{Kind: router.MatchDefault, Profile: "public"},
		},
		Owners: []router.ContactRef{
			{Platform: "whatsapp", ID: "573001112233@s.whatsapp.net"},
		},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}

	match, err := r.Route(ctx, core.InboundMessage{
		PlatformID: "msg-1",
		Channel:    "whatsmeow",
		Account:    "acct-1",
		ChatID:     "573001112233@s.whatsapp.net",
		SenderID:   "573001112233:2@s.whatsapp.net",
		SenderName: "Synthetic Owner",
		Text:       "hola",
	})
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if match.Profile != "public" {
		t.Fatalf("expected public profile, got %q", match.Profile)
	}
	if match.Trust > core.TrustCustomer {
		t.Fatalf("Security #15 violation: owner on ProfilePublic has Trust=%v, want <= TrustCustomer", match.Trust)
	}

	id, err := match.Identity(pubProfile, "conv-1", "turn-1")
	if err != nil {
		t.Fatalf("match.Identity: %v", err)
	}
	if id.Trust > core.TrustCustomer || id.EffectiveTrust() > core.TrustCustomer {
		t.Fatalf("Security #15 violation: Identity.Trust=%v, want <= TrustCustomer", id.Trust)
	}

	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"public": pubProfile})
	if err != nil {
		t.Fatalf("policy.New: %v", err)
	}

	ownerTools := []core.ToolDef{
		{Name: "memory_save", Effect: core.EffectWriteInternal, MinTrust: core.TrustOwner},
		{Name: "send_message", Effect: core.EffectExternal, MinTrust: core.TrustOwner, AlwaysApprove: true},
		{Name: "pc_exec", Effect: core.EffectExternal, MinTrust: core.TrustOwner, AlwaysApprove: true},
		{Name: "lead_create", Effect: core.EffectExternal, MinTrust: core.TrustOwner},
	}
	for _, td := range ownerTools {
		if ok, _ := policy.AllowsToolForIdentity(id, pubProfile, td); ok {
			t.Fatalf("Security #15 violation: owner-only tool %q available on ProfilePublic", td.Name)
		}
		v, err := pol.Check(ctx, ext.Event{
			Stage:    ext.StagePreTool,
			Identity: id,
			Profile:  pubProfile,
			ToolDef:  &td,
			ToolCall: &core.ToolCall{ID: "c1", Name: td.Name, Args: []byte(`{}`)},
		})
		if err != nil {
			t.Fatalf("policy.Check(%s): %v", td.Name, err)
		}
		if v.Decision != core.Deny {
			t.Fatalf("Security #15 violation: owner-only tool %q got decision=%v, want Deny", td.Name, v.Decision)
		}
	}
}

func TestRouter_NoFallthroughFromDeniedPrivateRoute(t *testing.T) {
	ctx := context.Background()
	db := openAgentDB(t)
	tenant := core.TenantID("shop-beta")

	ownerProf := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Channels: []string{"whatsmeow"}}
	pubProf := core.Profile{ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Channels: []string{"whatsmeow"}}

	r, err := router.New(db, &router.Config{
		Tenant: tenant,
		Profiles: map[core.ProfileID]core.Profile{
			"owner":  ownerProf,
			"public": pubProf,
		},
		Routes: []router.Route{
			{Kind: router.MatchChannel, Channel: "whatsmeow", Account: "owner-acct", Profile: "owner"},
		},
		Owners: []router.ContactRef{{Platform: "whatsapp", ID: "573001112233@s.whatsapp.net"}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}

	// Stranger on owner-acct must be DROPPED and NOT fall through to public profile.
	_, err = r.Route(ctx, core.InboundMessage{
		PlatformID: "m1",
		Channel:    "whatsmeow",
		Account:    "owner-acct",
		ChatID:     "573009998877@s.whatsapp.net",
		SenderID:   "573009998877@s.whatsapp.net",
		Text:       "hello",
	})
	if !errors.Is(err, router.ErrDropped) {
		t.Fatalf("expected ErrDropped (no fallthrough to public), got %v", err)
	}

	// Verify zero contact rows persisted for dropped sender.
	var count int
	if err := db.QueryRowContext(ctx, "SELECT COUNT(*) FROM contacts").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("dropped sender persisted %d contact rows, want 0", count)
	}
}

func TestRouter_MatchGroupAndChatRejectUnknownSendersOnPrivateProfiles(t *testing.T) {
	ctx := context.Background()
	db := openAgentDB(t)
	tenant := core.TenantID("shop-gamma")

	staffProf := core.Profile{ID: "staff", TenantID: tenant, Kind: core.ProfileStaff, Channels: []string{"whatsmeow"}}
	ownerProf := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Channels: []string{"whatsmeow"}}

	r, err := router.New(db, &router.Config{
		Tenant: tenant,
		Profiles: map[core.ProfileID]core.Profile{
			"staff": staffProf,
			"owner": ownerProf,
		},
		Routes: []router.Route{
			{Kind: router.MatchGroup, Value: "1203630001@g.us", Profile: "staff"},
			{Kind: router.MatchChat, Value: "573001112233@s.whatsapp.net", Profile: "owner"},
		},
		Owners: []router.ContactRef{{Platform: "whatsapp", ID: "573001112233@s.whatsapp.net"}},
		Staff:  []router.ContactRef{{Platform: "whatsapp", ID: "573004445566@s.whatsapp.net"}},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}

	// Unknown sender in staff group MUST be dropped.
	_, err = r.Route(ctx, core.InboundMessage{
		PlatformID: "g1",
		Channel:    "whatsmeow",
		Account:    "acct",
		ChatID:     "1203630001@g.us",
		GroupID:    "1203630001@g.us",
		SenderID:   "573009998877@s.whatsapp.net",
		Text:       "sneak in",
	})
	if !errors.Is(err, router.ErrDropped) {
		t.Fatalf("unknown sender in staff group: got %v, want ErrDropped", err)
	}

	// Staff member in staff group is admitted at TrustStaff.
	m, err := r.Route(ctx, core.InboundMessage{
		PlatformID: "g2",
		Channel:    "whatsmeow",
		Account:    "acct",
		ChatID:     "1203630001@g.us",
		GroupID:    "1203630001@g.us",
		SenderID:   "573004445566@s.whatsapp.net",
		Text:       "staff check-in",
	})
	if err != nil {
		t.Fatalf("staff member in staff group: %v", err)
	}
	if m.Profile != "staff" || m.Trust != core.TrustStaff || m.Origin != core.OriginGroup {
		t.Fatalf("unexpected match: %+v", m)
	}

	// Staff member on owner chat route MUST be dropped.
	_, err = r.Route(ctx, core.InboundMessage{
		PlatformID: "c1",
		Channel:    "whatsmeow",
		Account:    "acct",
		ChatID:     "573001112233@s.whatsapp.net",
		SenderID:   "573004445566@s.whatsapp.net",
		Text:       "impersonate",
	})
	if !errors.Is(err, router.ErrDropped) {
		t.Fatalf("staff on owner chat route: got %v, want ErrDropped", err)
	}
}

func TestRouter_UnknownPublicStrangerStartsUntrustedAndIsApproverChannelAgnostic(t *testing.T) {
	ctx := context.Background()
	db := openAgentDB(t)
	tenant := core.TenantID("shop-delta")

	pubProf := core.Profile{ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Channels: []string{"webrelay", "whatsmeow"}}

	r, err := router.New(db, &router.Config{
		Tenant:   tenant,
		Profiles: map[core.ProfileID]core.Profile{"public": pubProf},
		Routes:   []router.Route{{Kind: router.MatchDefault, Profile: "public"}},
		Owners: []router.ContactRef{
			{Platform: "webrelay", ID: "web-owner-1"},
		},
	})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}

	// Unknown stranger on public profile starts at TrustUntrusted.
	stranger, err := r.Route(ctx, core.InboundMessage{
		PlatformID: "m1",
		Channel:    "webrelay",
		Account:    "web",
		ChatID:     "web:chat1",
		SenderID:   "web-stranger-1",
		Text:       "hi",
	})
	if err != nil {
		t.Fatalf("stranger route: %v", err)
	}
	if stranger.Trust != core.TrustUntrusted {
		t.Fatalf("unknown public stranger trust = %v, want TrustUntrusted", stranger.Trust)
	}

	// Owner on webrelay is recognized by channel-agnostic IsApprover and IsOwner.
	ownerMatch, err := r.Route(ctx, core.InboundMessage{
		PlatformID: "m2",
		Channel:    "webrelay",
		Account:    "web",
		ChatID:     "web:chat2",
		SenderID:   "web-owner-1",
		Text:       "owner msg",
	})
	if err != nil {
		t.Fatalf("owner route: %v", err)
	}
	ok, err := r.IsApprover(ctx, "public", ownerMatch.Principal)
	if err != nil || !ok {
		t.Fatalf("IsApprover(webrelay owner) = (%v, %v), want (true, nil)", ok, err)
	}
	isOwn, err := r.IsOwner(ctx, ownerMatch.Principal)
	if err != nil || !isOwn {
		t.Fatalf("IsOwner(webrelay owner) = (%v, %v), want (true, nil)", isOwn, err)
	}

	// Find with unknown/empty channel must return ErrUnknownContact.
	if _, err := r.Find(ctx, "", "web-owner-1"); !errors.Is(err, router.ErrUnknownContact) {
		t.Fatalf("Find empty channel: got %v, want ErrUnknownContact", err)
	}
	if _, err := r.Find(ctx, "unknown-chan", "web-owner-1"); !errors.Is(err, router.ErrUnknownContact) {
		t.Fatalf("Find unknown channel: got %v, want ErrUnknownContact", err)
	}
	found, err := r.Find(ctx, "webrelay", "web-owner-1")
	if err != nil || found != ownerMatch.Principal {
		t.Fatalf("Find webrelay owner = (%q, %v), want %q", found, err, ownerMatch.Principal)
	}
}
