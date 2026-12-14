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

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type stubBrain struct{}

func (stubBrain) Parse(context.Context, brainclient.ParseRequest) (brainclient.ParseResponse, error) {
	return brainclient.ParseResponse{}, errors.New("not used")
}
func (stubBrain) Chunk(context.Context, brainclient.ChunkRequest) ([]brainclient.Chunk, error) {
	return nil, errors.New("not used")
}
func (stubBrain) Setup(context.Context, brainclient.SetupRequest) (brainclient.SetupResponse, error) {
	return brainclient.SetupResponse{}, errors.New("not used")
}
func (stubBrain) Eval(context.Context, brainclient.EvalRequest) (brainclient.EvalResponse, error) {
	return brainclient.EvalResponse{}, errors.New("not used")
}
func (stubBrain) ChatImport(context.Context, brainclient.ChatImportRequest) (brainclient.ChatImportResponse, error) {
	return brainclient.ChatImportResponse{}, errors.New("not used")
}

type takeoverFixture struct {
	t      *testing.T
	db     *sql.DB
	dir    string
	tenant core.TenantID
	aud    audit.Logger
	hd     *handoff.DB
	sched  *scheduler.DB
	events *bus.Events
	gotEvs []bus.Event
	now    time.Time
	conv   core.ConversationID
	opID   core.Identity
	ragDB  *rag.DB
}

func newTakeoverFixture(t *testing.T, tenant core.TenantID) *takeoverFixture {
	t.Helper()
	ctx := context.Background()
	dir := t.TempDir()
	db, err := store.Open(ctx, filepath.Join(dir, "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	aud, err := audit.New(db, tenant, audit.Redact)
	if err != nil {
		t.Fatal(err)
	}
	hd, err := handoff.New(db, tenant, aud)
	if err != nil {
		t.Fatal(err)
	}

	f := &takeoverFixture{
		t:      t,
		db:     db,
		dir:    dir,
		tenant: tenant,
		aud:    aud,
		hd:     hd,
		events: &bus.Events{},
		now:    time.Date(2026, 12, 13, 15, 0, 0, 0, time.UTC),
		opID: core.Identity{
			Tenant:      tenant,
			Profile:     "owner",
			ProfileKind: core.ProfileOwner,
			Principal:   "operator-1",
			Trust:       core.TrustOwner,
			Origin:      core.OriginAdmin,
		},
	}
	f.events.Subscribe(func(ev bus.Event) {
		f.gotEvs = append(f.gotEvs, ev)
	})

	sched, err := scheduler.New(scheduler.Config{
		DB:       db,
		Tenant:   tenant,
		Timezone: "UTC",
		Now:      func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	h, err := scheduler.TakeoverLearningHandler(scheduler.TakeoverLearningConfig{
		DB:     db,
		Tenant: tenant,
		Audit:  aud,
		Events: f.events,
		Now:    func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindTakeoverLearning, h)
	f.sched = sched

	profiles := map[core.ProfileID]core.Profile{
		"owner":  {ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Collections: []string{"catalog"}},
		"public": {ID: "public", TenantID: tenant, Kind: core.ProfilePublic, Collections: []string{"catalog"}},
	}
	rdb, err := rag.New(rag.Config{
		DB:       db,
		Tenant:   tenant,
		Dir:      dir,
		Profiles: profiles,
		Brain:    stubBrain{},
		Now:      func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rdb.SyncACL(ctx); err != nil {
		t.Fatal(err)
	}
	f.ragDB = rdb

	nowMs := f.now.UnixMilli()
	if _, err := db.ExecContext(ctx, `INSERT INTO contacts (id, display_name, trust, created_at) VALUES ('cust-1', 'Customer One', 'customer', ?)`, nowMs); err != nil {
		t.Fatal(err)
	}
	conv, err := session.NewStore(db).Conversation(ctx, core.InboundMessage{
		Channel: "cloudapi", Account: "acct-1", ChatID: "chat-1",
	}, "public", "cust-1")
	if err != nil {
		t.Fatal(err)
	}
	f.conv = conv
	return f
}

func (f *takeoverFixture) addUserMsg(id, text string, at time.Time) {
	f.t.Helper()
	parts, _ := json.Marshal([]core.Part{{Text: text, Trust: core.TrustCustomer}})
	_, err := f.db.ExecContext(context.Background(), `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, tainted, tokens, created_at)
		VALUES (?, ?, 'cust-1', 'user', ?, 1, 10, ?)`, id, string(f.conv), string(parts), at.UnixMilli())
	if err != nil {
		f.t.Fatalf("insert user msg %s: %v", id, err)
	}
}

func (f *takeoverFixture) addBotMsg(id, text string, at time.Time) {
	f.t.Helper()
	turnID := "bot-turn-" + id
	_, err := f.db.ExecContext(context.Background(), `INSERT INTO turns (id, conversation_id, state, started_at, finished_at)
		VALUES (?, ?, 'done', ?, ?)`, turnID, string(f.conv), at.UnixMilli(), at.UnixMilli())
	if err != nil {
		f.t.Fatalf("insert bot turn %s: %v", id, err)
	}
	parts, _ := json.Marshal([]core.Part{{Text: text, Trust: core.TrustOwner}})
	_, err = f.db.ExecContext(context.Background(), `INSERT INTO messages (id, conversation_id, turn_id, role, parts_json, tokens, created_at)
		VALUES (?, ?, ?, 'assistant', ?, 10, ?)`, id, string(f.conv), turnID, string(parts), at.UnixMilli())
	if err != nil {
		f.t.Fatalf("insert bot msg %s: %v", id, err)
	}
}

type draftRow struct {
	ID         string
	Title      string
	Status     string
	Provenance string
	MetaJSON   string
	ChunkID    string
	ChunkText  string
}

func (f *takeoverFixture) drafts() []draftRow {
	f.t.Helper()
	rows, err := f.db.QueryContext(context.Background(), `SELECT d.id, d.title, d.status, d.provenance, d.meta_json, c.id, c.text
		FROM kb_documents d JOIN kb_chunks c ON c.document_id = d.id ORDER BY d.created_at, d.id`)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []draftRow
	for rows.Next() {
		var r draftRow
		if err := rows.Scan(&r.ID, &r.Title, &r.Status, &r.Provenance, &r.MetaJSON, &r.ChunkID, &r.ChunkText); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

func TestTakeoverLearning_CreatesDraftsOnReturnToBot(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-1")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	// First exchange via handoff.Reply.
	f.addUserMsg("u1", "Do you offer express shipping to Medellin?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Yes, express shipping to Medellin takes 24 hours.", "op-1", ""); err != nil {
		t.Fatal(err)
	}
	// Second exchange via RecordHumanMessage (echo from business phone).
	f.addUserMsg("u2", "What is the warranty on leather bags?", time.Now())
	if ok, err := f.hd.RecordHumanMessage(ctx, f.conv, "echo-1", "All leather bags include a 12-month warranty."); err != nil || !ok {
		t.Fatalf("RecordHumanMessage = (%v, %v)", ok, err)
	}

	// Return to bot: must enqueue a KindTakeoverLearning job.
	if err := f.hd.Release(ctx, f.opID, f.conv, "done"); err != nil {
		t.Fatal(err)
	}
	var jobCount int
	var payloadJSON string
	if err := f.db.QueryRowContext(ctx, `SELECT COUNT(*), IFNULL(MIN(payload_json), '') FROM jobs WHERE kind = ? AND state = 'active'`,
		scheduler.KindTakeoverLearning).Scan(&jobCount, &payloadJSON); err != nil {
		t.Fatal(err)
	}
	if jobCount != 1 {
		t.Fatalf("enqueued takeover_learning jobs = %d, want 1", jobCount)
	}
	if !strings.Contains(payloadJSON, `"tainted":true`) {
		t.Fatalf("takeover_learning job must be marked tainted, got %s", payloadJSON)
	}

	// Advance clock past real release time and run due jobs.
	f.now = time.Now().Add(time.Second)
	ran, err := f.sched.RunDue(ctx)
	if err != nil || ran != 1 {
		t.Fatalf("RunDue = (%d, %v), want (1, nil)", ran, err)
	}

	drafts := f.drafts()
	if len(drafts) != 2 {
		t.Fatalf("drafts = %d, want 2: %+v", len(drafts), drafts)
	}
	for _, d := range drafts {
		if d.Status != string(rag.StatusDraft) {
			t.Errorf("draft %s status = %q, want draft", d.ID, d.Status)
		}
		if d.Provenance != core.TrustUntrusted.String() {
			t.Errorf("draft %s provenance = %q, want untrusted", d.ID, d.Provenance)
		}
		var meta map[string]any
		if err := json.Unmarshal([]byte(d.MetaJSON), &meta); err != nil {
			t.Fatalf("draft %s meta_json invalid: %v", d.ID, err)
		}
		if meta["source"] != rag.SourceTakeover {
			t.Errorf("draft %s source = %v, want %q", d.ID, meta["source"], rag.SourceTakeover)
		}
	}

	// Bus event knowledge.proposal must be emitted with ids only (no content).
	var propEvs []bus.Event
	for _, ev := range f.gotEvs {
		if ev.Kind == bus.KnowledgeProposal {
			propEvs = append(propEvs, ev)
		}
	}
	if len(propEvs) != 2 {
		t.Fatalf("knowledge.proposal events = %d, want 2", len(propEvs))
	}
	for _, ev := range propEvs {
		if ev.Ref == "" || ev.Conversation != string(f.conv) || ev.Identity.Tenant != f.tenant {
			t.Errorf("unexpected event fields: %+v", ev)
		}
		if strings.Contains(ev.Reason, "Medellin") || strings.Contains(ev.Reason, "warranty") ||
			strings.Contains(ev.Ref, "Medellin") || strings.Contains(ev.Ref, "warranty") {
			t.Errorf("event leaked content: %+v", ev)
		}
	}
}

func TestTakeoverLearning_OnlyOperatorAnswers(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-2")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Escalation, ""); err != nil {
		t.Fatal(err)
	}
	// Customer asks Q1, only a bot reply appears (must be ignored).
	f.addUserMsg("u1", "Can I change my delivery address?", time.Now())
	f.addBotMsg("b1", "BOT_REPLY_MUST_NOT_BECOME_DRAFT", time.Now())

	// Customer asks Q2, human operator answers.
	f.addUserMsg("u2", "Do you accept bank transfers?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "OPERATOR_REPLY_BANK_TRANSFERS_OK", "op-1", ""); err != nil {
		t.Fatal(err)
	}

	if err := f.hd.Release(ctx, f.opID, f.conv, ""); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().Add(time.Second)
	if _, err := f.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}

	drafts := f.drafts()
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1 (operator answer only): %+v", len(drafts), drafts)
	}
	if strings.Contains(drafts[0].ChunkText, "BOT_REPLY_MUST_NOT_BECOME_DRAFT") {
		t.Fatalf("bot reply leaked into draft: %s", drafts[0].ChunkText)
	}
	if !strings.Contains(drafts[0].ChunkText, "OPERATOR_REPLY_BANK_TRANSFERS_OK") {
		t.Fatalf("operator reply missing from draft: %s", drafts[0].ChunkText)
	}
}

func TestTakeoverLearning_AtMostThreeDrafts(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-3")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	questions := []string{
		"Question one about returns?",
		"Question two about shipping?",
		"Question three about warranty?",
		"Question four about sizing?",
		"Question five about gift wrap?",
	}
	answers := []string{
		"Answer one: 30 days.",
		"Answer two: 2 business days.",
		"Answer three: 1 year.",
		"Answer four: standard EU sizes.",
		"Answer five: free gift wrap.",
	}
	for i := range questions {
		f.addUserMsg("u"+string(rune('1'+i)), questions[i], time.Now())
		if err := f.hd.Reply(ctx, f.opID, f.conv, answers[i], "op-"+string(rune('1'+i)), ""); err != nil {
			t.Fatal(err)
		}
	}

	if err := f.hd.Release(ctx, f.opID, f.conv, ""); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().Add(time.Second)
	if _, err := f.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}

	drafts := f.drafts()
	if len(drafts) != scheduler.MaxTakeoverDrafts {
		t.Fatalf("drafts = %d, want at most %d", len(drafts), scheduler.MaxTakeoverDrafts)
	}
}

func TestTakeoverLearning_PIIStripped(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-4")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	f.addUserMsg("u1", "Hola, mi correo es ana.garcia@example.com, mi teléfono es +57 300 555 1234 y mi cédula es CC 1.020.304.050. ¿Cómo reviso mi reembolso de $450.000 COP?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Para consultar un reembolso escríbenos. Tu saldo pendiente es de $150.000, también puedes llamar al 310 444 9876 o usar NIT 900.123.456-7.", "op-1", ""); err != nil {
		t.Fatal(err)
	}

	if err := f.hd.Release(ctx, f.opID, f.conv, ""); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().Add(time.Second)
	if _, err := f.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}

	drafts := f.drafts()
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	combined := drafts[0].Title + "\n" + drafts[0].MetaJSON + "\n" + drafts[0].ChunkText
	forbidden := []string{
		"ana.garcia@example.com",
		"300 555 1234",
		"+57 300",
		"1.020.304.050",
		"310 444 9876",
		"900.123.456-7",
		"450.000",
		"150.000",
	}
	for _, secret := range forbidden {
		if strings.Contains(combined, secret) {
			t.Errorf("PII %q leaked into draft:\n%s", secret, combined)
		}
	}
}

func TestTakeoverLearning_NeverPublishedAutomatically(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-5")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	f.addUserMsg("u1", "How do I care for alpaca wool?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Hand wash alpaca wool in cold water with mild soap.", "op-1", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.hd.Release(ctx, f.opID, f.conv, ""); err != nil {
		t.Fatal(err)
	}
	f.now = time.Now().Add(time.Second)
	if _, err := f.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}

	drafts := f.drafts()
	if len(drafts) != 1 {
		t.Fatalf("drafts = %d, want 1", len(drafts))
	}
	if drafts[0].Status != string(rag.StatusDraft) {
		t.Fatalf("draft status = %q, want draft", drafts[0].Status)
	}

	// Studio/owner listing sees the draft with source=takeover.
	docs, err := f.ragDB.Documents(ctx, f.opID)
	if err != nil {
		t.Fatal(err)
	}
	if len(docs) != 1 || docs[0].Status != rag.StatusDraft || docs[0].Source != rag.SourceTakeover {
		t.Fatalf("rag.Documents = %+v, want 1 draft with source=takeover", docs)
	}

	// Prompts (RAG Search and Read) MUST NOT see the draft before studio publish.
	pubID := core.Identity{
		Tenant: f.tenant, Profile: "public", ProfileKind: core.ProfilePublic,
		Principal: "cust-1", Trust: core.TrustCustomer, Origin: core.OriginDirect,
	}
	hits, err := f.ragDB.Search(ctx, pubID, "alpaca wool cold water", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 0 {
		t.Fatalf("unpublished draft reached RAG Search: %+v", hits)
	}
	if _, err := f.ragDB.Read(ctx, pubID, drafts[0].ChunkID); !errors.Is(err, rag.ErrNotFound) {
		t.Fatalf("unpublished draft Read err = %v, want rag.ErrNotFound", err)
	}

	// Control check: once a studio user publishes (status='ready'), Search finds it
	// and preserves untrusted provenance.
	if _, err := f.db.ExecContext(ctx, `UPDATE kb_documents SET status = 'ready' WHERE id = ?`, drafts[0].ID); err != nil {
		t.Fatal(err)
	}
	hits, err = f.ragDB.Search(ctx, pubID, "alpaca wool cold water", 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Trust != core.TrustUntrusted {
		t.Fatalf("published draft Search = %+v, want 1 untrusted hit", hits)
	}
}

func TestTakeoverLearning_TenantIsolation(t *testing.T) {
	ctx := context.Background()
	fa := newTakeoverFixture(t, "tenant-alpha")
	fb := newTakeoverFixture(t, "tenant-beta")

	// Direct cross-tenant handler call must fail closed.
	h, err := scheduler.TakeoverLearningHandler(scheduler.TakeoverLearningConfig{
		DB:     fa.db,
		Tenant: fa.tenant,
		Audit:  fa.aud,
		Events: fa.events,
	})
	if err != nil {
		t.Fatal(err)
	}
	wrongID := core.Identity{Tenant: fb.tenant, Profile: "public", Origin: core.OriginJob}
	if err := h(ctx, wrongID, scheduler.Job{Kind: scheduler.KindTakeoverLearning, Payload: []byte(`{"conversation":"c1","started_at":1,"released_at":2}`)}); !errors.Is(err, core.ErrInvalidIdentity) {
		t.Fatalf("cross-tenant handler err = %v, want ErrInvalidIdentity", err)
	}

	// Handoff release in tenant-alpha must only create drafts in tenant-alpha, never tenant-beta.
	if _, err := fa.hd.Start(ctx, fa.opID, fa.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	fa.addUserMsg("u1", "What are alpha store hours?", time.Now())
	if err := fa.hd.Reply(ctx, fa.opID, fa.conv, "Alpha store is open 9am to 6pm.", "op-1", ""); err != nil {
		t.Fatal(err)
	}
	if err := fa.hd.Release(ctx, fa.opID, fa.conv, ""); err != nil {
		t.Fatal(err)
	}
	fa.now = time.Now().Add(time.Second)
	if _, err := fa.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	if len(fa.drafts()) != 1 {
		t.Fatalf("tenant-alpha drafts = %d, want 1", len(fa.drafts()))
	}
	if len(fb.drafts()) != 0 {
		t.Fatalf("tenant-beta drafts = %d, want 0", len(fb.drafts()))
	}
}

func TestTakeoverLearning_IdempotentOnJobRetry(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-6")

	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	f.addUserMsg("u1", "Do you ship internationally?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Yes, we ship worldwide via DHL.", "op-1", ""); err != nil {
		t.Fatal(err)
	}
	f.addUserMsg("u2", "How long does customs take?", time.Now())
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Customs usually takes 3 to 5 business days.", "op-2", ""); err != nil {
		t.Fatal(err)
	}
	if err := f.hd.Release(ctx, f.opID, f.conv, ""); err != nil {
		t.Fatal(err)
	}

	// Read the enqueued job payload so we can invoke the handler directly on retry.
	var rawPayload string
	if err := f.db.QueryRowContext(ctx, `SELECT payload_json FROM jobs WHERE kind = ?`, scheduler.KindTakeoverLearning).Scan(&rawPayload); err != nil {
		t.Fatal(err)
	}
	var env struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal([]byte(rawPayload), &env); err != nil {
		t.Fatal(err)
	}

	f.now = time.Now().Add(time.Second)
	if _, err := f.sched.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	firstDrafts := f.drafts()
	if len(firstDrafts) != 2 {
		t.Fatalf("first run drafts = %d, want 2", len(firstDrafts))
	}
	evCountBeforeRetry := len(f.gotEvs)

	// Simulate studio publishing the first draft before a job retry.
	if _, err := f.db.ExecContext(ctx, `UPDATE kb_documents SET status = 'ready' WHERE id = ?`, firstDrafts[0].ID); err != nil {
		t.Fatal(err)
	}

	// Retry the exact same job payload.
	h, err := scheduler.TakeoverLearningHandler(scheduler.TakeoverLearningConfig{
		DB:     f.db,
		Tenant: f.tenant,
		Audit:  f.aud,
		Events: f.events,
		Now:    func() time.Time { return f.now },
	})
	if err != nil {
		t.Fatal(err)
	}
	jobID := core.Identity{Tenant: f.tenant, Profile: "public", Trust: core.TrustUntrusted, Origin: core.OriginJob}
	if err := h(ctx, jobID, scheduler.Job{ID: "retry-1", Kind: scheduler.KindTakeoverLearning, Payload: env.Data}); err != nil {
		t.Fatalf("retry handler failed: %v", err)
	}

	afterRetry := f.drafts()
	if len(afterRetry) != 2 {
		t.Fatalf("after retry drafts = %d, want 2", len(afterRetry))
	}
	if len(f.gotEvs) != evCountBeforeRetry {
		t.Fatalf("retry emitted %d new events, want 0", len(f.gotEvs)-evCountBeforeRetry)
	}
	// Published draft must NOT be reverted to draft on retry.
	if afterRetry[0].Status != string(rag.StatusReady) {
		t.Fatalf("published draft status reverted to %q on retry", afterRetry[0].Status)
	}
}

func TestTakeoverLearning_RedactsCardsMobilesAndBareIDs(t *testing.T) {
	cases := []struct{ in, forbidden string }{
		{"Mi tarjeta es 4111 1111 1111 1111 gracias", "4111"},
		{"Tarjeta 4111-1111-1111-1111", "4111"},
		{"Escríbeme al 3005551234 por favor", "3005551234"},
		{"La empresa es 900123456-7 y vende", "900123456"},
		{"Mi documento 1020304050 está registrado", "1020304050"},
		{"Para el 1020304050 revisamos", "1020304050"},
		{"NIT 900.123.456-7 listo", "900.123.456"},
	}
	for _, c := range cases {
		got := scheduler.RedactTakeoverPII(c.in)
		if strings.Contains(got, c.forbidden) {
			t.Errorf("RedactTakeoverPII(%q) = %q, still contains %q", c.in, got, c.forbidden)
		}
	}
	if got := scheduler.RedactTakeoverPII("4111 1111 1111 1111"); got != "[CARD]" {
		t.Errorf("card = %q, want [CARD]", got)
	}
	if got := scheduler.RedactTakeoverPII("3005551234"); got != "[NUMBER]" {
		t.Errorf("mobile = %q, want [NUMBER]", got)
	}
	if got := scheduler.RedactTakeoverPII("900123456-7"); got != "[DOC_ID]" {
		t.Errorf("nit = %q, want [DOC_ID]", got)
	}
	// General prices without a person cue are business knowledge and stay.
	if got := scheduler.RedactTakeoverPII("El plan básico cuesta $49.000 COP al mes y el envío $15000"); !strings.Contains(got, "$49.000 COP") || !strings.Contains(got, "$15000") {
		t.Errorf("general price was stripped: %q", got)
	}
}

func TestTakeoverLearning_OperatorReplyUsesRealHandoffIDs(t *testing.T) {
	ctx := context.Background()
	f := newTakeoverFixture(t, "shop-tl-ids")
	if _, err := f.hd.Start(ctx, f.opID, f.conv, handoff.Request, ""); err != nil {
		t.Fatal(err)
	}
	if err := f.hd.Reply(ctx, f.opID, f.conv, "Respuesta humana", "k1", ""); err != nil {
		t.Fatal(err)
	}
	var id, turnErr string
	if err := f.db.QueryRow(`SELECT m.id, IFNULL(t.error,'') FROM messages m LEFT JOIN turns t ON t.id = m.turn_id
		WHERE m.conversation_id = ? AND m.role = 'assistant'`, string(f.conv)).Scan(&id, &turnErr); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(id, "handoff:") || turnErr != "handoff" {
		t.Fatalf("real Reply row id=%q turn error=%q; isOperatorReply needs handoff: prefix and handoff turn", id, turnErr)
	}
}

func TestTakeoverLearning_UnregisteredKindFailsClosed(t *testing.T) {
	ctx := context.Background()
	s, env := newSched(t, nil)
	tx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.EnqueueTakeoverLearningTx(ctx, tx, "conv-x", "owner", 1000, 2000); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	*env.clock = env.clock.Add(time.Hour)
	if _, err := s.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	var attempts int
	if err := env.db.QueryRow(`SELECT state, attempts FROM jobs WHERE kind = ?`, scheduler.KindTakeoverLearning).Scan(&state, &attempts); err != nil {
		t.Fatal(err)
	}
	if state != "dead" || attempts != 1 {
		t.Fatalf("unregistered kind job state=%q attempts=%d, want dead after 1 attempt", state, attempts)
	}
}

func TestTakeoverLearning_PermanentFailureHandlerParksJob(t *testing.T) {
	ctx := context.Background()
	s, env := newSched(t, nil)
	s.Register(scheduler.KindTakeoverLearning, scheduler.PermanentFailureHandler(errors.New("boom")))
	tx, err := env.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := scheduler.EnqueueTakeoverLearningTx(ctx, tx, "conv-y", "owner", 1000, 2000); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	*env.clock = env.clock.Add(time.Hour)
	if _, err := s.RunDue(ctx); err != nil {
		t.Fatal(err)
	}
	var state string
	if err := env.db.QueryRow(`SELECT state FROM jobs WHERE kind = ?`, scheduler.KindTakeoverLearning).Scan(&state); err != nil || state != "dead" {
		t.Fatalf("state=%q err=%v, want dead", state, err)
	}
}
