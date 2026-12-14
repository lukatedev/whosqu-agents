package cloudapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestInteractive_CloudAPISendsNativePayloads(t *testing.T) {
	var mu sync.Mutex
	var got []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("decode body: %v", err)
			http.Error(w, "bad", 400)
			return
		}
		mu.Lock()
		got = append(got, body)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.interactive.1"}]}`))
	}))
	defer srv.Close()

	p := testParams(t, srv.URL)
	ch, err := newCh(context.Background(), p)
	if err != nil {
		t.Fatalf("newCh: %v", err)
	}
	if err := ch.recordInbound(context.Background(), []string{"573001112233"}, time.Now()); err != nil {
		t.Fatalf("recordInbound: %v", err)
	}

	cases := []struct {
		name string
		iv   *core.Interactive
		want string // interactive.type
	}{
		{
			name: "buttons",
			iv: &core.Interactive{
				Kind:   channels.InteractiveButtons,
				Header: "Entrega",
				Body:   "Como prefieres recibir tu pedido?",
				Footer: "Tienda Demo",
				Buttons: []core.InteractiveButton{
					{ID: "ship_home", Title: "Domicilio"},
					{ID: "ship_store", Title: "Recoger en tienda"},
				},
			},
			want: "button",
		},
		{
			name: "list",
			iv: &core.Interactive{
				Kind:       channels.InteractiveList,
				Body:       "Elige una categoria:",
				ButtonText: "Ver opciones",
				Sections: []core.InteractiveSection{
					{
						Title: "Ropa",
						Rows: []core.InteractiveRow{
							{ID: "cat_camisas", Title: "Camisas", Description: "Algodon"},
							{ID: "cat_gorras", Title: "Gorras"},
						},
					},
				},
			},
			want: "list",
		},
		{
			name: "cta_url",
			iv: &core.Interactive{
				Kind:       channels.InteractiveCTAURL,
				Body:       "Consulta nuestro catalogo completo:",
				ButtonText: "Abrir catalogo",
				URL:        "https://shop.example.com/catalogo",
			},
			want: "cta_url",
		},
	}

	for i, tc := range cases {
		msg := core.OutboundMessage{
			IdempotencyKey: "iv-" + tc.name,
			TenantID:       testTenant,
			Channel:        "cloudapi",
			Account:        "biz-1",
			ChatID:         "573001112233",
			Interactive:    tc.iv,
		}
		id, err := ch.Send(context.Background(), msg)
		if err != nil {
			t.Fatalf("%s: Send: %v", tc.name, err)
		}
		if id != "wamid.interactive.1" {
			t.Fatalf("%s: got id %q", tc.name, id)
		}
		mu.Lock()
		payload := got[i]
		mu.Unlock()
		if payload["type"] != "interactive" {
			t.Fatalf("%s: payload type = %v, want interactive", tc.name, payload["type"])
		}
		ivObj, _ := payload["interactive"].(map[string]any)
		if ivObj == nil || ivObj["type"] != tc.want {
			t.Fatalf("%s: interactive.type = %v, want %q (payload=%v)", tc.name, ivObj, tc.want, payload)
		}
	}
}

func TestInteractive_CloudAPIValidatesLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("invalid interactive message must not hit the API")
		w.WriteHeader(500)
	}))
	defer srv.Close()

	p := testParams(t, srv.URL)
	ch, err := newCh(context.Background(), p)
	if err != nil {
		t.Fatalf("newCh: %v", err)
	}
	if err := ch.recordInbound(context.Background(), []string{"573001112233"}, time.Now()); err != nil {
		t.Fatalf("recordInbound: %v", err)
	}

	tooManyRows := make([]core.InteractiveRow, 11)
	for i := range tooManyRows {
		tooManyRows[i] = core.InteractiveRow{ID: "r" + string(rune('a'+i)), Title: "Row"}
	}

	bad := []struct {
		name string
		iv   *core.Interactive
	}{
		{
			name: "4_buttons",
			iv: &core.Interactive{
				Kind: channels.InteractiveButtons,
				Body: "Pick one",
				Buttons: []core.InteractiveButton{
					{ID: "1", Title: "A"},
					{ID: "2", Title: "B"},
					{ID: "3", Title: "C"},
					{ID: "4", Title: "D"},
				},
			},
		},
		{
			name: "button_title_over_20_runes",
			iv: &core.Interactive{
				Kind: channels.InteractiveButtons,
				Body: "Pick one",
				Buttons: []core.InteractiveButton{
					{ID: "1", Title: "123456789012345678901"},
				},
			},
		},
		{
			name: "list_over_10_rows",
			iv: &core.Interactive{
				Kind:       channels.InteractiveList,
				Body:       "Pick",
				ButtonText: "Menu",
				Sections:   []core.InteractiveSection{{Title: "All", Rows: tooManyRows}},
			},
		},
		{
			name: "cta_http_rejected",
			iv: &core.Interactive{
				Kind:       channels.InteractiveCTAURL,
				Body:       "Visit",
				ButtonText: "Go",
				URL:        "http://shop.example.com",
			},
		},
		{
			name: "unknown_kind",
			iv: &core.Interactive{
				Kind: "carousel",
				Body: "Hello",
			},
		},
	}

	for _, tc := range bad {
		msg := core.OutboundMessage{
			IdempotencyKey: "bad-" + tc.name,
			TenantID:       testTenant,
			Channel:        "cloudapi",
			Account:        "biz-1",
			ChatID:         "573001112233",
			Interactive:    tc.iv,
		}
		_, err := ch.Send(context.Background(), msg)
		if !errors.Is(err, channels.ErrPermanent) {
			t.Errorf("%s: got err=%v, want ErrPermanent", tc.name, err)
		}
	}
}

func TestInteractive_CloudAPIInboundButtonAndListReplyMapping(t *testing.T) {
	p := testParams(t, "https://graph.facebook.com")
	ch, err := newCh(context.Background(), p)
	if err != nil {
		t.Fatalf("newCh: %v", err)
	}
	var received []core.InboundMessage
	ch.handle = func(_ context.Context, m core.InboundMessage) error {
		received = append(received, m)
		return nil
	}

	payload := map[string]any{
		"object": "whatsapp_business_account",
		"entry": []any{
			map[string]any{
				"id": "entry-1",
				"changes": []any{
					map[string]any{
						"field": "messages",
						"value": map[string]any{
							"metadata": map[string]any{"phone_number_id": "123456789"},
							"contacts": []any{map[string]any{"wa_id": "573001112233", "profile": map[string]any{"name": "Ana"}}},
							"messages": []any{
								map[string]any{
									"from":      "573001112233",
									"id":        "wamid.btn.1",
									"timestamp": "1735000000",
									"type":      "interactive",
									"interactive": map[string]any{
										"type":         "button_reply",
										"button_reply": map[string]any{"id": "ship_home", "title": "Domicilio"},
									},
								},
								map[string]any{
									"from":      "573001112233",
									"id":        "wamid.list.1",
									"timestamp": "1735000001",
									"type":      "interactive",
									"interactive": map[string]any{
										"type":       "list_reply",
										"list_reply": map[string]any{"id": "cat_camisas", "title": "Camisas"},
									},
								},
							},
						},
					},
				},
			},
		},
	}
	raw, _ := json.Marshal(payload)
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(raw))
	req.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", raw))
	rec := httptest.NewRecorder()
	ch.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("webhook status = %d: %s", rec.Code, rec.Body.String())
	}
	if len(received) != 2 {
		t.Fatalf("received %d messages, want 2", len(received))
	}
	if !strings.Contains(received[0].Text, "Domicilio") || !strings.Contains(received[0].Text, "ship_home") {
		t.Errorf("button reply text = %q, want title and id", received[0].Text)
	}
	if !strings.Contains(received[1].Text, "Camisas") || !strings.Contains(received[1].Text, "cat_camisas") {
		t.Errorf("list reply text = %q, want title and id", received[1].Text)
	}
}
