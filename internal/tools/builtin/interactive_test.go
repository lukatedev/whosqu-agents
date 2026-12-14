package builtin_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func setupSendOptions(t *testing.T, ctaDomains []string) (core.Tool, *[]core.OutboundMessage, core.Identity) {
	t.Helper()
	db := openDB(t)
	id := core.Identity{
		Tenant:       tenant,
		Profile:      "customer",
		ProfileKind:  core.ProfileCustomer,
		Principal:    "cust-1",
		Trust:        core.TrustCustomer,
		Conversation: "conv-1",
		Turn:         "turn-1",
		Origin:       core.OriginDirect,
	}
	if _, err := db.Exec(`INSERT INTO conversations (id, profile_id, channel, account, chat_id, principal_id, group_id, created_at, last_activity_at)
		VALUES ('conv-1', 'customer', 'cloudapi', 'main', '573001112233', 'cust-1', '', 1, 1)`); err != nil {
		t.Fatalf("seed conversation: %v", err)
	}
	var sent []core.OutboundMessage
	ts, err := builtin.Tools(builtin.Deps{
		Tenant: tenant,
		DB:     db,
		Outbound: &builtin.Outbound{
			Send: func(_ context.Context, _ core.Identity, msg core.OutboundMessage) error {
				sent = append(sent, msg)
				return nil
			},
			CTADomains: ctaDomains,
		},
	})
	if err != nil {
		t.Fatalf("Tools: %v", err)
	}
	for _, tl := range ts {
		if tl.Def().Name == "send_options" {
			return tl, &sent, id
		}
	}
	t.Fatal("send_options tool not registered")
	return nil, nil, id
}

func TestInteractive_SendOptionsToolContractsAndLimits(t *testing.T) {
	tl, sent, id := setupSendOptions(t, nil)
	def := tl.Def()
	if def.Effect != core.EffectWriteSensitive {
		t.Errorf("Effect = %v, want EffectWriteSensitive", def.Effect)
	}
	if def.MinTrust != core.TrustCustomer {
		t.Errorf("MinTrust = %v, want TrustCustomer", def.MinTrust)
	}
	if def.AllowInSubagent || def.AllowInJob {
		t.Errorf("AllowInSubagent=%v AllowInJob=%v, want both false", def.AllowInSubagent, def.AllowInJob)
	}

	// Untrusted caller is denied.
	untrusted := id
	untrusted.Trust = core.TrustUntrusted
	if _, err := tl.Call(t.Context(), core.Invocation{
		Identity: untrusted,
		CallID:   "c-untrusted",
		Args:     json.RawMessage(`{"kind":"buttons","body":"Hola","buttons":[{"id":"a","title":"Si"}]}`),
	}); !errors.Is(err, core.ErrPermissionDenied) {
		t.Fatalf("untrusted caller: got %v, want ErrPermissionDenied", err)
	}

	// Extra JSON fields rejected by closed schema.
	reg := tools.New()
	if err := reg.Register(tl); err != nil {
		t.Fatalf("Register: %v", err)
	}
	res, err := tl.Call(t.Context(), core.Invocation{
		Identity: id,
		CallID:   "c-extra",
		Args:     json.RawMessage(`{"kind":"buttons","body":"Hola","buttons":[{"id":"a","title":"Si"}],"extra":1}`),
	})
	if err != nil || !res.IsError {
		t.Fatalf("extra field should return tool error: res=%+v err=%v", res, err)
	}

	// Valid reply buttons send succeeds.
	res, err = tl.Call(t.Context(), core.Invocation{
		Identity:       id,
		CallID:         "c-btn",
		IdempotencyKey: "k-btn",
		Args: json.RawMessage(`{
			"kind": "buttons",
			"header": "Entrega",
			"body": "Como deseas recibir tu pedido?",
			"buttons": [
				{"id": "home", "title": "Domicilio"},
				{"id": "pickup", "title": "Tienda"}
			]
		}`),
	})
	if err != nil || res.IsError {
		t.Fatalf("valid buttons: res=%+v err=%v", res, err)
	}
	if len(*sent) != 1 || (*sent)[0].Interactive == nil || (*sent)[0].Interactive.Kind != "buttons" {
		t.Fatalf("unexpected sent messages: %+v", *sent)
	}

	// >3 buttons and >20 rune button titles fail closed.
	badInputs := []struct {
		name string
		args string
	}{
		{"4_buttons", `{"kind":"buttons","body":"Pick","buttons":[{"id":"1","title":"A"},{"id":"2","title":"B"},{"id":"3","title":"C"},{"id":"4","title":"D"}]}`},
		{"title_21_runes", `{"kind":"buttons","body":"Pick","buttons":[{"id":"1","title":"áéíóú1234567890123456"}]}`},
		{"list_11_rows", `{"kind":"list","body":"Menu","button_text":"Ver","sections":[{"title":"S","rows":[
			{"id":"1","title":"R1"},{"id":"2","title":"R2"},{"id":"3","title":"R3"},{"id":"4","title":"R4"},{"id":"5","title":"R5"},
			{"id":"6","title":"R6"},{"id":"7","title":"R7"},{"id":"8","title":"R8"},{"id":"9","title":"R9"},{"id":"10","title":"R10"},
			{"id":"11","title":"R11"}]}]}`},
	}
	for _, tc := range badInputs {
		res, err := tl.Call(t.Context(), core.Invocation{Identity: id, CallID: tc.name, Args: json.RawMessage(tc.args)})
		if err != nil || !res.IsError {
			t.Errorf("%s: expected tool error, got res=%+v err=%v", tc.name, res, err)
		}
	}
}

func TestInteractive_CTAAllowlistFailsClosed(t *testing.T) {
	// 1. Empty allowlist fails closed for any CTA URL.
	tlNone, sentNone, id := setupSendOptions(t, nil)
	res, err := tlNone.Call(t.Context(), core.Invocation{
		Identity: id,
		CallID:   "c-none",
		Args:     json.RawMessage(`{"kind":"cta_url","body":"Ver","button_text":"Abrir","url":"https://shop.example.com/p"}`),
	})
	if err != nil || !res.IsError {
		t.Fatalf("empty allowlist must fail closed: res=%+v err=%v", res, err)
	}
	if len(*sentNone) != 0 {
		t.Fatalf("empty allowlist sent %d messages", len(*sentNone))
	}

	// 2. Configured allowlist permits exact and wildcard https, rejects http, foreign domain, private IP.
	tlAllow, sentAllow, id := setupSendOptions(t, []string{"shop.example.com", "*.pay.example.org"})
	rejected := []struct {
		name string
		url  string
	}{
		{"http_scheme", "http://shop.example.com/item"},
		{"foreign_domain", "https://evil.example.net/phish"},
		{"suffix_trick", "https://notshop.example.com/x"},
		{"private_ip", "https://127.0.0.1/secret"},
		{"userinfo", "https://shop.example.com@evil.example.net/"},
		{"custom_port", "https://shop.example.com:8443/item"},
	}
	for _, tc := range rejected {
		args, _ := json.Marshal(map[string]any{
			"kind": "cta_url", "body": "Link", "button_text": "Open", "url": tc.url,
		})
		res, err := tlAllow.Call(t.Context(), core.Invocation{Identity: id, CallID: tc.name, Args: args})
		if err != nil || !res.IsError {
			t.Errorf("%s (%s): expected rejection, got res=%+v err=%v", tc.name, tc.url, res, err)
		}
	}
	if len(*sentAllow) != 0 {
		t.Fatalf("rejected URLs must not send: %+v", *sentAllow)
	}

	// Allowed exact and wildcard HTTPS URLs succeed.
	for i, u := range []string{"https://shop.example.com/catalogo", "https://checkout.pay.example.org/ord/1"} {
		args, _ := json.Marshal(map[string]any{
			"kind": "cta_url", "body": "Link", "button_text": "Abrir", "url": u,
		})
		res, err := tlAllow.Call(t.Context(), core.Invocation{
			Identity:       id,
			CallID:         "ok-" + strings.Repeat("a", i+1),
			IdempotencyKey: "k-cta-" + strings.Repeat("a", i+1),
			Args:           args,
		})
		if err != nil || res.IsError {
			t.Fatalf("allowed URL %s failed: res=%+v err=%v", u, res, err)
		}
	}
	if len(*sentAllow) != 2 {
		t.Fatalf("got %d sent CTA messages, want 2", len(*sentAllow))
	}
}
