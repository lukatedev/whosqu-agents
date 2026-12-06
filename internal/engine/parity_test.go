package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/ledger"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestParity_RetentionDaysPurgesOldDataAndFiles(t *testing.T) {
	if _, err := ParseRuntime([]byte("retention_days: -1\n")); err == nil {
		t.Fatal("negative retention_days accepted")
	}
	parsed, err := ParseRuntime([]byte("retention_days: 30\n"))
	if err != nil || parsed.RetentionDays != 30 {
		t.Fatalf("ParseRuntime retention_days: %+v err=%v", parsed, err)
	}

	_, rt := p8Runtime(t, p8Routes+"retention_days: 30\n", nil)
	ctx := t.Context()

	// Scheduled retention job must be registered when retention_days > 0.
	var cronSpec string
	if err := rt.db.QueryRowContext(ctx, `SELECT cron FROM jobs WHERE kind = ? AND id LIKE 'system:%'`, scheduler.KindRetention).Scan(&cronSpec); err != nil || cronSpec != "30 3 * * *" {
		t.Fatalf("expected system retention job with cron '30 3 * * *', got %q err=%v", cronSpec, err)
	}

	now := time.Now().UTC()
	oldMS := now.AddDate(0, 0, -45).UnixMilli()
	freshMS := now.AddDate(0, 0, -5).UnixMilli()

	// Seed conversation, turns (done, failed, running, waiting_approval), messages, compactions, inbox, outbox, memories.
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		  VALUES ('c1', 'fake', 'main', 'u1', 'customer', 'p1', ?, ?)`, []any{oldMS, freshMS}},
		{`INSERT INTO turns (id, conversation_id, state, started_at) VALUES
		  ('t-old-done', 'c1', 'done', ?),
		  ('t-old-fail', 'c1', 'failed', ?),
		  ('t-old-run', 'c1', 'running', ?),
		  ('t-old-wait', 'c1', 'waiting_approval', ?),
		  ('t-fresh-done', 'c1', 'done', ?)`, []any{oldMS, oldMS, oldMS, oldMS, freshMS}},
		{`INSERT INTO messages (id, conversation_id, turn_id, role, parts_json, created_at) VALUES
		  ('m-old-done', 'c1', 't-old-done', 'user', '[{"text":"old"}]', ?),
		  ('m-old-run', 'c1', 't-old-run', 'user', '[{"text":"running"}]', ?),
		  ('m-old-wait', 'c1', 't-old-wait', 'user', '[{"text":"waiting"}]', ?),
		  ('m-fresh', 'c1', 't-fresh-done', 'user', '[{"text":"fresh"}]', ?)`, []any{oldMS, oldMS, oldMS, freshMS}},
		{`INSERT INTO compactions (id, conversation_id, version, from_seq, to_seq, summary, model, created_at) VALUES
		  ('cmp-old', 'c1', 1, 1, 2, 'old', 'm', ?),
		  ('cmp-fresh', 'c1', 2, 3, 4, 'fresh', 'm', ?)`, []any{oldMS, freshMS}},
		{`INSERT INTO inbox (id, channel, account, platform_id, payload_json, state, received_at) VALUES
		  ('in-old-done', 'fake', 'main', 'p1', '{}', 'done', ?),
		  ('in-old-dead', 'fake', 'main', 'p2', '{}', 'dead', ?),
		  ('in-old-pend', 'fake', 'main', 'p3', '{}', 'pending', ?),
		  ('in-fresh-done', 'fake', 'main', 'p4', '{}', 'done', ?)`, []any{oldMS, oldMS, oldMS, freshMS}},
		{`INSERT INTO outbox (idempotency_key, channel, account, chat_id, payload_json, state, created_at) VALUES
		  ('out-old-sent', 'fake', 'main', 'u1', '{}', 'sent', ?),
		  ('out-old-dead', 'fake', 'main', 'u1', '{}', 'dead', ?),
		  ('out-old-pend', 'fake', 'main', 'u1', '{}', 'pending', ?),
		  ('out-fresh-sent', 'fake', 'main', 'u1', '{}', 'sent', ?)`, []any{oldMS, oldMS, oldMS, freshMS}},
		{`INSERT INTO memories (id, owner_profile, content, title, provenance, valid_from, created_at, updated_at) VALUES
		  ('mem-old', 'owner', 'keep semantic memory', 'note', 'owner', ?, ?, ?)`, []any{oldMS, oldMS, oldMS}},
	} {
		if _, err := rt.db.ExecContext(ctx, q.sql, q.args...); err != nil {
			t.Fatalf("seed %s: %v", q.sql, err)
		}
	}

	// Seed received files under files/in.
	inDir := filepath.Join(rt.dir, "files", "in", "sub")
	if err := os.MkdirAll(inDir, 0o700); err != nil {
		t.Fatal(err)
	}
	oldFile := filepath.Join(inDir, "old.bin")
	freshFile := filepath.Join(inDir, "fresh.bin")
	if err := os.WriteFile(oldFile, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(freshFile, []byte("fresh"), 0o600); err != nil {
		t.Fatal(err)
	}
	oldTime := now.AddDate(0, 0, -45)
	if err := os.Chtimes(oldFile, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	if err := Retain(ctx, rt.db, rt.dir, now.AddDate(0, 0, -30)); err != nil {
		t.Fatalf("Retain: %v", err)
	}

	checkIDs := func(table, col string, want []string) {
		t.Helper()
		rows, err := rt.db.QueryContext(ctx, "SELECT "+col+" FROM "+table+" ORDER BY "+col)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var got []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			got = append(got, id)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s.%s = %v, want %v", table, col, got, want)
		}
	}

	checkIDs("turns", "id", []string{"t-fresh-done", "t-old-run", "t-old-wait"})
	checkIDs("messages", "id", []string{"m-fresh", "m-old-run", "m-old-wait"})
	checkIDs("compactions", "id", []string{"cmp-fresh"})
	checkIDs("inbox", "id", []string{"in-fresh-done", "in-old-pend"})
	checkIDs("outbox", "idempotency_key", []string{"out-fresh-sent", "out-old-pend"})
	checkIDs("memories", "id", []string{"mem-old"})

	if _, err := os.Stat(oldFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired received file not removed: %v", err)
	}
	if _, err := os.Stat(freshFile); err != nil {
		t.Fatalf("fresh received file removed: %v", err)
	}
}

const parityAgent = `name: Test Shop
timezone: UTC
plan: development
profiles:
  customer:
    kind: public
    channels: [fake, cloudapi]
    models: [fake/model]
  owner:
    kind: owner
    channels: [fake, cloudapi]
    models: [fake/model]
`

func parityRuntime(t *testing.T, conf string, configure func(*Options)) (*Engine, *runtime) {
	t.Helper()
	home, id := setupEngineFixture(t, parityAgent, conf)
	opts := Options{Home: home, Offline: true}
	if configure != nil {
		configure(&opts)
	}
	e, err := New(t.Context(), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := e.Close(); err != nil {
			t.Error(err)
		}
	})
	rt, release, err := e.acquireRuntime(t.Context(), id)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(release)
	return e, rt
}

func TestParity_OptOutKeywordsAndProactiveTemplateBlocking(t *testing.T) {
	// Config validation checks.
	for name, bad := range map[string]string{
		"opt_out without enabled": "consent:\n  version: v1\n  opt_out: [baja]\n",
		"opt_in without enabled":  "consent:\n  version: v1\n  opt_in: [alta]\n",
		"overlap":                 "consent:\n  enabled: true\n  version: v1\n  opt_out: [parar]\n  opt_in: [Parar!]\n",
		"punctuation only":        "consent:\n  enabled: true\n  version: v1\n  opt_out: [\"!!!\"]\n",
	} {
		if _, err := ParseRuntime([]byte(bad)); err == nil {
			t.Errorf("%s: accepted invalid config", name)
		}
	}

	rtCfgYAML := p8Routes + `consent:
  enabled: true
  version: v1
  accept: [acepto]
  opt_out: ["Cancelar suscripción", parar]
  opt_in: [volver]
`
	e, rt := parityRuntime(t, rtCfgYAML, nil)
	ctx := t.Context()

	// Verify normalization.
	if !slices.Equal(rt.rtCfg.Consent.OptOut, []string{"cancelar suscripcion", "parar"}) ||
		!slices.Equal(rt.rtCfg.Consent.OptIn, []string{"volver"}) {
		t.Fatalf("normalized keywords: out=%v in=%v", rt.rtCfg.Consent.OptOut, rt.rtCfg.Consent.OptIn)
	}

	// Simulate customer on cloudapi so template & proactive sends map to the same contact.
	mkMsg := func(pid, text string) core.InboundMessage {
		return core.InboundMessage{
			PlatformID: pid, Channel: cloudapi.Kind, Account: "main",
			ChatID: "573001112233", SenderID: "573001112233", Text: text,
		}
	}
	deliver := func(pid, text string) {
		t.Helper()
		m := mkMsg(pid, text)
		if _, err := rt.inbox.Put(ctx, m); err != nil {
			t.Fatal(err)
		}
		items, err := rt.inbox.Claim(ctx, 1, time.Minute)
		if err != nil || len(items) != 1 {
			t.Fatalf("claim %s: %v %v", pid, items, err)
		}
		if retry, err := rt.handleWithIDs(ctx, items[0], []string{items[0].ID}); retry || err != nil {
			t.Fatalf("handle %s: retry=%v err=%v", pid, retry, err)
		}
		if err := rt.inbox.Done(ctx, items[0].ID); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Accept consent.
	deliver("m1", "¡Acepto!")
	contact, err := rt.router.Find(ctx, cloudapi.Kind, "573001112233")
	if err != nil {
		t.Fatal(err)
	}
	if ok, err := MayContact(ctx, rt.rtCfg, rt.router, contact); err != nil || !ok {
		t.Fatalf("consented contact MayContact=%v err=%v", ok, err)
	}

	// 2. Contact opts out with accented/punctuated keyword.
	deliver("m2", "¡Cancelar suscripción!")
	if ok, err := MayContact(ctx, rt.rtCfg, rt.router, contact); err != nil || ok {
		t.Fatalf("opted-out contact MayContact=%v err=%v", ok, err)
	}
	// Confirmation reply mentions VOLVER.
	var confirmText string
	if err := rt.db.QueryRowContext(ctx, `SELECT payload_json FROM outbox WHERE idempotency_key LIKE 'optout:%'`).Scan(&confirmText); err != nil {
		t.Fatalf("missing optout confirmation: %v", err)
	}
	if !strings.Contains(confirmText, "VOLVER") {
		t.Fatalf("optout confirmation did not mention VOLVER: %s", confirmText)
	}
	// Privacy ledger recorded opt_out without raw phone number.
	entries, err := ledger.Read(ledger.Path(e.Home()))
	if err != nil || len(entries) != 1 || entries[0].Kind != ledger.OptOut || !entries[0].Matches(contact, nil) {
		t.Fatalf("ledger entries after opt-out: %+v err=%v", entries, err)
	}
	rawLedger, _ := os.ReadFile(ledger.Path(e.Home()))
	if strings.Contains(string(rawLedger), "573001112233") {
		t.Fatal("privacy ledger leaked phone number")
	}

	// 3. Subsequent message from opted-out contact is silenced and redacted in inbox.
	deliver("m3", "secret message while opted out")
	var leaked int
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM inbox WHERE payload_json LIKE '%secret message%'`).Scan(&leaked); err != nil || leaked != 0 {
		t.Fatalf("opted-out inbox text was not redacted: count=%d err=%v", leaked, err)
	}
	var turns int
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM turns`).Scan(&turns); err != nil || turns != 0 {
		t.Fatalf("opted-out contact opened a turn: %d err=%v", turns, err)
	}

	// 4. Ley 1581: opted-out contacts NEVER receive proactive or template messages.
	if _, err := e.EnqueueTemplate(ctx, rt.tenant, "main", "573001112233", "tpl-1", core.Template{Name: "order_ready", Language: "es_CO"}); !errors.Is(err, ErrOptedOut) {
		t.Fatalf("EnqueueTemplate allowed opted-out contact: err=%v", err)
	}
	optIn := assemble.ConsentOptIn{Tenant: rt.tenant, Version: rt.rtCfg.Consent.Version}
	if ok, err := optIn.TemplateOptIn(ctx, rt.db, cloudapi.OptInQuery{Tenant: rt.tenant, Account: "main", ChatID: "573001112233"}); err != nil || ok {
		t.Fatalf("ConsentOptIn allowed opted-out contact: ok=%v err=%v", ok, err)
	}
	// Proactive send_message blocked.
	ownerID := core.Identity{Tenant: rt.tenant, Profile: "owner", ProfileKind: core.ProfileOwner, Principal: "boss", Trust: core.TrustOwner, Origin: core.OriginDirect}
	if err := rt.send(ctx, ownerID, core.OutboundMessage{
		TenantID: rt.tenant, IdempotencyKey: "send_message:k1",
		Channel: cloudapi.Kind, Account: "main", ChatID: "573001112233", Text: "promo",
	}); !errors.Is(err, ErrOptedOut) {
		t.Fatalf("proactive send_message allowed opted-out contact: err=%v", err)
	}
	// Scheduled job delivery blocked.
	jobID := core.Identity{Tenant: rt.tenant, Profile: "owner", ProfileKind: core.ProfileOwner, Principal: "job:daily", Trust: core.TrustOwner, Origin: core.OriginJob}
	if err := rt.send(ctx, jobID, core.OutboundMessage{
		TenantID: rt.tenant, IdempotencyKey: "job:daily:1",
		Channel: cloudapi.Kind, Account: "main", ChatID: "573001112233", Text: "digest",
	}); !errors.Is(err, ErrOptedOut) {
		t.Fatalf("scheduled job message allowed opted-out contact: err=%v", err)
	}
	// Scheduled reminder skipped silently (audited, not enqueued).
	convID, err := rt.sessions.Conversation(ctx, mkMsg("m-conv", "hi"), "customer", contact)
	if err != nil {
		t.Fatal(err)
	}
	var outboxBefore int
	_ = rt.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox`).Scan(&outboxBefore)
	remID := core.Identity{Tenant: rt.tenant, Profile: "customer", ProfileKind: core.ProfilePublic, Principal: contact, Trust: core.TrustCustomer, Origin: core.OriginJob, Conversation: convID}
	if err := rt.runReminderJob(ctx, remID, scheduler.Job{ID: "r1", Payload: []byte(`{"message":"dont send"}`), NextRun: time.Now()}); err != nil {
		t.Fatalf("runReminderJob for opted-out contact returned error: %v", err)
	}
	var outboxAfter int
	_ = rt.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox`).Scan(&outboxAfter)
	if outboxAfter != outboxBefore {
		t.Fatalf("reminder was enqueued for opted-out contact (%d -> %d)", outboxBefore, outboxAfter)
	}

	// 5. Contact opts back in -> templates and MayContact allowed again.
	deliver("m4", "volver")
	if ok, err := MayContact(ctx, rt.rtCfg, rt.router, contact); err != nil || !ok {
		t.Fatalf("re-opted-in contact MayContact=%v err=%v", ok, err)
	}
	if _, err := e.EnqueueTemplate(ctx, rt.tenant, "main", "573001112233", "tpl-2", core.Template{Name: "order_ready", Language: "es_CO"}); err != nil {
		t.Fatalf("EnqueueTemplate failed after opt-in: %v", err)
	}
	entries, err = ledger.Read(ledger.Path(e.Home()))
	if err != nil || len(entries) != 2 || entries[1].Kind != ledger.OptIn {
		t.Fatalf("ledger entries after opt-in: %+v err=%v", entries, err)
	}
}

func TestParity_HandoffConfigAndKeywordFlow(t *testing.T) {
	if _, err := ParseRuntime([]byte("handoff:\n  keywords: [asesor]\n")); err == nil {
		t.Fatal("handoff keywords without enabled: true accepted")
	}
	if _, err := ParseRuntime([]byte("handoff:\n  enabled: true\n  keywords: [\"???\"]\n")); err == nil {
		t.Fatal("punctuation-only handoff keyword accepted")
	}
	def, err := ParseRuntime([]byte("handoff:\n  enabled: true\n"))
	if err != nil || len(def.Handoff.Keywords) != len(DefaultHandoffKeywords) {
		t.Fatalf("default handoff keywords: %+v err=%v", def.Handoff, err)
	}

	replyFn := func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model:   "fake/model",
			Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "bot reply"}}},
		}, nil
	}

	// 1. Disabled by default: "asesor" reaches the model.
	t.Run("disabled by default", func(t *testing.T) {
		gwLocal := extfake.NewGateway()
		gwLocal.GenerateFn = replyFn
		_, rt := parityRuntime(t, p8Routes, func(o *Options) { o.Gateway = gwLocal })
		ctx := t.Context()
		if retry, err := rt.handle(ctx, bus.Item{ID: "i1", Message: p8Message("asesor")}); retry || err != nil {
			t.Fatalf("handle: retry=%v err=%v", retry, err)
		}
		if len(gwLocal.GenerateCalls()) != 1 {
			t.Fatalf("expected model call when handoff disabled, got %d", len(gwLocal.GenerateCalls()))
		}
	})

	// 2. Enabled with custom keyword: triggers handoff, alerts operator, pauses model, resumes on release.
	t.Run("enabled keyword takeover and release", func(t *testing.T) {
		gwLocal := extfake.NewGateway()
		gwLocal.GenerateFn = replyFn
		conf := p8Routes + `alerts:
  destinations:
    - {channel: fake, account: main, chat: boss}
handoff:
  enabled: true
  keywords: ["Asesoría", "hablar con alguien"]
`
		_, rt := parityRuntime(t, conf, func(o *Options) { o.Gateway = gwLocal })
		ctx := t.Context()

		if !slices.Equal(rt.rtCfg.Handoff.Keywords, []string{"asesoria", "hablar con alguien"}) {
			t.Fatalf("normalized handoff keywords: %v", rt.rtCfg.Handoff.Keywords)
		}

		// Trigger handoff with accented/punctuated keyword.
		if retry, err := rt.handle(ctx, bus.Item{ID: "h1", Message: p8Message("¡Asesoría!")}); retry || err != nil {
			t.Fatalf("handoff trigger: retry=%v err=%v", retry, err)
		}
		if len(gwLocal.GenerateCalls()) != 0 {
			t.Fatalf("model called on handoff keyword: %d", len(gwLocal.GenerateCalls()))
		}
		// Operator alert and customer confirmation must both be queued.
		var alertPayload, replyPayload string
		if err := rt.db.QueryRowContext(ctx, `SELECT payload_json FROM outbox WHERE idempotency_key LIKE ?`, outbox.AlertPrefix+"handoff:h1%").Scan(&alertPayload); err != nil {
			t.Fatalf("missing operator handoff alert: %v", err)
		}
		if !strings.Contains(alertPayload, "whosqu handoff reply shop ") {
			t.Fatalf("operator alert missing HandoffHelp: %s", alertPayload)
		}
		if err := rt.db.QueryRowContext(ctx, `SELECT payload_json FROM outbox WHERE idempotency_key = 'handoff:h1'`).Scan(&replyPayload); err != nil {
			t.Fatalf("missing customer handoff confirmation: %v", err)
		}
		if !strings.Contains(replyPayload, textHandoff) {
			t.Fatalf("unexpected handoff reply: %s", replyPayload)
		}

		list, err := rt.handoff.List(ctx)
		if err != nil || len(list) != 1 || list[0].Cause != handoff.Request {
			t.Fatalf("active handoffs: %+v err=%v", list, err)
		}
		convID := list[0].Conversation

		// Follow-up message while handoff is active is stored in transcript, without calling model.
		if retry, err := rt.handle(ctx, bus.Item{ID: "h2", Message: p8Message("mi pedido sigue pendiente")}); retry || err != nil {
			t.Fatalf("active handoff message: retry=%v err=%v", retry, err)
		}
		if len(gwLocal.GenerateCalls()) != 0 {
			t.Fatalf("model called during active handoff: %d", len(gwLocal.GenerateCalls()))
		}
		var stored int
		if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM messages WHERE conversation_id = ? AND parts_json LIKE '%mi pedido sigue pendiente%'`, string(convID)).Scan(&stored); err != nil || stored != 1 {
			t.Fatalf("follow-up message not saved in transcript: %d err=%v", stored, err)
		}

		// Operator replies and releases handoff.
		op := core.Identity{Tenant: rt.tenant, Profile: "owner", ProfileKind: core.ProfileOwner, Principal: "operator", Trust: core.TrustOwner, Origin: core.OriginAdmin}
		if err := rt.handoff.Reply(ctx, op, convID, "Ya reviso su pedido", "op-1", ""); err != nil {
			t.Fatalf("handoff reply: %v", err)
		}
		if err := rt.handoff.Release(ctx, op, convID, ""); err != nil {
			t.Fatalf("handoff release: %v", err)
		}

		// After release, next message reaches the model again.
		if retry, err := rt.handle(ctx, bus.Item{ID: "h3", Message: p8Message("gracias")}); retry || err != nil {
			t.Fatalf("post-release message: retry=%v err=%v", retry, err)
		}
		if len(gwLocal.GenerateCalls()) != 1 {
			t.Fatalf("model not called after handoff release: %d", len(gwLocal.GenerateCalls()))
		}
	})
}

type priceTestProvider struct{}

func (priceTestProvider) Name() string { return "custom" }
func (priceTestProvider) Generate(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	return ext.ModelResponse{
		Model:   req.Models[0],
		Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "priced ok"}}},
		Usage:   core.Usage{InputTokens: 1_000, CachedTokens: 200, OutputTokens: 500},
	}, nil
}

type priceTestFactory struct{}

func (priceTestFactory) Kind() string { return "custom" }
func (priceTestFactory) New(context.Context, ext.ProviderConfig) (ext.Provider, error) {
	return priceTestProvider{}, nil
}

func TestParity_PricesOverrideAndCustomModelWiring(t *testing.T) {
	for name, bad := range map[string]string{
		"bad model ref":  "prices:\n  noslash: {input: 1, output: 2}\n",
		"negative rate":  "prices:\n  custom/m: {input: -1, output: 2}\n",
		"excessive rate": "prices:\n  custom/m: {input: 2000000, output: 2}\n",
		"cached > input": "prices:\n  custom/m: {input: 1, cached: 2, output: 3}\n",
	} {
		if _, err := ParseRuntime([]byte(bad)); err == nil {
			t.Errorf("%s: accepted invalid prices", name)
		}
	}

	rtCfg, err := ParseRuntime([]byte(`prices:
  gemini/gemini-2.5-flash: {input: 1.5, cached: 0.25, output: 4}
  custom/tiny: {input: 2, cached: 0.5, output: 10}
  openai/custom-model: {input: 3, output: 6}
`))
	if err != nil {
		t.Fatal(err)
	}
	merged := rtCfg.MergedPrices()
	if got := merged["gemini/gemini-2.5-flash"]; got.Input != 1_500_000 || got.CachedInput != 250_000 || got.Output != 4_000_000 || got.Search != 35_000 || got.Date != gateway.DefaultPriceDate {
		t.Fatalf("overridden default model price: %+v", got)
	}
	if got := merged["custom/tiny"]; got.Input != 2_000_000 || got.CachedInput != 500_000 || got.Output != 10_000_000 || got.Date != gateway.DefaultPriceDate {
		t.Fatalf("custom model price: %+v", got)
	}
	if got := merged["openai/custom-model"]; got.Search != 10_000 {
		t.Fatalf("openai default search price not applied: %+v", got)
	}

	// End-to-end Engine.Ask using custom/tiny whose price exists ONLY via runtime.yaml prices.
	agentYAML := `name: Price Shop
timezone: UTC
plan: development
profiles:
  owner:
    kind: owner
    models: [custom/tiny]
`
	runtimeYAML := `providers:
  custom:
    kind: custom
    secretref: CUSTOM_KEY
prices:
  custom/tiny:
    input: 2
    cached: 0.5
    output: 10
`
	home, tid := setupEngineFixture(t, agentYAML, runtimeYAML)
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret(tid, "CUSTOM_KEY", "synthetic-secret")

	e, err := New(t.Context(), Options{
		Home:              home,
		Offline:           true,
		Secrets:           resolver,
		ProviderFactories: []ext.ProviderFactory{priceTestFactory{}},
	})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()

	res, err := e.Ask(t.Context(), tid, "owner", "boss", "hello")
	if err != nil {
		t.Fatalf("Ask with custom prices failed: %v", err)
	}
	if res.Reply != "priced ok" {
		t.Fatalf("reply = %q", res.Reply)
	}
	// Expected cost: (800 * 2_000_000 + 200 * 500_000 + 500 * 10_000_000) / 1_000_000 = 1600 + 100 + 5000 = 6700 micro-USD.
	if res.CostMicroUSD != 6700 {
		t.Fatalf("cost_micro_usd = %d, want 6700", res.CostMicroUSD)
	}
}
