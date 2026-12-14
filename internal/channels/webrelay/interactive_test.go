package webrelay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestInteractive_WebRelayFallsBackToNumberedText(t *testing.T) {
	var mu sync.Mutex
	var texts []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			Text string `json:"text"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		texts = append(texts, body.Text)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"id": "out-iv"})
	}))
	defer server.Close()

	c, _ := build(t, server.URL)
	convID := strings.Repeat("b", 64)

	_, err := c.Send(context.Background(), core.OutboundMessage{
		IdempotencyKey: "wr-btn",
		TenantID:       tenant,
		Channel:        Kind,
		Account:        "studio",
		ChatID:         convID,
		Interactive: &core.Interactive{
			Kind: channels.InteractiveButtons,
			Body: "Confirma tu horario",
			Buttons: []core.InteractiveButton{
				{ID: "am", Title: "Manana"},
				{ID: "pm", Title: "Tarde"},
			},
		},
	})
	if err != nil {
		t.Fatalf("Send buttons: %v", err)
	}

	_, err = c.Send(context.Background(), core.OutboundMessage{
		IdempotencyKey: "wr-cta",
		TenantID:       tenant,
		Channel:        Kind,
		Account:        "studio",
		ChatID:         convID,
		Interactive: &core.Interactive{
			Kind:       channels.InteractiveCTAURL,
			Body:       "Ver tienda",
			ButtonText: "Abrir",
			URL:        "https://shop.example.com",
		},
	})
	if err != nil {
		t.Fatalf("Send cta: %v", err)
	}

	mu.Lock()
	gotTexts := append([]string(nil), texts...)
	mu.Unlock()
	if len(gotTexts) != 2 {
		t.Fatalf("got %d replies, want 2", len(gotTexts))
	}
	for _, want := range []string{"Confirma tu horario", "1. Manana", "2. Tarde"} {
		if !strings.Contains(gotTexts[0], want) {
			t.Errorf("buttons fallback %q missing %q", gotTexts[0], want)
		}
	}
	for _, want := range []string{"Ver tienda", "Abrir: https://shop.example.com"} {
		if !strings.Contains(gotTexts[1], want) {
			t.Errorf("cta fallback %q missing %q", gotTexts[1], want)
		}
	}

	// Invalid interactive fails closed.
	_, err = c.Send(context.Background(), core.OutboundMessage{
		IdempotencyKey: "wr-bad",
		TenantID:       tenant,
		Channel:        Kind,
		Account:        "studio",
		ChatID:         convID,
		Interactive:    &core.Interactive{Kind: channels.InteractiveButtons, Body: "x"},
	})
	if !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("invalid interactive: got %v, want ErrPermanent", err)
	}
}
