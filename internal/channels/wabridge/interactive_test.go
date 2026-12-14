package wabridge

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestInteractive_BridgeFallsBackToNumberedText(t *testing.T) {
	b := newBridge(t, 0o600)
	env := newEnv(t, b.path)
	ch, err := New(context.Background(), env.cfg, env.deps)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	stop := runChannel(t, ch, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, ch)
	ctx := context.Background()

	cases := []struct {
		name  string
		iv    *core.Interactive
		wants []string
	}{
		{
			name: "buttons",
			iv: &core.Interactive{
				Kind: channels.InteractiveButtons,
				Body: "Elige una opcion",
				Buttons: []core.InteractiveButton{
					{ID: "opt1", Title: "Domicilio"},
					{ID: "opt2", Title: "Tienda"},
				},
			},
			wants: []string{"Elige una opcion", "1. Domicilio", "2. Tienda"},
		},
		{
			name: "list",
			iv: &core.Interactive{
				Kind:       channels.InteractiveList,
				Body:       "Catalogo",
				ButtonText: "Ver",
				Sections: []core.InteractiveSection{
					{Title: "Bebidas", Rows: []core.InteractiveRow{{ID: "r1", Title: "Cafe", Description: "Caliente"}}},
					{Title: "Postres", Rows: []core.InteractiveRow{{ID: "r2", Title: "Torta"}}},
				},
			},
			wants: []string{"Catalogo", "Bebidas:", "1. Cafe - Caliente", "Postres:", "2. Torta"},
		},
		{
			name: "cta_url",
			iv: &core.Interactive{
				Kind:       channels.InteractiveCTAURL,
				Body:       "Paga aqui",
				ButtonText: "Ir al pago",
				URL:        "https://pay.example.com/123",
			},
			wants: []string{"Paga aqui", "Ir al pago: https://pay.example.com/123"},
		},
	}

	for _, tc := range cases {
		msg := core.OutboundMessage{
			IdempotencyKey: "br-" + tc.name,
			TenantID:       tenant,
			Channel:        Kind,
			Account:        ch.Account(),
			ChatID:         "573001112233@s.whatsapp.net",
			Interactive:    tc.iv,
		}
		if _, err := ch.Send(ctx, msg); err != nil {
			t.Fatalf("%s: Send: %v", tc.name, err)
		}
	}

	b.mu.Lock()
	var texts []string
	for i, m := range b.methods {
		if m == "send" {
			if txt, ok := b.calls[i]["text"].(string); ok {
				texts = append(texts, txt)
			}
		}
	}
	b.mu.Unlock()
	if len(texts) != len(cases) {
		t.Fatalf("got %d sends, want %d", len(texts), len(cases))
	}
	for i, tc := range cases {
		for _, want := range tc.wants {
			if !strings.Contains(texts[i], want) {
				t.Errorf("%s: fallback text %q missing %q", tc.name, texts[i], want)
			}
		}
	}

	// Invalid interactive fails closed.
	_, err = ch.Send(ctx, core.OutboundMessage{
		IdempotencyKey: "br-invalid",
		TenantID:       tenant,
		Channel:        Kind,
		Account:        ch.Account(),
		ChatID:         "573001112233@s.whatsapp.net",
		Interactive:    &core.Interactive{Kind: "bad", Body: "x"},
	})
	if !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("invalid interactive: got %v, want ErrPermanent", err)
	}
}
