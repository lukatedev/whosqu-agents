package cloudapi

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const testChat = "15550004444"

type fakeTransport func(*http.Request) (*http.Response, error)

func (f fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func channelForStateTest(t *testing.T, p params, now *time.Time, sends *int) *Channel {
	t.Helper()
	ch, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c := ch
	c.now = func() time.Time { return *now }
	c.handle = func(context.Context, core.InboundMessage) error { return nil }
	c.client.Transport = fakeTransport(func(*http.Request) (*http.Response, error) {
		*sends += 1
		body := fmt.Sprintf(`{"messages":[{"id":"wamid.%s.%d"}]}`, testChat, *sends)
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return c
}

func stateWebhook(t *testing.T, c *Channel, value string, signed bool, want int) {
	t.Helper()
	value = `{"metadata":{"phone_number_id":"123456789"},` + strings.TrimPrefix(value, "{")
	body := `{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":` + value + `}]}]}`
	r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/webhook", strings.NewReader(body))
	signingKey := "bad-signature"
	if signed {
		signingKey = "test-app-secret"
	}
	r.Header.Set("X-Hub-Signature-256", signBody(signingKey, []byte(body)))
	w := httptest.NewRecorder()
	c.Handler().ServeHTTP(w, r)
	if w.Code != want {
		t.Fatalf("webhook status = %d, want %d (%s)", w.Code, want, w.Body)
	}
}

func inboundValue(kind string, timestamp int64) string {
	return fmt.Sprintf(`{"messages":[{"id":"wamid.in.%d","from":%q,"type":%q,"timestamp":"%d"}]}`, timestamp, testChat, kind, timestamp)
}

func outboundForStateTest() core.OutboundMessage {
	return core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: testChat, Text: "test content"}
}

// F-077: the service window survives restart and expires from the newest user message.
func TestF077WindowRestart(t *testing.T) {
	ctx := t.Context()
	p := testParams(t, "")
	now := time.Unix(1750000000, 0)
	var sends int
	c := channelForStateTest(t, p, &now, &sends)
	stateWebhook(t, c, inboundValue("text", now.Unix()), true, http.StatusOK)
	stateWebhook(t, c, inboundValue("text", now.Add(-25*time.Hour).Unix()), true, http.StatusOK)
	oldDB, release, err := p.Deps.OpenAgentDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if err := oldDB.Close(); err != nil {
		t.Fatal(err)
	}
	db := openTestDB(t, filepath.Join(p.Dir, "agent.db"))
	p.Deps.OpenAgentDB = func(context.Context) (*sql.DB, func(), error) { return db, func() {}, nil }
	c = channelForStateTest(t, p, &now, &sends)
	now = now.Add(23 * time.Hour)
	id, err := c.Send(ctx, outboundForStateTest())
	if err != nil {
		t.Fatalf("send after restart: %v", err)
	}
	stateWebhook(t, c, fmt.Sprintf(`{"statuses":[{"id":%q,"status":"read","recipient_id":%q,"timestamp":"%d"}]}`, id, testChat, now.Unix()), true, http.StatusOK)
	stateWebhook(t, c, inboundValue("system", now.Unix()), true, http.StatusOK)
	stateWebhook(t, c, inboundValue("text", now.Add(time.Hour).Unix()), true, http.StatusOK)
	now = now.Add(time.Hour)
	if _, err := c.Send(ctx, outboundForStateTest()); !errors.Is(err, channels.ErrPermanent) || sends != 1 {
		t.Fatalf("send at expiry: sends=%d err=%v", sends, err)
	}
}

// F-077: a storage error blocks outbound traffic and still hands off inbound messages.
func TestF077WindowStorageFailure(t *testing.T) {
	p := testParams(t, "")
	p.Deps.OpenAgentDB = func(context.Context) (*sql.DB, func(), error) { return nil, nil, errors.New("unavailable") }
	now := time.Unix(1750000000, 0)
	var sends, received int
	c := channelForStateTest(t, p, &now, &sends)
	c.handle = func(context.Context, core.InboundMessage) error { received++; return nil }
	stateWebhook(t, c, inboundValue("text", now.Unix()), true, http.StatusOK)
	_, err := c.Send(t.Context(), outboundForStateTest())
	// 2.6: a storage failure is temporary (the outbox retries), never a permanent drop.
	if received != 1 || sends != 0 || errors.Is(err, channels.ErrPermanent) || !errors.Is(err, errRetry) {
		t.Fatalf("received=%d sends=%d err=%v", received, sends, err)
	}
}

// F-077: signed callbacks advance only matching sends, and failures are redacted and never retried.
func TestF077DeliveryStatus(t *testing.T) {
	ctx := t.Context()
	p := testParams(t, "")
	now := time.Unix(1750000000, 0)
	var sends int
	c := channelForStateTest(t, p, &now, &sends)
	stateWebhook(t, c, inboundValue("text", now.Unix()), true, http.StatusOK)
	msg := outboundForStateTest()
	msg.Text = strings.Repeat("x", maxTextUnits+1)
	first, err := c.Send(ctx, msg)
	if err != nil || sends != 2 {
		t.Fatalf("split send: sends=%d err=%v", sends, err)
	}
	second := fmt.Sprintf("wamid.%s.2", testChat)
	db, release, err := p.Deps.OpenAgentDB(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	status := func(id, state string, signed bool, want int) {
		t.Helper()
		value := fmt.Sprintf(`{"statuses":[{"id":%q,"status":%q,"recipient_id":%q,"errors":[{"code":131026,"title":"private callback text"}]}]}`, id, state, testChat)
		stateWebhook(t, c, value, signed, want)
	}
	check := func(id string, wantRank int, wantCode sql.NullInt64) {
		t.Helper()
		var rank int
		var code sql.NullInt64
		if err := db.QueryRow(`SELECT status, failure_code FROM cloudapi_delivery WHERE platform_id = ?`, id).Scan(&rank, &code); err != nil || rank != wantRank || code != wantCode {
			t.Fatalf("delivery status = %d, code = %v, err = %v", rank, code, err)
		}
	}
	status(first, "read", false, http.StatusUnauthorized)
	check(first, 0, sql.NullInt64{})
	status("unknown", "failed", true, http.StatusOK)
	status(first, "read", true, http.StatusOK)
	status(first, "delivered", true, http.StatusOK)
	status(first, "read", true, http.StatusOK)
	status(first, "sent", true, http.StatusOK)
	check(first, 4, sql.NullInt64{})
	status(second, "sent", true, http.StatusOK)
	check(second, 1, sql.NullInt64{})
	status(second, "failed", true, http.StatusOK)
	status(second, "failed", true, http.StatusOK)
	status(second, "sent", true, http.StatusOK)
	failureCode := sql.NullInt64{Int64: 131026, Valid: true}
	check(second, 2, failureCode)
	status(second, "delivered", true, http.StatusOK)
	check(second, 3, failureCode)
	status(first, "failed", true, http.StatusOK)
	status(first, "failed", true, http.StatusOK)
	check(first, 4, failureCode)
	var tracked int
	if err := db.QueryRow(`SELECT count(*) FROM cloudapi_delivery`).Scan(&tracked); err != nil {
		t.Fatal(err)
	}
	audits, failures := p.Audits.count("cloudapi_delivery", ""), p.Audits.count("cloudapi_delivery", "deny")
	var reason string
	for _, r := range p.Audits.rows {
		if r.stage == "cloudapi_delivery" && r.decision == "deny" {
			reason = r.reason
		}
	}
	detail := "provider error code 131026"
	if tracked != 2 || audits != 5 || failures != 2 || sends != 2 || reason != "delivery 1 failed (current status: read); provider error code 131026" {
		t.Fatalf("tracked=%d audits=%d failures=%d sends=%d reason=%q detail=%q", tracked, audits, failures, sends, reason, detail)
	}
}
