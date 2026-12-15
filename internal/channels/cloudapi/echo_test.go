package cloudapi

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type echoRec struct {
	mu   sync.Mutex
	got  []core.InboundMessage
	fail error
}

func (e *echoRec) Echo(_ context.Context, m core.InboundMessage) error {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.fail != nil {
		return e.fail
	}
	e.got = append(e.got, m)
	return nil
}
func (e *echoRec) Read(context.Context, string, string, []string) error { return nil }
func (e *echoRec) Degraded(context.Context, string, string, string)     {}

const echoPayload = `{"object":"whatsapp_business_account","entry":[{"id":"waba1","changes":[{"field":"smb_message_echoes","value":{
 "messaging_product":"whatsapp","metadata":{"display_phone_number":"573000000000","phone_number_id":"%s"},
 "message_echoes":[{"from":"573000000000","to":"573001112233","id":"wamid.echo1","timestamp":"1750000000","type":"text","text":{"body":"hola desde el telefono"}}]}}]}]}`

func echoRequest(t *testing.T, c *Channel, phone string, sign bool) *httptest.ResponseRecorder {
	t.Helper()
	body := bytes.Replace([]byte(echoPayload), []byte("%s"), []byte(phone), 1)
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	if sign {
		req.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", body))
	} else {
		req.Header.Set("X-Hub-Signature-256", "sha256=00")
	}
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, req)
	return rec
}

func newEchoChannel(t *testing.T, obs *echoRec) *Channel {
	t.Helper()
	p := testParams(t, "")
	p.Deps.Observer = obs
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return time.Unix(1750000100, 0).UTC() }
	c.handle = func(context.Context, core.InboundMessage) error {
		t.Error("an echo must never reach the inbound handler")
		return nil
	}
	return c
}

func TestEcho_CloudAPIWebhookReportsSMBEcho(t *testing.T) {
	obs := &echoRec{}
	c := newEchoChannel(t, obs)
	if rec := echoRequest(t, c, "123456789", true); rec.Code != http.StatusOK {
		t.Fatalf("code=%d", rec.Code)
	}
	if len(obs.got) != 1 {
		t.Fatalf("echoes=%d", len(obs.got))
	}
	m := obs.got[0]
	if m.ChatID != "573001112233" || m.SenderID != "573000000000" || m.PlatformID != "wamid.echo1" ||
		m.Text != "hola desde el telefono" || m.Channel != "cloudapi" || m.Account != "biz-1" || m.SentAt.Unix() != 1750000000 {
		t.Fatalf("echo=%+v", m)
	}
}

func TestEcho_CloudAPIWebhookBadSignatureAndOtherNumberDropped(t *testing.T) {
	obs := &echoRec{}
	c := newEchoChannel(t, obs)
	if rec := echoRequest(t, c, "123456789", false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("bad signature code=%d", rec.Code)
	}
	if rec := echoRequest(t, c, "999", true); rec.Code != http.StatusOK {
		t.Fatalf("other phone code=%d", rec.Code)
	}
	if len(obs.got) != 0 {
		t.Fatalf("echo accepted: %+v", obs.got)
	}
}

func TestEcho_CloudAPIWebhookStoreFailureAnswers503(t *testing.T) {
	obs := &echoRec{fail: errors.New("db down")}
	c := newEchoChannel(t, obs)
	if rec := echoRequest(t, c, "123456789", true); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("code=%d", rec.Code)
	}
}

func TestEcho_CloudAPIEchoFromOtherNumberDropped(t *testing.T) {
	obs := &echoRec{}
	c := newEchoChannel(t, obs)
	body := bytes.Replace(bytes.Replace([]byte(echoPayload), []byte("%s"), []byte("123456789"), 1),
		[]byte(`"from":"573000000000"`), []byte(`"from":"573009999999"`), 1)
	req := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	req.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", body))
	rec := httptest.NewRecorder()
	c.Handler().ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || len(obs.got) != 0 {
		t.Fatalf("code=%d echoes=%+v", rec.Code, obs.got)
	}
}
