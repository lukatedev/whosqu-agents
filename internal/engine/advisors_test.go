package engine

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const advisorsRuntimeYAML = salesRuntimeYAML + `staff:
  - platform: fake
    id: staff-1
  - platform: fake
    id: staff-2
advisors:
  strategy: round_robin
  list:
    - {platform: fake, id: staff-1, name: Ana, tags: [vip]}
    - {platform: fake, id: staff-2, name: Beto}
`

func (e *salesEnv) inboundFrom(t *testing.T, id, chat, text string) {
	t.Helper()
	msg := core.InboundMessage{PlatformID: id, Channel: "fake", Account: "main", ChatID: chat, SenderID: chat, Text: text}
	if _, err := e.rt.handle(t.Context(), bus.Item{ID: id, Message: msg}); err != nil {
		t.Fatal(err)
	}
}

func (e *salesEnv) principalOf(t *testing.T, chat string) string {
	t.Helper()
	var p string
	if err := e.rt.db.QueryRowContext(t.Context(), "SELECT principal_id FROM conversations WHERE chat_id = ?", chat).Scan(&p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestAdvisors_HandoffIsAssignedNotifiedAndPublished(t *testing.T) {
	env := salesRuntimeWith(t, advisorsRuntimeYAML)
	env.inboundFrom(t, "s-1", "staff-1", "hola") // each staff contact exists once they have written
	env.inboundFrom(t, "s-2", "staff-2", "hola")
	ana, beto := env.principalOf(t, "staff-1"), env.principalOf(t, "staff-2")
	var trust string
	if err := env.rt.db.QueryRow("SELECT trust FROM contacts WHERE id = ?", ana).Scan(&trust); err != nil || trust != "staff" {
		t.Fatalf("advisor contact trust = %q %v", trust, err)
	}
	env.escalate.Store(true)
	env.inboundFrom(t, "c-1", "cust-1", "Quiero hablar con alguien sobre mi pedido secreto")
	env.escalate.Store(false)
	env.inboundFrom(t, "c-2", "cust-2", "ok")
	env.escalate.Store(true)
	env.inboundFrom(t, "c-3", "cust-3", "necesito un asesor ya")

	rows, err := env.rt.db.Query("SELECT c.chat_id, h.assigned_to FROM handoffs h JOIN conversations c ON c.id = h.conversation_id ORDER BY h.started_at, c.chat_id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	got := map[string]string{}
	for rows.Next() {
		var chat, to string
		if err := rows.Scan(&chat, &to); err != nil {
			t.Fatal(err)
		}
		got[chat] = to
	}
	if got["cust-1"] != ana || got["cust-3"] != beto || len(got) != 2 {
		t.Fatalf("assignments = %v (ana %s, beto %s)", got, ana, beto)
	}
	ev := env.log.of(bus.HandoffAssigned)
	if len(ev) != 2 || ev[0].Ref != ana || ev[0].Reason != "auto" || ev[0].Identity.Tenant != env.tid {
		t.Fatalf("handoff.assigned = %+v", ev)
	}
	requireContentFree(t, ev[0], "secreto", "pedido", "cust-1", "Ana")
	var text string
	if err := env.rt.db.QueryRow("SELECT payload_json FROM outbox WHERE idempotency_key LIKE 'advisor:%:' || ?", ana).Scan(&text); err != nil {
		t.Fatalf("advisor notification not queued: %v", err)
	}
	if !strings.Contains(text, "Se le asignó la conversación") || strings.Contains(text, "secreto") || strings.Contains(text, "pedido") {
		t.Fatalf("advisor notification = %s", text)
	}
}

func TestAdvisors_DisabledByDefaultLeavesHandoffUnassigned(t *testing.T) {
	env := salesRuntime(t)
	env.escalate.Store(true)
	env.inbound(t, "p-1", "quiero hablar con alguien")
	var to string
	if err := env.rt.db.QueryRow("SELECT assigned_to FROM handoffs LIMIT 1").Scan(&to); err != nil || to != "" {
		t.Fatalf("assigned_to = %q %v", to, err)
	}
	if n := len(env.log.of(bus.HandoffAssigned)); n != 0 {
		t.Fatalf("%d handoff.assigned events with advisors off", n)
	}
}

// advisorNotices returns the queued advisor notices.
func (e *salesEnv) advisorNotices(t *testing.T) []core.OutboundMessage {
	t.Helper()
	rows, err := e.rt.db.Query("SELECT payload_json FROM outbox WHERE idempotency_key LIKE 'advisor:%' ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []core.OutboundMessage
	for rows.Next() {
		var raw string
		var m core.OutboundMessage
		if err := rows.Scan(&raw); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatal(err)
		}
		out = append(out, m)
	}
	return out
}

// An advisor who never wrote in a direct chat is reached at their known phone:
// as text on the linked-device bridge (no 24h window), and on the Cloud API
// only through the configured notice template, else by push alone.
func TestAdvisors_NoticeReachesAdvisorWithoutADirectChat(t *testing.T) {
	agentYAML := strings.Replace(salesAgentYAML, "channels: [fake]", "channels: [fake, wa-bridge, cloudapi]", 1)
	env := salesRuntimeFor(t, agentYAML, advisorsRuntimeYAML)
	env.inboundFrom(t, "c-1", "cust-1", "mi clave es secreta")
	conv := core.ConversationID(env.convOf(t, "cust-1"))
	for _, q := range []string{
		"INSERT INTO contacts (id, trust, created_at) VALUES ('adv-1', 'staff', 1)",
		"INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES ('whatsapp', 'phone', '573001110000', 'adv-1')",
	} {
		if _, err := env.rt.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	notify := func(channels []ChannelSpec, template string) []core.OutboundMessage {
		t.Helper()
		if _, err := env.rt.db.Exec("DELETE FROM outbox WHERE idempotency_key LIKE 'advisor:%'"); err != nil {
			t.Fatal(err)
		}
		env.rt.rtCfg.Channels = channels
		env.rt.rtCfg.Advisors.NoticeTemplate = template
		env.rt.notifyAdvisor(t.Context(), "adv-1", conv)
		return env.advisorNotices(t)
	}

	got := notify([]ChannelSpec{{Type: channelKindCloudAPI, Account: "cloud"}, {Type: channelKindWABridge, Account: "linked"}}, "")
	if len(got) != 1 || got[0].Channel != channelKindWABridge || got[0].Account != "linked" ||
		got[0].ChatID != "573001110000@s.whatsapp.net" || !strings.Contains(got[0].Text, string(conv)) || got[0].Template != nil {
		t.Fatalf("wa-bridge notice = %+v", got)
	}
	if got := notify([]ChannelSpec{{Type: channelKindCloudAPI, Account: "cloud"}}, ""); len(got) != 0 {
		t.Fatalf("cloud api notice without a template = %+v, want push only", got)
	}
	got = notify([]ChannelSpec{{Type: channelKindCloudAPI, Account: "cloud"}}, "aviso_asesor")
	if len(got) != 1 || got[0].Channel != channelKindCloudAPI || got[0].ChatID != "573001110000" || got[0].Text != "" ||
		got[0].Template == nil || got[0].Template.Name != "aviso_asesor" || !slices.Equal(got[0].Template.Parameters, []string{string(conv)}) {
		t.Fatalf("cloud api template notice = %+v", got)
	}
	raw, _ := json.Marshal(got)
	for _, s := range []string{"secreta", "clave", "cust-1"} {
		if strings.Contains(string(raw), s) {
			t.Fatalf("notice leaks %q: %s", s, raw)
		}
	}
}

func (e *salesEnv) convOf(t *testing.T, chat string) string {
	t.Helper()
	var id string
	if err := e.rt.db.QueryRowContext(t.Context(), "SELECT id FROM conversations WHERE chat_id = ?", chat).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}
