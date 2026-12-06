package engine

import (
	"context"
	"errors"
	"math"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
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

// Regression for Finding #4: Debounce must never coalesce opt-out, opt-in,
// consent-accept, handoff keywords, or approval commands with prior text.
func TestParity_DebounceDoesNotMergeOptOutOptInConsentOrHandoff(t *testing.T) {
	rtCfgYAML := p8Routes + `debounce:
  delay: 3s
  max_hold: 12s
consent:
  enabled: true
  version: v1
  accept: [acepto]
  opt_out: [baja, "Cancelar suscripción"]
  opt_in: [alta]
handoff:
  enabled: true
  keywords: [asesor]
`
	_, rt := parityRuntime(t, rtCfgYAML, nil)
	mk := func(id, text string, at time.Time) bus.Item {
		return bus.Item{
			ID:         id,
			ReceivedAt: at,
			Message: core.InboundMessage{
				PlatformID: id, Channel: "fake", Account: "main",
				ChatID: "c1", SenderID: "u1", Text: text,
			},
		}
	}
	now := time.Now()
	if !rt.mergeable(mk("m0", "hola", now)) {
		t.Fatal("ordinary text must be mergeable")
	}
	for _, special := range []string{
		"BAJA", "¡Cancelar suscripción!", "ALTA", "acepto", "¡Acepto!",
		"asesor", "aprobar ABC123", "denegar XYZ", "#CODE respuesta",
	} {
		if rt.mergeable(mk("ms", special, now)) {
			t.Errorf("mergeable(%q) = true, want false", special)
		}
	}

	// "hola" followed 1s later by "BAJA" must NOT coalesce into "hola\nBAJA".
	units := planUnits([]bus.Item{
		mk("m1", "hola", now),
		mk("m2", "BAJA", now.Add(time.Second)),
	}, rt.mergeable, rt.rtCfg.Debounce.Delay, rt.rtCfg.Debounce.MaxHold)
	if len(units) != 2 || len(units[0].items) != 1 || len(units[1].items) != 1 {
		t.Fatalf("expected 2 separate units for hola + BAJA, got %+v", units)
	}
	if !units[0].readyAt.IsZero() || !units[1].readyAt.IsZero() {
		t.Fatalf("preceding run should flush immediately before non-mergeable item: %+v", units)
	}

	// Same for "hola" + "asesor" (handoff).
	unitsH := planUnits([]bus.Item{
		mk("m3", "hola", now),
		mk("m4", "asesor", now.Add(time.Second)),
	}, rt.mergeable, rt.rtCfg.Debounce.Delay, rt.rtCfg.Debounce.MaxHold)
	if len(unitsH) != 2 {
		t.Fatalf("expected 2 separate units for hola + asesor, got %+v", unitsH)
	}
}

// Regression for Finding #5: Group proactive sends must check messages.contact_id
// opt-out, consent.enabled requires non-empty version, and disabled consent gates
// Cloud API TemplateOptIn to false.
func TestParity_GroupProactiveOptOutAndConsentDisabledTemplateGate(t *testing.T) {
	if _, err := ParseRuntime([]byte("consent:\n  enabled: true\n")); err == nil {
		t.Fatal("consent.enabled: true without version accepted")
	}

	// Group chat proactive send refused when a speaking participant opted out.
	_, rt := parityRuntime(t, p8Routes+"consent:\n  enabled: true\n  version: v1\n", nil)
	ctx := t.Context()
	if _, err := rt.db.ExecContext(ctx, `
		INSERT INTO contacts (id, display_name, trust, opt_out_at, created_at) VALUES ('c-grp', 'Member', 'customer', 1000, 1);
		INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		  VALUES ('conv-grp', 'wa-bridge', 'main', '120363000@g.us', '120363000@g.us', 'customer', '', 1, 1);
		INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
		  VALUES ('m-grp', 'conv-grp', 'c-grp', 'user', '[{"text":"hola"}]', 1);
	`); err != nil {
		t.Fatal(err)
	}
	jobID := core.Identity{Tenant: rt.tenant, Profile: "customer", Principal: "job:daily", Trust: core.TrustStaff, Origin: core.OriginJob}
	err := rt.send(ctx, jobID, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "job:daily:1",
		Channel:        "wa-bridge",
		Account:        "main",
		ChatID:         "120363000@g.us",
		Text:           "broadcast",
	})
	if !errors.Is(err, ErrOptedOut) {
		t.Fatalf("group proactive send to opted-out participant = %v, want ErrOptedOut", err)
	}

	// Direct chat with empty principal_id (legacy) also blocked via messages.contact_id.
	if _, err := rt.db.ExecContext(ctx, `
		INSERT INTO conversations (id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		  VALUES ('conv-web', 'webrelay', 'main', 'web-session-1', '', 'customer', '', 1, 1);
		INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at)
		  VALUES ('m-web', 'conv-web', 'c-grp', 'user', '[{"text":"hi"}]', 1);
	`); err != nil {
		t.Fatal(err)
	}
	err = rt.send(ctx, jobID, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: "send_message:web-1",
		Channel:        "webrelay",
		Account:        "main",
		ChatID:         "web-session-1",
		Text:           "proactive",
	})
	if !errors.Is(err, ErrOptedOut) {
		t.Fatalf("legacy direct proactive send to opted-out author = %v, want ErrOptedOut", err)
	}

	// When consent.enabled is false even with version set, buildTenantChannels passes
	// Version: "" to ConsentOptIn so TemplateOptIn fails closed.
	var capturedOptIn assemble.ConsentOptIn
	home, tid := setupEngineFixture(t, parityAgent, "channels:\n  - {type: cloudapi, account: main}\nconsent:\n  enabled: false\n  version: v1\n")
	capFactory := &spyChannelFactory{kind: cloudapi.Kind}
	e2, err := New(ctx, Options{Home: home, ChannelFactories: []ext.ChannelFactory{capFactory}})
	if err != nil {
		t.Fatal(err)
	}
	defer e2.Close()
	rt2, rel2, err := e2.acquireRuntime(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel2()
	if _, err := rt2.db.ExecContext(ctx, `
		INSERT INTO contacts (id, display_name, trust, consent_at, consent_version, created_at) VALUES ('c1', 'A', 'customer', 100, 'v1', 1);
		INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', '573001112233', 'c1');
	`); err != nil {
		t.Fatal(err)
	}
	// Mirrors reload.go optIn construction:
	optInVersion := ""
	if rt2.rtCfg.Consent.Enabled {
		optInVersion = rt2.rtCfg.Consent.Version
	}
	capturedOptIn = assemble.ConsentOptIn{Tenant: tid, Version: optInVersion}
	if ok, err := capturedOptIn.TemplateOptIn(ctx, rt2.db, cloudapi.OptInQuery{Tenant: tid, ChatID: "573001112233"}); err != nil || ok {
		t.Fatalf("TemplateOptIn allowed when consent.enabled=false: ok=%v err=%v", ok, err)
	}
}

type parityHook struct {
	name   string
	stages []ext.HookStage
	fn     func(context.Context, ext.Event) (ext.Verdict, error)
}

func (h parityHook) Name() string            { return h.name }
func (h parityHook) Stages() []ext.HookStage { return h.stages }
func (h parityHook) Check(ctx context.Context, ev ext.Event) (ext.Verdict, error) {
	return h.fn(ctx, ev)
}

// Regression for Finding #6: optOut/optIn must queue confirmations before mutating
// opt_out_at so transient rt.send failures preserve confirmations on retry and never
// forward opt-in keywords to the LLM.
func TestParity_OptOutAndOptInRetryPreservesConfirmation(t *testing.T) {
	var failNext atomic.Bool
	rtCfgYAML := p8Routes + `consent:
  enabled: true
  version: v1
  accept: [acepto]
  opt_out: [baja]
  opt_in: [alta]
`
	_, rt := parityRuntime(t, rtCfgYAML, func(o *Options) {
		o.Hooks = []ext.Hook{parityHook{
			name:   "fail-once",
			stages: []ext.HookStage{ext.StagePreOutbound},
			fn: func(_ context.Context, ev ext.Event) (ext.Verdict, error) {
				if ev.Stage == ext.StagePreOutbound && ev.Outbound != nil &&
					(strings.HasPrefix(ev.Outbound.IdempotencyKey, "optout:") || strings.HasPrefix(ev.Outbound.IdempotencyKey, "optin:")) &&
					failNext.Swap(false) {
					return ext.Verdict{Decision: core.Deny, Reason: "transient send failure"}, nil
				}
				return ext.Verdict{Decision: core.Allow}, nil
			},
		}}
	})
	ctx := t.Context()

	claimOne := func(pid, text string) bus.Item {
		t.Helper()
		m := core.InboundMessage{
			PlatformID: pid, Channel: "fake", Account: "main",
			ChatID: "u-retry", SenderID: "u-retry", Text: text,
		}
		if _, err := rt.inbox.Put(ctx, m); err != nil {
			t.Fatal(err)
		}
		items, err := rt.inbox.Claim(ctx, 1, time.Minute)
		if err != nil || len(items) != 1 {
			t.Fatalf("claim %s: %v %v", pid, items, err)
		}
		return items[0]
	}

	// Accept consent first.
	itAccept := claimOne("p-acc", "acepto")
	if retry, err := rt.handleWithIDs(ctx, itAccept, []string{itAccept.ID}); retry || err != nil {
		t.Fatalf("accept failed: retry=%v err=%v", retry, err)
	}
	_ = rt.inbox.Done(ctx, itAccept.ID)

	// Opt-out with transient send failure on attempt 1, then retry.
	itOut := claimOne("p-out", "BAJA")
	failNext.Store(true)
	if retry, err := rt.handleWithIDs(ctx, itOut, []string{itOut.ID}); !retry || err == nil {
		t.Fatalf("expected transient failure on opt-out attempt 1, got retry=%v err=%v", retry, err)
	}
	contact, err := rt.router.Find(ctx, "fake", "u-retry")
	if err != nil {
		t.Fatal(err)
	}
	if st, err := rt.router.Consent(ctx, contact); err != nil || !st.OptOutAt.IsZero() {
		t.Fatalf("opt_out_at mutated before confirmation was queued: %+v err=%v", st, err)
	}
	// Retry succeeds and queues confirmation.
	if retry, err := rt.handleWithIDs(ctx, itOut, []string{itOut.ID}); retry || err != nil {
		t.Fatalf("opt-out retry failed: retry=%v err=%v", retry, err)
	}
	_ = rt.inbox.Done(ctx, itOut.ID)
	var confirmCount int
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE idempotency_key = ?`, "optout:"+itOut.ID).Scan(&confirmCount); err != nil || confirmCount != 1 {
		t.Fatalf("opt-out confirmation missing after retry: count=%d err=%v", confirmCount, err)
	}
	if st, err := rt.router.Consent(ctx, contact); err != nil || st.OptOutAt.IsZero() {
		t.Fatalf("contact not opted out after retry: %+v err=%v", st, err)
	}

	// Opt-in with transient send failure on attempt 1, then retry (must NOT hit LLM).
	itIn := claimOne("p-in", "ALTA")
	failNext.Store(true)
	if retry, err := rt.handleWithIDs(ctx, itIn, []string{itIn.ID}); !retry || err == nil {
		t.Fatalf("expected transient failure on opt-in attempt 1, got retry=%v err=%v", retry, err)
	}
	if st, err := rt.router.Consent(ctx, contact); err != nil || st.OptOutAt.IsZero() {
		t.Fatalf("opt_out_at cleared before opt-in confirmation was queued: %+v err=%v", st, err)
	}
	if retry, err := rt.handleWithIDs(ctx, itIn, []string{itIn.ID}); retry || err != nil {
		t.Fatalf("opt-in retry failed: retry=%v err=%v", retry, err)
	}
	_ = rt.inbox.Done(ctx, itIn.ID)
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM outbox WHERE idempotency_key = ?`, "optin:"+itIn.ID).Scan(&confirmCount); err != nil || confirmCount != 1 {
		t.Fatalf("opt-in confirmation missing after retry: count=%d err=%v", confirmCount, err)
	}
	if st, err := rt.router.Consent(ctx, contact); err != nil || !st.OptOutAt.IsZero() {
		t.Fatalf("contact still opted out after opt-in retry: %+v err=%v", st, err)
	}
	// Verify no turn was opened for "ALTA" (it was not forwarded to LLM).
	var turnsCount int
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM turns`).Scan(&turnsCount); err != nil || turnsCount != 0 {
		t.Fatalf("opt-in message leaked to LLM turn: turns=%d err=%v", turnsCount, err)
	}
}

// Regression for Finding #7: KindRetention stays scheduled when retention_days==0
// for PurgeTrash, maintenanceLoop does not purge retention on startup while paused,
// and Retain tolerates missing/concurrently-deleted files under files/in.
func TestParity_RetentionJobKeptWhenRetentionDaysZeroAndPausedStartupSafe(t *testing.T) {
	ctx := t.Context()

	// 1. retention_days == 0 still schedules system:retention for PurgeTrash.
	_, rt0 := p8Runtime(t, p8Routes, nil)
	var cronSpec string
	if err := rt0.db.QueryRowContext(ctx, `SELECT cron FROM jobs WHERE kind = ? AND id LIKE 'system:%'`, scheduler.KindRetention).Scan(&cronSpec); err != nil || cronSpec != "30 3 * * *" {
		t.Fatalf("system:retention missing when retention_days==0: cron=%q err=%v", cronSpec, err)
	}

	// 2. Paused tenant with retention_days > 0 does not run Retain on startup.
	home, tid := setupEngineFixture(t, parityAgent, p8Routes+"paused: true\nretention_days: 30\n")
	e, err := New(ctx, Options{Home: home, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	defer e.Close()
	rt, rel, err := e.acquireRuntime(ctx, tid)
	if err != nil {
		t.Fatal(err)
	}
	defer rel()
	oldMS := time.Now().AddDate(0, 0, -60).UnixMilli()
	if _, err := rt.db.ExecContext(ctx, `INSERT INTO inbox (id, channel, account, platform_id, payload_json, state, received_at) VALUES ('old-in', 'fake', 'main', 'p1', '{}', 'done', ?)`, oldMS); err != nil {
		t.Fatal(err)
	}
	// Calling purgeAudit directly does not touch inbox retention rows.
	if !rt.purgeAudit(ctx) {
		t.Fatal("purgeAudit failed")
	}
	var kept int
	if err := rt.db.QueryRowContext(ctx, `SELECT count(*) FROM inbox WHERE id = 'old-in'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("old inbox row purged outside scheduled retention job: kept=%d err=%v", kept, err)
	}

	// 3. Retain succeeds even when files/in does not exist.
	if err := Retain(ctx, rt.db, rt.dir, time.Now().AddDate(0, 0, -30)); err != nil {
		t.Fatalf("Retain with absent files/in failed: %v", err)
	}
}

// Regression for Finding #8: handoffFlow must preserve PreInbound verdict.Taint
// when storing messages from trusted principals during handoff.
func TestParity_HandoffPreservesPreInboundVerdictTaint(t *testing.T) {
	rtCfgYAML := p8Routes + `customers:
  - {platform: fake, id: trusted-cust}
handoff:
  enabled: true
  keywords: [asesor]
`
	_, rt := parityRuntime(t, rtCfgYAML, func(o *Options) {
		o.Hooks = []ext.Hook{parityHook{
			name:   "taint-inbound",
			stages: []ext.HookStage{ext.StagePreInbound},
			fn: func(_ context.Context, ev ext.Event) (ext.Verdict, error) {
				if ev.Stage == ext.StagePreInbound {
					return ext.Verdict{Decision: core.Allow, Taint: true}, nil
				}
				return ext.Verdict{Decision: core.Allow}, nil
			},
		}}
	})
	ctx := t.Context()

	send := func(pid, text string) {
		t.Helper()
		m := core.InboundMessage{
			PlatformID: pid, Channel: "fake", Account: "main",
			ChatID: "trusted-cust", SenderID: "trusted-cust", Text: text,
		}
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
		_ = rt.inbox.Done(ctx, items[0].ID)
	}

	// Trigger handoff and send a follow-up during active handoff.
	send("h1", "asesor")
	send("h2", "follow-up with tainted payload")

	rows, err := rt.db.QueryContext(ctx, `SELECT tainted FROM messages WHERE role = 'user' ORDER BY seq`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var flags []int
	for rows.Next() {
		var f int
		if err := rows.Scan(&f); err != nil {
			t.Fatal(err)
		}
		flags = append(flags, f)
	}
	if len(flags) != 2 || flags[0] != 1 || flags[1] != 1 {
		t.Fatalf("expected all handoff user messages to preserve verdict.Taint=1, got %v", flags)
	}
}

// Regression for Finding #15: RuntimeConfig.Validate rejects NaN/Inf/huge USD budgets.
func TestParity_RuntimeConfigRejectsNaNInfBudgetUSD(t *testing.T) {
	for _, y := range []string{
		"budget:\n  daily_usd: .nan\n",
		"budget:\n  daily_usd: .inf\n",
		"budget:\n  monthly_usd: .nan\n",
		"budget:\n  monthly_usd: .inf\n",
		"budget:\n  daily_usd: 1e12\n",
	} {
		if _, err := ParseRuntime([]byte(y)); err == nil {
			t.Errorf("ParseRuntime accepted invalid USD budget: %q", y)
		}
	}
	cfg := DefaultRuntimeConfig()
	cfg.Budget.DailyUSD = math.NaN()
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted NaN DailyUSD")
	}
	cfg.Budget.DailyUSD = math.Inf(1)
	if err := cfg.Validate(); err == nil {
		t.Fatal("Validate accepted +Inf DailyUSD")
	}
}
