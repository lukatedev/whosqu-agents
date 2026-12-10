package engine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const echoAgentYAML = `name: Echo Shop
timezone: UTC
plan: development
profiles:
  customer:
    kind: public
    channels: [wa-bridge, cloudapi]
    models: [fake/test]
`

const echoRuntimeBase = `channels:
  - {type: wa-bridge, account: ws}
  - {type: cloudapi, account: api}
routes:
  - match: default
    profile: customer
`

const hybridBlock = `whatsapp:
  topology: hybrid
  agent_outbound_channel: 'cloudapi:api'
  human_takeover_channel: 'wa-bridge:ws'
`

type evLog struct {
	mu  sync.Mutex
	all []bus.Event
}

func (l *evLog) kinds() (out []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, e := range l.all {
		out = append(out, e.Kind)
	}
	return out
}

func (l *evLog) count(kind string) (n int) {
	for _, k := range l.kinds() {
		if k == kind {
			n++
		}
	}
	return n
}

func echoRuntime(t *testing.T, wa string) (*Engine, core.TenantID, *runtime, *evLog) {
	t.Helper()
	home, tid := setupEngineFixture(t, echoAgentYAML, echoRuntimeBase+wa)
	e, err := New(t.Context(), Options{Home: home, Offline: true})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	log := &evLog{}
	e.Events().Subscribe(func(ev bus.Event) {
		log.mu.Lock()
		log.all = append(log.all, ev)
		log.mu.Unlock()
	})
	return e, tid, rt, log
}

// openConv opens the conversation a customer message would open.
func openConv(t *testing.T, rt *runtime, channel, account, chat string) core.ConversationID {
	t.Helper()
	msg := core.InboundMessage{Channel: channel, Account: account, ChatID: chat, SenderID: chat, PlatformID: "in-" + chat}
	m, err := rt.router.Route(t.Context(), msg)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := rt.sessions.Conversation(t.Context(), msg, m.Profile, m.Principal)
	if err != nil {
		t.Fatal(err)
	}
	return conv
}

func echoMsg(channel, account, chat, id, text string) core.InboundMessage {
	return core.InboundMessage{Channel: channel, Account: account, ChatID: chat, SenderID: "573000000000", PlatformID: id, Text: text}
}

func count(t *testing.T, rt *runtime, q string, args ...any) int {
	t.Helper()
	var n int
	if err := rt.db.QueryRowContext(t.Context(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestEcho_BridgeEchoStartsHandoffNoTurn(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "")
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e1", "te escribo yo")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); !active {
		t.Fatal("echo did not start a handoff")
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM turns WHERE inbox_id IS NOT NULL"); n != 0 {
		t.Fatalf("echo created %d agent turns", n)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM inbox"); n != 0 {
		t.Fatalf("echo reached the inbox: %d", n)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND role = 'assistant' AND parts_json LIKE '%te escribo yo%'", string(conv)); n != 1 {
		t.Fatalf("transcript rows=%d", n)
	}
	// A second echo adds to the transcript, and announces nothing new.
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e2", "otra cosa")); err != nil {
		t.Fatal(err)
	}
	if got, want := log.count(bus.HandoffStarted), 1; got != want {
		t.Fatalf("HandoffStarted=%d kinds=%v", got, log.kinds())
	}
	if got := log.count(bus.MessageEcho); got != 2 {
		t.Fatalf("MessageEcho=%d", got)
	}
	// A redelivered echo is idempotent.
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e2", "otra cosa")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM messages WHERE conversation_id = ? AND role = 'assistant'", string(conv)); n != 2 {
		t.Fatalf("redelivered echo duplicated: %d", n)
	}
}

func TestEcho_CloudAPISMBEchoStartsHandoff(t *testing.T) {
	_, _, rt, log := echoRuntime(t, hybridBlock)
	// The customer wrote through the bridge; the echo arrives from the Cloud API
	// as plain digits. Both are the same chat.
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	if err := rt.handleEcho(t.Context(), echoMsg("cloudapi", "api", "573001112233", "wamid.e1", "hola desde la app")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); !active {
		t.Fatal("cloud api echo did not start a handoff")
	}
	if log.count(bus.HandoffStarted) != 1 || log.count(bus.MessageEcho) != 1 {
		t.Fatalf("events=%v", log.kinds())
	}
}

func TestEcho_EchoForChatWithoutConversationOpensOne(t *testing.T) {
	_, _, rt, _ := echoRuntime(t, "")
	if err := rt.handleEcho(t.Context(), echoMsg("cloudapi", "api", "573009998877", "wamid.first", "primer mensaje")); err != nil {
		t.Fatal(err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM handoffs"); n != 1 {
		t.Fatalf("handoffs=%d", n)
	}
}

func TestEcho_OwnSentMessageIgnored(t *testing.T) {
	_, tid, rt, log := echoRuntime(t, "")
	conv := openConv(t, rt, "cloudapi", "api", "573001112233")
	if err := rt.outbox.Enqueue(t.Context(), core.OutboundMessage{TenantID: tid, IdempotencyKey: "k1", Channel: "cloudapi", Account: "api", ChatID: "573001112233", Text: "respuesta del agente"}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.db.ExecContext(t.Context(), "UPDATE outbox SET state = 'sent', platform_id = 'wamid.own'"); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("cloudapi", "api", "573001112233", "wamid.own", "respuesta del agente")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active || len(log.kinds()) != 0 {
		t.Fatalf("own message started a handoff (events %v)", log.kinds())
	}
	// A Cloud API delivery record counts too.
	if _, err := rt.db.ExecContext(t.Context(), "INSERT INTO cloudapi_delivery (account, platform_id) VALUES ('api', 'wamid.own2')"); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("cloudapi", "api", "573001112233", "wamid.own2", "x")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active {
		t.Fatal("delivery-recorded message started a handoff")
	}
}

func TestEcho_DisabledByConfigNoHandoff(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "whatsapp: {topology: wabridge, echo_handoff: false}\n")
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e1", "hola")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active || log.count(bus.HandoffStarted) != 0 {
		t.Fatalf("handoff started although echo_handoff is false: %v", log.kinds())
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM messages WHERE conversation_id = ?", string(conv)); n != 0 {
		t.Fatalf("transcript rows=%d", n)
	}
}

func TestEcho_GroupEchoIgnored(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "")
	m := echoMsg("wa-bridge", "ws", "120363000000000000@g.us", "g1", "hola grupo")
	m.GroupID = m.ChatID
	if err := rt.handleEcho(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	m.GroupID = "" // the chat id alone also marks a group
	if err := rt.handleEcho(t.Context(), m); err != nil {
		t.Fatal(err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM handoffs"); n != 0 || len(log.kinds()) != 0 {
		t.Fatalf("group echo acted: handoffs=%d events=%v", n, log.kinds())
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM conversations"); n != 0 {
		t.Fatalf("group echo opened %d conversations", n)
	}
}

func TestEcho_OptedOutContactIgnored(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "")
	msg := core.InboundMessage{Channel: "wa-bridge", Account: "ws", ChatID: "573001112233@s.whatsapp.net", SenderID: "573001112233@s.whatsapp.net", PlatformID: "in1"}
	m, err := rt.router.Route(t.Context(), msg)
	if err != nil {
		t.Fatal(err)
	}
	conv, err := rt.sessions.Conversation(t.Context(), msg, m.Profile, m.Principal)
	if err != nil {
		t.Fatal(err)
	}
	if err := rt.router.SetOptOut(t.Context(), m.Principal, true); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e1", "hola")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active || log.count(bus.HandoffStarted) != 0 {
		t.Fatal("an opted-out contact got a handoff from an echo")
	}
}

func queued(t *testing.T, rt *runtime, key string) (channel, account, chat string) {
	t.Helper()
	if err := rt.db.QueryRowContext(t.Context(), "SELECT channel, account, chat_id FROM outbox WHERE idempotency_key = ?", key).Scan(&channel, &account, &chat); err != nil {
		t.Fatalf("outbox row %q: %v", key, err)
	}
	return
}

func TestHybrid_AgentRepliesViaAgentOutbound(t *testing.T) {
	_, tid, rt, _ := echoRuntime(t, hybridBlock)
	id := rt.systemIdentity()
	send := func(key, channel, account, chat string) error {
		return rt.send(t.Context(), id, core.OutboundMessage{TenantID: tid, IdempotencyKey: key, Channel: channel, Account: account, ChatID: chat, ReplyTo: "wamid.x", Text: "hola"})
	}
	if err := send("k-bridge", "wa-bridge", "ws", "573001112233:7@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	if ch, acct, chat := queued(t, rt, "k-bridge"); ch != "cloudapi" || acct != "api" || chat != "573001112233" {
		t.Fatalf("rerouted to %s:%s %s", ch, acct, chat)
	}
	// Already on the agent channel, and other kinds of channel, stay put.
	if err := send("k-api", "cloudapi", "api", "573001112233"); err != nil {
		t.Fatal(err)
	}
	if ch, _, chat := queued(t, rt, "k-api"); ch != "cloudapi" || chat != "573001112233" {
		t.Fatalf("agent channel message moved: %s %s", ch, chat)
	}
	if err := send("k-group", "wa-bridge", "ws", "120363000000000000@g.us"); err != nil {
		t.Fatal(err)
	}
	if ch, _, _ := queued(t, rt, "k-group"); ch != "wa-bridge" {
		t.Fatalf("group message moved to %s", ch)
	}
}

func TestHybrid_LegacyTopologyKeepsAgentOnOriginChannel(t *testing.T) {
	_, tid, rt, _ := echoRuntime(t, "")
	if err := rt.send(t.Context(), rt.systemIdentity(), core.OutboundMessage{TenantID: tid, IdempotencyKey: "k1", Channel: "wa-bridge", Account: "ws", ChatID: "573001112233@s.whatsapp.net", Text: "hola"}); err != nil {
		t.Fatal(err)
	}
	if ch, _, chat := queued(t, rt, "k1"); ch != "wa-bridge" || chat != "573001112233@s.whatsapp.net" {
		t.Fatalf("legacy message moved: %s %s", ch, chat)
	}
}

func TestHybrid_HandoffReplyViaTakeoverChannel(t *testing.T) {
	e, tid, rt, _ := echoRuntime(t, hybridBlock)
	conv := openConv(t, rt, "cloudapi", "api", "573001112233")
	sys := rt.systemIdentity()
	if _, err := rt.handoff.Start(t.Context(), sys, conv, "operator", ""); err != nil {
		t.Fatal(err)
	}
	route := e.HandoffRoute(tid)
	if route == nil {
		t.Fatal("hybrid topology has no handoff route")
	}
	rt.handoff.SetRoute(route)
	if err := rt.handoff.Reply(t.Context(), sys, conv, "te atiende una persona", "r1", ""); err != nil {
		t.Fatal(err)
	}
	if ch, acct, chat := queued(t, rt, "handoff:"+string(conv)+":r1"); ch != "wa-bridge" || acct != "ws" || chat != "573001112233@s.whatsapp.net" {
		t.Fatalf("reply left through %s:%s %s", ch, acct, chat)
	}
}

func TestHybrid_NonHybridHasNoHandoffRoute(t *testing.T) {
	e, tid, _, _ := echoRuntime(t, "")
	if e.HandoffRoute(tid) != nil {
		t.Fatal("legacy topology must not reroute human replies")
	}
}

func TestHybrid_UnmappableChatRefused(t *testing.T) {
	e, tid, rt, _ := echoRuntime(t, hybridBlock)
	conv := openConv(t, rt, "wa-bridge", "ws", "99887766554433@lid")
	sys := rt.systemIdentity()
	if _, err := rt.handoff.Start(t.Context(), sys, conv, "operator", ""); err != nil {
		t.Fatal(err)
	}
	// The human takeover channel is the bridge, so a bridge chat needs no mapping.
	rt.handoff.SetRoute(e.HandoffRoute(tid))
	if err := rt.handoff.Reply(t.Context(), sys, conv, "hola", "r1", ""); err != nil {
		t.Fatalf("same-kind reply: %v", err)
	}
	// The agent channel is the Cloud API: a bare @lid has no phone there.
	err := rt.send(t.Context(), sys, core.OutboundMessage{TenantID: tid, IdempotencyKey: "k-lid", Channel: "wa-bridge", Account: "ws", ChatID: "99887766554433@lid", Text: "hola"})
	if !errors.Is(err, ErrNoPhoneMapping) {
		t.Fatalf("send err = %v", err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'k-lid'"); n != 0 {
		t.Fatal("a refused message was queued")
	}
	// With a phone alias known for the contact, it maps.
	var principal string
	if err := rt.db.QueryRowContext(t.Context(), "SELECT principal_id FROM conversations WHERE id = ?", string(conv)).Scan(&principal); err != nil || principal == "" {
		t.Fatalf("principal %q err=%v", principal, err)
	}
	if _, err := rt.db.ExecContext(t.Context(), "INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', '+573001112233', ?)", principal); err != nil {
		t.Fatal(err)
	}
	id := sys
	id.Principal = core.PrincipalID(principal)
	if err := rt.send(t.Context(), id, core.OutboundMessage{TenantID: tid, IdempotencyKey: "k-lid2", Channel: "wa-bridge", Account: "ws", ChatID: "99887766554433@lid", Text: "hola"}); err != nil {
		t.Fatal(err)
	}
	if ch, _, chat := queued(t, rt, "k-lid2"); ch != "cloudapi" || chat != "573001112233" {
		t.Fatalf("alias mapping gave %s %s", ch, chat)
	}
	if !strings.Contains(ErrNoPhoneMapping.Error(), "phone") {
		t.Fatal("error should explain the missing phone")
	}
}

func TestDegraded_BridgeStatePublishesChannelDegraded(t *testing.T) {
	e, tid, _, _ := echoRuntime(t, "")
	var got []bus.Event
	e.Events().Subscribe(func(ev bus.Event) { got = append(got, ev) })
	tenantObserver{e: e, tenant: tid}.Degraded(context.Background(), "wa-bridge", "ws", "hosted_lid_session")
	if len(got) != 1 {
		t.Fatalf("events=%v", got)
	}
	ev := got[0]
	if ev.Kind != bus.ChannelDegraded || ev.Identity.Tenant != tid || ev.Channel != "wa-bridge" || ev.Account != "ws" || ev.Reason != "hosted_lid_session" {
		t.Fatalf("event=%+v", ev)
	}
}

func TestHandoff_EventsPublishedByEngineStartPaths(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "")
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	rt.publishHandoff(bus.HandoffStarted, rt.systemIdentity(), "wa-bridge", "ws", conv, "request")
	if log.count(bus.HandoffStarted) != 1 {
		t.Fatalf("events=%v", log.kinds())
	}
}

func enqueueSent(t *testing.T, rt *runtime, tid core.TenantID, key, channel, account, chat, text string) {
	t.Helper()
	if err := rt.outbox.Enqueue(t.Context(), core.OutboundMessage{TenantID: tid, IdempotencyKey: key, Channel: channel, Account: account, ChatID: chat, Text: text}); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.db.ExecContext(t.Context(), "UPDATE outbox SET state = 'sent', platform_id = 'wamid.'||idempotency_key WHERE idempotency_key = ?", key); err != nil {
		t.Fatal(err)
	}
}

func TestEcho_CrossChannelOwnSendIgnoredByContent(t *testing.T) {
	_, tid, rt, log := echoRuntime(t, hybridBlock)
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	enqueueSent(t, rt, tid, "x1", "cloudapi", "api", "573001112233", "Hola,  Gracias por escribir")
	// The companion sees the same text under a different id and a JID chat.
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233:7@s.whatsapp.net", "bridge-id-1", "hola, gracias por escribir")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active || len(log.kinds()) != 0 {
		t.Fatalf("cross-channel own send started a handoff (events %v)", log.kinds())
	}
}

func TestEcho_SameTextOutsideWindowStartsHandoff(t *testing.T) {
	_, tid, rt, _ := echoRuntime(t, hybridBlock)
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	enqueueSent(t, rt, tid, "x2", "cloudapi", "api", "573001112233", "mismo texto")
	old := rt.now().Add(-3 * time.Minute).UnixMilli()
	if _, err := rt.db.ExecContext(t.Context(), "UPDATE outbox SET created_at = ?", old); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "bridge-id-2", "mismo texto")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); !active {
		t.Fatal("old same-text send suppressed a human echo")
	}
}

func TestEcho_DifferentTextStartsHandoff(t *testing.T) {
	_, tid, rt, _ := echoRuntime(t, hybridBlock)
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	enqueueSent(t, rt, tid, "x3", "cloudapi", "api", "573001112233", "respuesta del agente")
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "bridge-id-3", "escribo yo")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); !active {
		t.Fatal("different text was treated as own send")
	}
}

func TestEcho_UnknownPrincipalFailsClosed(t *testing.T) {
	_, _, rt, log := echoRuntime(t, "")
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	// The conversation lost its principal and no contact is known for the chat,
	// so consent cannot be checked.
	if _, err := rt.db.ExecContext(t.Context(), "UPDATE conversations SET principal_id = '' WHERE id = ?", string(conv)); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.db.ExecContext(t.Context(), "DELETE FROM contact_identities"); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e-unk", "hola")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active || log.count(bus.HandoffStarted) != 0 || log.count(bus.MessageEcho) != 0 {
		t.Fatal("an echo with no checkable consent started a handoff")
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM messages WHERE conversation_id = ?", string(conv)); n != 0 {
		t.Fatalf("echo content recorded: %d rows", n)
	}
}

func TestEcho_ConversationLookupIgnoresNonWhatsAppChannels(t *testing.T) {
	_, _, rt, _ := echoRuntime(t, "")
	conv := openConv(t, rt, "wa-bridge", "ws", "573001112233@s.whatsapp.net")
	if _, err := rt.db.ExecContext(t.Context(), "UPDATE conversations SET channel = 'webrelay' WHERE id = ?", string(conv)); err != nil {
		t.Fatal(err)
	}
	if err := rt.handleEcho(t.Context(), echoMsg("wa-bridge", "ws", "573001112233@s.whatsapp.net", "e-web", "hola")); err != nil {
		t.Fatal(err)
	}
	if active, _ := rt.handoff.Active(t.Context(), conv); active {
		t.Fatal("an echo took over a conversation of a non-WhatsApp channel")
	}
}

func TestHybrid_MissingAgentTargetRefused(t *testing.T) {
	_, tid, rt, _ := echoRuntime(t, hybridBlock)
	cfg := *rt.rtCfg.WhatsApp
	cfg.AgentOutboundChannel = "cloudapi:gone"
	rt.rtCfg.WhatsApp = &cfg
	err := rt.send(t.Context(), rt.systemIdentity(), core.OutboundMessage{TenantID: tid, IdempotencyKey: "k-missing", Channel: "wa-bridge", Account: "ws", ChatID: "573001112233@s.whatsapp.net", Text: "hola"})
	if !errors.Is(err, ErrNoHybridTarget) {
		t.Fatalf("send err = %v", err)
	}
	if n := count(t, rt, "SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'k-missing'"); n != 0 {
		t.Fatal("a message was queued on the origin channel")
	}
}
