package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/campaigns"
	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const bizAgentYAML = `name: Biz Shop
timezone: UTC
plan: starter
reviews:
  enabled: true
profiles:
  customer:
    kind: public
    channels: [webrelay]
    models: [fake/test]
`

const bizRuntimeConsent = `consent:
  enabled: true
  version: v1
`

const bizRuntimeYAML = `channels:
  - type: webrelay
    account: main
routes:
  - match: default
    profile: customer
`

type bizEnv struct {
	e     *Engine
	rt    *runtime
	tid   core.TenantID
	model atomic.Int32
}

func newBizEnv(t *testing.T, consent bool) *bizEnv {
	t.Helper()
	rtYAML := bizRuntimeYAML
	if consent {
		rtYAML = bizRuntimeConsent + rtYAML
	}
	home, tid := setupEngineFixture(t, bizAgentYAML, rtYAML)
	env := &bizEnv{tid: tid}
	gw := &extfake.Gateway{GenerateFn: func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		env.model.Add(1)
		return ext.ModelResponse{Model: "fake/test", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "listo", Trust: core.TrustSystem}}}}, nil
	}}
	e, err := New(t.Context(), Options{Home: home, Gateway: gw,
		ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "webrelay"}}, Tick: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	env.e, env.rt = e, rt
	return env
}

func (b *bizEnv) exec(t *testing.T, q string, args ...any) {
	t.Helper()
	if _, err := b.rt.db.Exec(q, args...); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
}

// customer seeds a contact with a direct webrelay conversation and a customer
// message one hour ago (inside the 24h window).
func (b *bizEnv) customer(t *testing.T, id string, consented, optedOut bool, trust string) {
	t.Helper()
	var consent, ver, opt any
	if consented {
		consent, ver = time.Now().Add(-72*time.Hour).UnixMilli(), "v1"
	}
	if optedOut {
		opt = time.Now().Add(-time.Hour).UnixMilli()
	}
	b.exec(t, "INSERT INTO contacts (id, trust, consent_at, consent_version, opt_out_at, created_at) VALUES (?, ?, ?, ?, ?, 1)", id, trust, consent, ver, opt)
	now := time.Now().UnixMilli()
	b.exec(t, `INSERT INTO conversations (id, channel, account, chat_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, 'webrelay', 'main', ?, 'customer', ?, ?, ?)`, "conv-"+id, "chat-"+id, id, now, now)
	b.exec(t, `INSERT INTO messages (id, conversation_id, contact_id, role, parts_json, created_at) VALUES (?, ?, ?, 'user', '[{"text":"hola"}]', ?)`,
		"m-"+id, "conv-"+id, id, time.Now().Add(-time.Hour).UnixMilli())
	b.exec(t, "INSERT INTO contact_tags (contact_id, tag) VALUES (?, 'mayorista')", id)
}

func (b *bizEnv) campaignKeys(t *testing.T) []string {
	t.Helper()
	rows, err := b.rt.db.Query("SELECT idempotency_key FROM outbox WHERE idempotency_key LIKE 'campaign:%' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			t.Fatal(err)
		}
		out = append(out, k)
	}
	return out
}

var tagSeg = campaigns.Segment{Tag: "mayorista"}

func TestCampaigns_DryRunReturnsTheCountOnlyAndSendsNothing(t *testing.T) {
	b := newBizEnv(t, true)
	b.customer(t, "a", true, false, "customer")
	b.customer(t, "b", true, true, "customer")
	b.customer(t, "c", false, false, "customer")
	res, err := b.e.StartCampaign(t.Context(), b.tid, CampaignRequest{Segment: tagSeg, Text: "Hola, hay descuentos", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if !res.DryRun || res.Recipients != 1 || res.Campaign != nil {
		t.Fatalf("dry run: %+v", res)
	}
	if got := b.campaignKeys(t); len(got) != 0 {
		t.Fatalf("dry run queued %v", got)
	}
	var n int
	if err := b.rt.db.QueryRow("SELECT COUNT(*) FROM campaigns").Scan(&n); err != nil || n != 0 {
		t.Fatalf("dry run stored %d campaigns %v", n, err)
	}
}

func TestCampaigns_SendNeedsExplicitConfirm(t *testing.T) {
	b := newBizEnv(t, true)
	b.customer(t, "a", true, false, "customer")
	_, err := b.e.StartCampaign(t.Context(), b.tid, CampaignRequest{Segment: tagSeg, Text: "Hola"})
	if !errors.Is(err, ErrCampaignInvalid) {
		t.Fatalf("send without confirm: %v", err)
	}
	for name, req := range map[string]CampaignRequest{
		"no segment":   {Text: "Hola", Confirm: true},
		"no text":      {Segment: tagSeg, Confirm: true},
		"bad key":      {Segment: tagSeg, Text: "Hola", Confirm: true, Key: "Con Espacios"},
		"bad template": {Segment: tagSeg, Text: "Hola", Confirm: true, Template: "Bad Name"},
	} {
		if _, err := b.e.StartCampaign(t.Context(), b.tid, req); !errors.Is(err, ErrCampaignInvalid) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if got := b.campaignKeys(t); len(got) != 0 {
		t.Fatalf("a refused request queued %v", got)
	}
}

func TestCampaigns_ConfirmQueuesOnlyForConsentedContactsAndNeverOptedOut(t *testing.T) {
	b := newBizEnv(t, true)
	b.customer(t, "a", true, false, "customer")
	b.customer(t, "b-optout", true, true, "customer")
	b.customer(t, "c-noconsent", false, false, "customer")
	b.customer(t, "d-staff", true, false, "staff")
	res, err := b.e.StartCampaign(t.Context(), b.tid, CampaignRequest{Key: "diciembre", Segment: tagSeg, Text: "Hola, hay descuentos", Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Campaign == nil || res.Campaign.ID != "cmp_diciembre" || res.Campaign.Queued != 1 || res.Campaign.Total != 1 || res.Campaign.Status != "done" {
		t.Fatalf("result: %+v", res)
	}
	got := b.campaignKeys(t)
	if len(got) != 1 || got[0] != "campaign:cmp_diciembre:a" {
		t.Fatalf("queued %v, want only the consenting contact", got)
	}
	var text string
	if err := b.rt.db.QueryRow("SELECT payload_json FROM outbox WHERE idempotency_key = 'campaign:cmp_diciembre:a'").Scan(&text); err != nil || !strings.Contains(text, "Hola, hay descuentos") {
		t.Fatalf("outbox payload: %q %v", text, err)
	}
}

func TestCampaigns_RepeatedKeyNeverSendsTwice(t *testing.T) {
	b := newBizEnv(t, true)
	b.customer(t, "a", true, false, "customer")
	b.customer(t, "b", true, false, "customer")
	req := CampaignRequest{Key: "unico", Segment: tagSeg, Text: "Hola", Confirm: true}
	for range 3 {
		if _, err := b.e.StartCampaign(t.Context(), b.tid, req); err != nil {
			t.Fatal(err)
		}
	}
	if got := b.campaignKeys(t); len(got) != 2 {
		t.Fatalf("queued %v, want exactly one per contact", got)
	}
	var n int
	if err := b.rt.db.QueryRow("SELECT COUNT(*) FROM campaigns").Scan(&n); err != nil || n != 1 {
		t.Fatalf("%d campaigns %v", n, err)
	}
}

// A contact who opts out after the campaign was stored but before it was sent
// (a resumed campaign) is skipped by the per-message checks, not messaged.
func TestCampaigns_OptOutAfterSelectionIsSkippedOnResume(t *testing.T) {
	b := newBizEnv(t, true)
	b.customer(t, "a", true, false, "customer")
	b.customer(t, "late", true, false, "customer")
	st := campaigns.New(b.rt.db)
	id := campaigns.NewID("reanuda")
	if _, err := st.Create(t.Context(), campaigns.Campaign{ID: id, Segment: tagSeg, Text: "Hola"}, []campaigns.Recipient{{Contact: "a"}, {Contact: "late"}}); err != nil {
		t.Fatal(err)
	}
	b.exec(t, "UPDATE contacts SET opt_out_at = ? WHERE id = 'late'", time.Now().UnixMilli())
	res, err := b.e.StartCampaign(t.Context(), b.tid, CampaignRequest{Key: "reanuda", Segment: tagSeg, Text: "Hola", Confirm: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Campaign.Queued != 1 || res.Campaign.Skipped != 1 || res.Campaign.Reasons["opted_out"] != 1 {
		t.Fatalf("status: %+v", res.Campaign)
	}
	if got := b.campaignKeys(t); len(got) != 1 || strings.HasSuffix(got[0], ":late") {
		t.Fatalf("queued %v", got)
	}
}

func TestCampaigns_ContactsWithoutConsentConfigAreNeverSelected(t *testing.T) {
	b := newBizEnv(t, false) // no consent notice configured: fail closed
	b.customer(t, "a", true, false, "customer")
	res, err := b.e.StartCampaign(t.Context(), b.tid, CampaignRequest{Segment: tagSeg, Text: "Hola", DryRun: true})
	if err != nil || res.Recipients != 0 {
		t.Fatalf("recipients %d %v, want 0", res.Recipients, err)
	}
}

func TestReviews_AnswerIsStoredAcknowledgedAndNeverReachesTheModel(t *testing.T) {
	b := newBizEnv(t, false)
	send := func(id, text string) {
		t.Helper()
		msg := core.InboundMessage{PlatformID: id, Channel: "webrelay", Account: "main", ChatID: "cust-1", SenderID: "cust-1", Text: text}
		if _, err := b.rt.handle(t.Context(), bus.Item{ID: id, Message: msg}); err != nil {
			t.Fatal(err)
		}
	}
	send("i1", "hola")
	calls := b.model.Load()
	if calls == 0 {
		t.Fatal("the first message did not reach the model")
	}
	var principal string
	if err := b.rt.db.QueryRow("SELECT principal_id FROM conversations WHERE chat_id = 'cust-1'").Scan(&principal); err != nil || principal == "" {
		t.Fatalf("principal %q %v", principal, err)
	}
	st := reviews.New(b.rt.db)
	rv, err := st.Begin(t.Context(), reviews.Due{Ref: "order:o1", Contact: principal, Conversation: "conv"})
	if err != nil {
		t.Fatal(err)
	}
	// Nothing awaits yet: a rating-like message is ordinary conversation.
	send("i2", "5")
	if b.model.Load() == calls {
		t.Fatal("a message with no review awaiting did not reach the model")
	}
	calls = b.model.Load()
	if err := st.MarkRequested(t.Context(), rv.ID, time.Now()); err != nil {
		t.Fatal(err)
	}
	// A question while a review awaits stays conversation.
	send("i3", "¿cuándo llega mi pedido?")
	if b.model.Load() == calls {
		t.Fatal("a question was taken as the review answer")
	}
	calls = b.model.Load()
	// Ordinary messages stay conversation while a review awaits.
	for i, text := range []string{"hola", "necesito cambiar mi cita", "quiero 2 cajas", "3 camisas", "10 pedidos", "1 pedido más"} {
		send(fmt.Sprintf("n%d", i), text)
		if b.model.Load() == calls {
			t.Fatalf("%q was taken as the review answer", text)
		}
		calls = b.model.Load()
		if got, _ := st.ByRef(t.Context(), "order:o1"); got.State != reviews.StateRequested {
			t.Fatalf("%q answered the review: %+v", text, got)
		}
	}
	// While a person holds the conversation, a rating is not captured.
	if _, err := b.rt.db.Exec("INSERT INTO handoffs (conversation_id, cause, started_at) SELECT id, 'request', ? FROM conversations WHERE principal_id = ?", time.Now().UnixMilli(), principal); err != nil {
		t.Fatal(err)
	}
	send("h1", "5")
	if got, _ := st.ByRef(t.Context(), "order:o1"); got.State != reviews.StateRequested {
		t.Fatalf("a rating during a handoff was captured: %+v", got)
	}
	if _, err := b.rt.db.Exec("DELETE FROM handoffs"); err != nil {
		t.Fatal(err)
	}
	calls = b.model.Load()
	send("i4", "4, llegó rápido")
	got, err := st.ByRef(t.Context(), "order:o1")
	if err != nil || got.State != reviews.StateAnswered || got.Rating != 4 || got.Comment != "llegó rápido" {
		t.Fatalf("review: %+v %v", got, err)
	}
	if b.model.Load() != calls {
		t.Fatal("the review answer reached the model")
	}
	var ack int
	if err := b.rt.db.QueryRow("SELECT COUNT(*) FROM outbox WHERE idempotency_key = ?", "review-ack:"+rv.ID).Scan(&ack); err != nil || ack != 1 {
		t.Fatalf("acknowledgments %d %v", ack, err)
	}
	// The same contact's next message is conversation again; the answer stays.
	send("i5", "5")
	if got2, _ := st.ByRef(t.Context(), "order:o1"); got2.Rating != 4 {
		t.Fatalf("a second reply changed the stored rating: %+v", got2)
	}
}
