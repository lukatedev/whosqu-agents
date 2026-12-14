package assemble

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type ley1581Fixture struct {
	home     config.Home
	tenant   core.TenantID
	profile  core.Profile
	engineDB *sql.DB
	agentDB  *sql.DB
	auditLog *audit.Log
	subjects *SubjectRegistry
	now      time.Time
	notified []string
	handler  *DataRightsHandler
}

func newLey1581Fixture(t *testing.T) *ley1581Fixture {
	t.Helper()
	ctx := t.Context()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatalf("home.Init: %v", err)
	}
	tid := core.TenantID("tienda-sintetica")
	if err := home.InitTenant(tid, "public"); err != nil {
		t.Fatalf("home.InitTenant: %v", err)
	}
	engineDB, err := store.Open(ctx, filepath.Join(string(home), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatalf("open engine.db: %v", err)
	}
	t.Cleanup(func() { _ = engineDB.Close() })
	if _, err := engineDB.ExecContext(ctx, `INSERT INTO tenants (id, name, created_at) VALUES (?, ?, ?)`,
		string(tid), "Tienda Sintetica", time.Now().UnixMilli()); err != nil {
		t.Fatalf("insert tenant: %v", err)
	}

	dbPath, err := home.TenantDB(tid)
	if err != nil {
		t.Fatalf("TenantDB: %v", err)
	}
	agentDB, err := store.Open(ctx, dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatalf("open agent.db: %v", err)
	}
	t.Cleanup(func() { _ = agentDB.Close() })

	alog, err := audit.New(agentDB, tid, func(s string) string { return s })
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	subjects := NewSubjectRegistry(home, engineDB, nil)

	f := &ley1581Fixture{
		home:     home,
		tenant:   tid,
		profile:  core.Profile{ID: "public", TenantID: tid, Kind: core.ProfilePublic},
		engineDB: engineDB,
		agentDB:  agentDB,
		auditLog: alog,
		subjects: subjects,
		now:      time.Date(2026, 12, 13, 18, 0, 0, 0, time.UTC),
	}
	h, err := NewDataRightsHandler(DataRightsConfig{
		Home:     home,
		EngineDB: engineDB,
		Subjects: subjects,
		Audit:    alog,
		NotifyOperator: func(_ context.Context, note string) error {
			f.notified = append(f.notified, note)
			return nil
		},
		Now: func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatalf("NewDataRightsHandler: %v", err)
	}
	f.handler = h
	return f
}

func (f *ley1581Fixture) seedContact(t *testing.T, principal core.PrincipalID, displayName, phone string) {
	t.Helper()
	ctx := t.Context()
	now := f.now.UnixMilli()
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES (?, ?, 'customer', ?)`,
		string(principal), displayName, now); err != nil {
		t.Fatalf("insert contact: %v", err)
	}
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO contact_identities (contact_id, platform, kind, value) VALUES (?, 'whatsapp', 'phone', ?)`,
		string(principal), phone); err != nil {
		t.Fatalf("insert contact_identity: %v", err)
	}
}

func (f *ley1581Fixture) directIdentity(t *testing.T, principal core.PrincipalID) core.Identity {
	t.Helper()
	id, err := core.NewIdentity(f.tenant, f.profile, principal, core.TrustCustomer, core.OriginDirect, "", "")
	if err != nil {
		t.Fatalf("NewIdentity: %v", err)
	}
	return id
}

func TestLey1581WA_OptOutImmediateAndLedgered(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-optout-1")
	f.seedContact(t, p, "Contacto Uno", "573001112233")

	id := f.directIdentity(t, p)
	msg := core.InboundMessage{
		PlatformID: "wamid-1",
		Channel:    "cloudapi",
		Account:    "wa-main",
		ChatID:     "573001112233",
		SenderID:   "573001112233",
		Text:       "No quiero recibir más mensajes",
	}

	res, err := f.handler.Handle(ctx, f.agentDB, id, msg)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !res.Handled || res.Kind != router.DataRightOptOut {
		t.Fatalf("got handled=%v kind=%q, want handled=true kind=opt_out", res.Handled, res.Kind)
	}
	if res.Reply == "" || strings.Contains(strings.ToLower(res.Reply), "usted") {
		t.Fatalf("unexpected reply: %q", res.Reply)
	}

	// Verify SetOptOut was applied immediately.
	rt, err := router.New(f.agentDB, &router.Config{Tenant: f.tenant})
	if err != nil {
		t.Fatalf("router.New: %v", err)
	}
	consent, err := rt.Consent(ctx, p)
	if err != nil {
		t.Fatalf("Consent: %v", err)
	}
	if consent.OptOutAt.IsZero() {
		t.Fatal("expected OptOutAt to be set immediately")
	}

	// Verify privacy ledger contains the opt-out entry.
	entries, err := ledger.Read(ledger.Path(f.home))
	if err != nil {
		t.Fatalf("ledger.Read: %v", err)
	}
	foundLedger := false
	for _, e := range entries {
		if e.Kind == ledger.OptOut && e.Tenant == f.tenant && e.Matches(p, []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "573001112233"}}) {
			foundLedger = true
		}
	}
	if !foundLedger {
		t.Fatalf("expected ledger.OptOut entry for %s, got %+v", p, entries)
	}

	// Verify audit row exists and has no message text.
	var count int
	if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE stage = 'ley1581' AND decision = 'allow'`).Scan(&count); err != nil {
		t.Fatalf("query audit_log: %v", err)
	}
	if count == 0 {
		t.Fatal("expected ley1581 audit_log entry")
	}
}

func TestLey1581WA_AccessNoRawContentAndRaisesRequest(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-access-1")
	f.seedContact(t, p, "Cliente Sintetico Privado", "573004445566")

	now := f.now.UnixMilli()
	// Seed conversation + message with secret text
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conv-acc-1', 'cloudapi', 'wa-main', '573004445566', '', 'public', ?, ?, ?)`, string(p), now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, role, parts_json, contact_id, created_at)
		VALUES ('msg-acc-1', 'conv-acc-1', 'user', '[{"text":"TEXTO_SECRETO_DEL_CLIENTE_999"}]', ?, ?)`, string(p), now); err != nil {
		t.Fatalf("insert message: %v", err)
	}
	// Seed memory with secret content
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO memories (id, scope, owner_profile, contact_id, content, provenance, valid_from, created_at, updated_at)
		VALUES ('mem-acc-1', 'private', 'public', ?, 'MEMORIA_PRIVADA_888', 'customer', ?, ?, ?)`, string(p), now, now, now); err != nil {
		t.Fatalf("insert memory: %v", err)
	}
	// Seed inbound file with secret filename
	root, err := f.home.OpenTenantRoot(f.tenant)
	if err != nil {
		t.Fatalf("OpenTenantRoot: %v", err)
	}
	defer root.Close()
	_ = root.Mkdir("files", 0o700)
	_ = root.Mkdir(filepath.Join("files", "in"), 0o700)
	_ = root.Mkdir(media.ContactDir(p), 0o700)
	if err := root.WriteFile(filepath.Join(media.ContactDir(p), "cedula_privada_777.pdf"), []byte("pdf"), 0o600); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	// Seed payment review with secret reference
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, reference, paid_at, proof_ref, status, priority, created_at)
		VALUES ('pay-acc-1', 'conv-acc-1', 'public', ?, 'nequi', 5000000, 'COP', 'REF_PRIVADA_666', ?, 'proof-1', 'pending', 'normal', ?)`, string(p), now, now); err != nil {
		t.Fatalf("insert payment_reviews: %v", err)
	}

	id := f.directIdentity(t, p)
	msg := core.InboundMessage{
		PlatformID: "wamid-acc-1",
		Channel:    "cloudapi",
		Account:    "wa-main",
		ChatID:     "573004445566",
		SenderID:   "573004445566",
		Text:       "¿Qué datos tienen de mí?",
	}

	res, err := f.handler.Handle(ctx, f.agentDB, id, msg)
	if err != nil {
		t.Fatalf("Handle: %v", err)
	}
	if !res.Handled || res.Kind != router.DataRightAccess {
		t.Fatalf("got handled=%v kind=%q, want handled=true kind=access", res.Handled, res.Kind)
	}
	if strings.Contains(strings.ToLower(res.Reply), "usted") {
		t.Fatalf("reply must not contain 'usted': %q", res.Reply)
	}

	// Must state that full export is delivered by the business.
	if !strings.Contains(strings.ToLower(res.Reply), "negocio") {
		t.Fatalf("expected reply to mention delivery by business, got %q", res.Reply)
	}
	// Must contain counts (e.g. "1") for categories.
	for _, cat := range []string{"Conversaciones: 1", "Mensajes: 1", "Memorias: 1", "Archivos recibidos: 1", "Pagos registrados: 1"} {
		if !strings.Contains(res.Reply, cat) {
			t.Fatalf("expected reply to contain %q, got:\n%s", cat, res.Reply)
		}
	}
	// Must NOT contain ANY raw content or PII!
	forbidden := []string{
		"Cliente Sintetico Privado",
		"573004445566",
		"TEXTO_SECRETO_DEL_CLIENTE_999",
		"MEMORIA_PRIVADA_888",
		"cedula_privada_777.pdf",
		"REF_PRIVADA_666",
		string(p),
	}
	for _, secret := range forbidden {
		if strings.Contains(res.Reply, secret) {
			t.Fatalf("access reply leaked raw content %q:\n%s", secret, res.Reply)
		}
	}

	// Must raise a support_requests record for the operator.
	var srCount int
	var srText string
	if err := f.engineDB.QueryRowContext(ctx, `SELECT COUNT(*), COALESCE(MAX(text), '') FROM support_requests WHERE tenant_id = ? AND principal_id = ? AND status = 'open'`,
		string(f.tenant), string(p)).Scan(&srCount, &srText); err != nil {
		t.Fatalf("query support_requests: %v", err)
	}
	if srCount != 1 {
		t.Fatalf("support_requests count = %d, want 1", srCount)
	}
	if strings.Contains(srText, "Qué datos tienen") {
		t.Fatalf("support_request text must not contain raw message text: %q", srText)
	}
}

func TestLey1581WA_DeletionRequiresConfirmationWithinWindow(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-del-1")
	f.seedContact(t, p, "Contacto Borrar", "573007778899")
	now := f.now.UnixMilli()
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conv-del-1', 'cloudapi', 'wa-main', '573007778899', '', 'public', ?, ?, ?)`, string(p), now, now); err != nil {
		t.Fatalf("insert conversation: %v", err)
	}
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO memories (id, scope, owner_profile, contact_id, content, provenance, valid_from, created_at, updated_at)
		VALUES ('mem-del-1', 'private', 'public', ?, 'dato sintetico', 'customer', ?, ?, ?)`, string(p), now, now, now); err != nil {
		t.Fatalf("insert memory: %v", err)
	}

	id := f.directIdentity(t, p)
	// Step 1: Request deletion.
	res1, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
		PlatformID: "wamid-del-1",
		Channel:    "cloudapi",
		Account:    "wa-main",
		ChatID:     "573007778899",
		SenderID:   "573007778899",
		Text:       "borren mis datos",
	})
	if err != nil {
		t.Fatalf("Handle delete request: %v", err)
	}
	if !res1.Handled || res1.Kind != router.DataRightDelete {
		t.Fatalf("got handled=%v kind=%q, want handled=true kind=delete", res1.Handled, res1.Kind)
	}
	wantPrompt := "Para confirmar la eliminación escriba CONFIRMAR en los próximos 10 minutos."
	if res1.Reply != wantPrompt {
		t.Fatalf("delete prompt = %q, want %q", res1.Reply, wantPrompt)
	}
	// Contact must NOT be erased before confirmation.
	var contactCount int
	if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&contactCount); err != nil {
		t.Fatal(err)
	}
	if contactCount != 1 {
		t.Fatalf("contact erased prematurely before CONFIRMAR")
	}

	// Step 2: Confirm within 10-minute window (5 minutes later, same chat and principal).
	f.now = f.now.Add(5 * time.Minute)
	res2, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
		PlatformID: "wamid-del-2",
		Channel:    "cloudapi",
		Account:    "wa-main",
		ChatID:     "573007778899",
		SenderID:   "573007778899",
		Text:       "CONFIRMAR",
	})
	if err != nil {
		t.Fatalf("Handle delete confirm: %v", err)
	}
	if !res2.Handled || res2.Kind != router.DataRightDeleteConfirm {
		t.Fatalf("got handled=%v kind=%q, want handled=true kind=delete_confirm", res2.Handled, res2.Kind)
	}
	if strings.Contains(strings.ToLower(res2.Reply), "usted") {
		t.Fatalf("reply must not contain 'usted': %q", res2.Reply)
	}

	// Contact, conversations, memories, and pending confirmation state must ALL be gone.
	for _, tc := range []struct {
		name  string
		query string
		arg   string
	}{
		{"contacts", `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)},
		{"conversations", `SELECT COUNT(*) FROM conversations WHERE principal_id = ?`, string(p)},
		{"memories", `SELECT COUNT(*) FROM memories WHERE contact_id = ?`, string(p)},
		{"agent_state", `SELECT COUNT(*) FROM agent_state WHERE key LIKE ?`, "ley1581:delete_confirm:" + string(p)},
	} {
		var n int
		if err := f.agentDB.QueryRowContext(ctx, tc.query, tc.arg).Scan(&n); err != nil {
			t.Fatalf("%s count: %v", tc.name, err)
		}
		if n != 0 {
			t.Fatalf("%s still has %d rows after erasure", tc.name, n)
		}
	}

	// Ledger must record ledger.Erase.
	entries, err := ledger.Read(ledger.Path(f.home))
	if err != nil {
		t.Fatalf("ledger.Read: %v", err)
	}
	foundErase := false
	for _, e := range entries {
		if e.Kind == ledger.Erase && e.Tenant == f.tenant && e.Matches(p, []ledger.Identity{{Platform: "whatsapp", Kind: "phone", Value: "573007778899"}}) {
			foundErase = true
		}
	}
	if !foundErase {
		t.Fatalf("expected ledger.Erase entry for %s", p)
	}

	// Audit chain must verify and must not contain plaintext principal_id.
	if _, err := f.auditLog.Verify(ctx); err != nil {
		t.Fatalf("audit verify: %v", err)
	}
	var plainPrincipal int
	if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE principal_id = ?`, string(p)).Scan(&plainPrincipal); err != nil {
		t.Fatal(err)
	}
	if plainPrincipal != 0 {
		t.Fatalf("audit_log leaked plain principal_id %s (%d rows)", p, plainPrincipal)
	}
}

func TestLey1581WA_DeletionConfirmationRejectedOtherChatOrExpired(t *testing.T) {
	t.Run("other_chat_rejected", func(t *testing.T) {
		f := newLey1581Fixture(t)
		ctx := t.Context()
		p := core.PrincipalID("c-bind-1")
		f.seedContact(t, p, "Contacto Bind", "573001000001")
		id := f.directIdentity(t, p)

		// Request deletion in chat-A.
		_, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m1", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-A", SenderID: "573001000001",
			Text: "eliminar mis datos",
		})
		if err != nil {
			t.Fatal(err)
		}

		// Try confirming from chat-B (same principal, different chat!).
		res, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m2", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-B", SenderID: "573001000001",
			Text: "CONFIRMAR",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Handled {
			t.Fatal("expected rejected confirmation to be handled")
		}
		// Contact MUST NOT be erased!
		var n int
		if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("contact was erased from a different chat! contacts=%d, want 1", n)
		}
		// Must be audited as deny.
		var denies int
		if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE stage = 'ley1581' AND decision = 'deny'`).Scan(&denies); err != nil {
			t.Fatal(err)
		}
		if denies == 0 {
			t.Fatal("expected deny audit entry for origin mismatch")
		}
	})

	t.Run("other_channel_rejected", func(t *testing.T) {
		f := newLey1581Fixture(t)
		ctx := t.Context()
		p := core.PrincipalID("c-bind-2")
		f.seedContact(t, p, "Contacto Bind 2", "573001000002")
		id := f.directIdentity(t, p)

		_, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m1", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-same", SenderID: "573001000002",
			Text: "suprimir mis datos",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Different channel, same ChatID.
		_, err = f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m2", Channel: "webrelay", Account: "wa-1", ChatID: "chat-same", SenderID: "573001000002",
			Text: "CONFIRMAR",
		})
		if err != nil {
			t.Fatal(err)
		}
		var n int
		if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("contact was erased from a different channel! contacts=%d, want 1", n)
		}
	})

	t.Run("expired_rejected", func(t *testing.T) {
		f := newLey1581Fixture(t)
		ctx := t.Context()
		p := core.PrincipalID("c-exp-1")
		f.seedContact(t, p, "Contacto Exp", "573001000003")
		id := f.directIdentity(t, p)

		_, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m1", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-exp", SenderID: "573001000003",
			Text: "borren mis datos",
		})
		if err != nil {
			t.Fatal(err)
		}
		// Advance past 10-minute window.
		f.now = f.now.Add(10*time.Minute + time.Second)
		res, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m2", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-exp", SenderID: "573001000003",
			Text: "CONFIRMAR",
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Handled {
			t.Fatal("expected expired confirmation to be handled")
		}
		var n int
		if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(p)).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 1 {
			t.Fatalf("contact was erased after expiry! contacts=%d, want 1", n)
		}
		var denies int
		if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_log WHERE stage = 'ley1581' AND decision = 'deny'`).Scan(&denies); err != nil {
			t.Fatal(err)
		}
		if denies == 0 {
			t.Fatal("expected deny audit entry for expired confirmation")
		}
	})

	t.Run("no_pending_confirmation_passes_through", func(t *testing.T) {
		f := newLey1581Fixture(t)
		ctx := t.Context()
		p := core.PrincipalID("c-nopend-1")
		f.seedContact(t, p, "Contacto Normal", "573001000004")
		id := f.directIdentity(t, p)

		res, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "m1", Channel: "cloudapi", Account: "wa-1", ChatID: "chat-normal", SenderID: "573001000004",
			Text: "CONFIRMAR",
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.Handled {
			t.Fatal("expected CONFIRMAR without pending deletion to pass through (Handled=false)")
		}
	})
}

func TestLey1581WA_DeletionWithHandoffAndPendingPaymentNotifiesOperator(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-active-1")
	f.seedContact(t, p, "Contacto Activo", "573002223344")
	now := f.now.UnixMilli()

	// Seed conversation + active handoff + pending payment review.
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES ('conv-act-1', 'cloudapi', 'wa-main', '573002223344', '', 'public', ?, ?, ?)`, string(p), now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO handoffs (conversation_id, cause, started_at) VALUES ('conv-act-1', 'request', ?)`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := f.agentDB.ExecContext(ctx, `INSERT INTO payment_reviews (id, conversation_id, profile_id, principal_id, method, amount_minor, currency, reference, paid_at, proof_ref, status, priority, created_at)
		VALUES ('pay-act-1', 'conv-act-1', 'public', ?, 'nequi', 2500000, 'COP', 'REF-ACT-1', ?, 'proof-act-1', 'pending', 'normal', ?)`, string(p), now, now); err != nil {
		t.Fatal(err)
	}

	id := f.directIdentity(t, p)
	_, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
		PlatformID: "m1", Channel: "cloudapi", Account: "wa-main", ChatID: "573002223344", SenderID: "573002223344",
		Text: "eliminar mis datos",
	})
	if err != nil {
		t.Fatal(err)
	}
	res, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
		PlatformID: "m2", Channel: "cloudapi", Account: "wa-main", ChatID: "573002223344", SenderID: "573002223344",
		Text: "CONFIRMAR",
	})
	if err != nil {
		t.Fatal(err)
	}
	if !res.Handled || !res.OperatorNotified {
		t.Fatalf("got handled=%v operatorNotified=%v, want both true", res.Handled, res.OperatorNotified)
	}

	// Contact, handoff, and pending payment MUST still be erased.
	for _, q := range []string{
		`SELECT COUNT(*) FROM contacts WHERE id = 'c-active-1'`,
		`SELECT COUNT(*) FROM handoffs WHERE conversation_id = 'conv-act-1'`,
		`SELECT COUNT(*) FROM payment_reviews WHERE principal_id = 'c-active-1'`,
	} {
		var n int
		if err := f.agentDB.QueryRowContext(ctx, q).Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("query %q returned %d, want 0", q, n)
		}
	}

	// Operator must be notified without PII.
	if len(f.notified) != 1 {
		t.Fatalf("expected 1 operator notification, got %d", len(f.notified))
	}
	note := f.notified[0]
	if strings.Contains(note, "Contacto Activo") || strings.Contains(note, "573002223344") || strings.Contains(note, string(p)) {
		t.Fatalf("operator notification leaked PII: %q", note)
	}
	// Anonymized support request recorded in engine.db with empty principal_id.
	var srCount int
	if err := f.engineDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM support_requests WHERE tenant_id = ? AND principal_id = '' AND status = 'open'`, string(f.tenant)).Scan(&srCount); err != nil {
		t.Fatal(err)
	}
	if srCount != 1 {
		t.Fatalf("expected 1 anonymized operator support_request, got %d", srCount)
	}
}

func TestLey1581WA_GroupsIgnored(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-grp-1")
	f.seedContact(t, p, "Contacto Grupo", "573003334455")

	groupID, err := core.NewIdentity(f.tenant, f.profile, p, core.TrustCustomer, core.OriginGroup, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, text := range []string{"STOP", "no quiero recibir mas mensajes", "que datos tienen de mi", "borren mis datos", "CONFIRMAR"} {
		res, err := f.handler.Handle(ctx, f.agentDB, groupID, core.InboundMessage{
			PlatformID: "mg-" + text,
			Channel:    "whatsmeow",
			Account:    "wa-main",
			ChatID:     "120363001@g.us",
			GroupID:    "120363001@g.us",
			SenderID:   "573003334455@s.whatsapp.net",
			Text:       text,
		})
		if err != nil {
			t.Fatalf("group message %q returned err: %v", text, err)
		}
		if res.Handled {
			t.Fatalf("group message %q was handled, must be ignored", text)
		}
	}
	// Contact must remain intact and not opted out.
	rt, err := router.New(f.agentDB, &router.Config{Tenant: f.tenant})
	if err != nil {
		t.Fatal(err)
	}
	c, err := rt.Consent(ctx, p)
	if err != nil {
		t.Fatalf("contact missing after group messages: %v", err)
	}
	if !c.OptOutAt.IsZero() {
		t.Fatal("group message must not opt out contact")
	}
}

func TestLey1581WA_IdentityNeverFromText(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	caller := core.PrincipalID("c-caller-1")
	target := core.PrincipalID("c-target-2")
	f.seedContact(t, caller, "Llamante", "573005551111")
	f.seedContact(t, target, "Objetivo", "573009998877")

	callerID := f.directIdentity(t, caller)

	// Caller names target's ID and phone in opt-out text.
	_, err := f.handler.Handle(ctx, f.agentDB, callerID, core.InboundMessage{
		PlatformID: "m-id-1 c-target-2", Channel: "cloudapi", Account: "wa-main", ChatID: "573005551111", SenderID: "573009998877",
		Text: "darme de baja",
	})
	if err != nil {
		t.Fatal(err)
	}
	rt, err := router.New(f.agentDB, &router.Config{Tenant: f.tenant})
	if err != nil {
		t.Fatal(err)
	}
	targetConsent, err := rt.Consent(ctx, target)
	if err != nil {
		t.Fatal(err)
	}
	if !targetConsent.OptOutAt.IsZero() {
		t.Fatal("target contact was opted out by caller's message text!")
	}

	// Caller names target's ID and phone in deletion request and confirms.
	_, err = f.handler.Handle(ctx, f.agentDB, callerID, core.InboundMessage{
		PlatformID: "m-id-2 c-target-2", Channel: "cloudapi", Account: "wa-main", ChatID: "573005551111", SenderID: "573009998877",
		Text: "borren mis datos",
	})
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.handler.Handle(ctx, f.agentDB, callerID, core.InboundMessage{
		PlatformID: "m-id-3", Channel: "cloudapi", Account: "wa-main", ChatID: "573005551111", SenderID: "573005551111",
		Text: "CONFIRMAR",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Caller is erased; target MUST remain completely untouched.
	var callerN, targetN int
	_ = f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(caller)).Scan(&callerN)
	_ = f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM contacts WHERE id = ?`, string(target)).Scan(&targetN)
	if callerN != 0 || targetN != 1 {
		t.Fatalf("after deletion: caller=%d (want 0), target=%d (want 1)", callerN, targetN)
	}
}

func TestLey1581WA_AuditedWithoutMessageContent(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-audit-1")
	f.seedContact(t, p, "Contacto Audit", "573006667788")
	id := f.directIdentity(t, p)

	canary1 := "CANARIO_OPTOUT_XYZ111"
	canary2 := "CANARIO_ACCESO_XYZ222"
	canary3 := "CANARIO_BORRAR_XYZ333"

	msgs := []string{
		"no quiero recibir mas mensajes",
		"que datos tienen de mi",
		"eliminar mis datos",
		"CONFIRMAR",
	}
	for i, text := range msgs {
		_, err := f.handler.Handle(ctx, f.agentDB, id, core.InboundMessage{
			PlatformID: "ma-" + string(rune('a'+i)) + "-" + canary1 + canary2 + canary3,
			Channel:    "cloudapi",
			Account:    "wa-main",
			ChatID:     "573006667788",
			SenderID:   "573006667788",
			Text:       text,
		})
		if err != nil {
			t.Fatalf("Handle %q: %v", text, err)
		}
	}

	rows, err := f.agentDB.QueryContext(ctx, `SELECT stage, decision, reason, error FROM audit_log WHERE stage = 'ley1581'`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var stage, decision, reason, errCol string
		if err := rows.Scan(&stage, &decision, &reason, &errCol); err != nil {
			t.Fatal(err)
		}
		count++
		for _, canary := range []string{canary1, canary2, canary3} {
			if strings.Contains(reason, canary) || strings.Contains(errCol, canary) {
				t.Fatalf("audit_log leaked message content %q in reason=%q err=%q", canary, reason, errCol)
			}
		}
	}
	if count != 4 {
		t.Fatalf("expected 4 ley1581 audit rows, got %d", count)
	}
	if _, err := f.auditLog.Verify(ctx); err != nil {
		t.Fatalf("audit hash chain invalid: %v", err)
	}
}

func (f *ley1581Fixture) confirmMsg(chat, id, text string) core.InboundMessage {
	return core.InboundMessage{PlatformID: id, Channel: "cloudapi", Account: "wa-main", ChatID: chat, SenderID: chat, Text: text}
}

func TestLey1581WA_DeletionWithoutContactRowStillCompletes(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-nocontact-1")
	id := f.directIdentity(t, p)
	chat := "573001230000"
	if res, err := f.handler.Handle(ctx, f.agentDB, id, f.confirmMsg(chat, "w1", "borren mis datos")); err != nil || !res.Handled {
		t.Fatalf("request: %+v err=%v", res, err)
	}
	res, err := f.handler.Handle(ctx, f.agentDB, id, f.confirmMsg(chat, "w2", "CONFIRMAR"))
	if err != nil {
		t.Fatalf("confirm without contacts row: %v", err)
	}
	if !res.Handled || res.Reply != router.ReplyLey1581DeleteDone {
		t.Fatalf("got %+v, want done reply", res)
	}
	var n int
	if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_state WHERE key = ?`, deleteConfirmKey(p)).Scan(&n); err != nil || n != 0 {
		t.Fatalf("pending key left: n=%d err=%v", n, err)
	}
	entries, err := ledger.Read(ledger.Path(f.home))
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, e := range entries {
		if e.Kind == ledger.Erase && e.Tenant == f.tenant {
			found = true
		}
	}
	if !found {
		t.Fatal("no ledger.Erase entry recorded")
	}
}

func TestLey1581WA_NewHandlerRequiresHomeForLedger(t *testing.T) {
	f := newLey1581Fixture(t)
	_, err := NewDataRightsHandler(DataRightsConfig{EngineDB: f.engineDB, Subjects: f.subjects, Audit: f.auditLog})
	if !errors.Is(err, ErrDataRightsNoHome) {
		t.Fatalf("err = %v, want ErrDataRightsNoHome", err)
	}
}

func TestLey1581WA_DeleteConfirmRetryAfterErasureResendsDone(t *testing.T) {
	f := newLey1581Fixture(t)
	ctx := t.Context()
	p := core.PrincipalID("c-retry-1")
	chat := "573009990000"
	f.seedContact(t, p, "Contacto Retry", chat)
	id := f.directIdentity(t, p)
	if _, err := f.handler.Handle(ctx, f.agentDB, id, f.confirmMsg(chat, "r1", "eliminar mis datos")); err != nil {
		t.Fatal(err)
	}
	if res, err := f.handler.Handle(ctx, f.agentDB, id, f.confirmMsg(chat, "r2", "CONFIRMAR")); err != nil || res.Reply != router.ReplyLey1581DeleteDone {
		t.Fatalf("first confirm: %+v err=%v", res, err)
	}
	// The reply send failed; the retry resolves to a fresh principal for the same chat.
	retryID := f.directIdentity(t, "c-retry-new")
	f.now = f.now.Add(time.Minute)
	res, err := f.handler.Handle(ctx, f.agentDB, retryID, f.confirmMsg(chat, "r2", "CONFIRMAR"))
	if err != nil {
		t.Fatal(err)
	}
	if !res.Handled || res.Reply != router.ReplyLey1581DeleteDone {
		t.Fatalf("retry = %+v, want handled done reply (must not reach the model)", res)
	}
	// Another chat and an expired marker stay ordinary conversation.
	if res, _ := f.handler.Handle(ctx, f.agentDB, retryID, f.confirmMsg("573000000001", "r3", "CONFIRMAR")); res.Handled {
		t.Fatalf("other chat hijacked: %+v", res)
	}
	f.now = f.now.Add(time.Hour)
	if res, _ := f.handler.Handle(ctx, f.agentDB, retryID, f.confirmMsg(chat, "r4", "CONFIRMAR")); res.Handled {
		t.Fatalf("expired marker still answered: %+v", res)
	}
	var n int
	if err := f.agentDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM agent_state WHERE key LIKE 'ley1581:delete_done:%'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("expired done markers kept: n=%d err=%v", n, err)
	}
}
