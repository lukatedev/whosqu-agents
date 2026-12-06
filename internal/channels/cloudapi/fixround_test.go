package cloudapi

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func inboundBody(phoneID string) string {
	return `{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{"metadata":{"phone_number_id":"` + phoneID +
		`"},"messages":[{"id":"wamid.x","from":"15550001111","type":"text","timestamp":"1750000000","text":{"body":"hola"}}]}}]}]}`
}

func postSigned(c *Channel, body string) int {
	r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
	r.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", []byte(body)))
	w := httptest.NewRecorder()
	c.Handler().ServeHTTP(w, r)
	return w.Code
}

// sfh #2: a webhook for another phone_number_id is acked, counted, logged
// (rate limited) and visible in Status.
func TestWebhook_UnknownPhoneNumberIDIsLoggedCountedAndInStatus(t *testing.T) {
	var logs bytes.Buffer
	p := testParams(t, "")
	p.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c.handle = func(context.Context, core.InboundMessage) error { return nil }
	if st := c.Status(t.Context()); strings.Contains(st.Detail, "unknown") {
		t.Fatal(st.Detail)
	}
	for range 3 {
		if code := postSigned(c, inboundBody("999000111")); code != http.StatusOK {
			t.Fatal(code)
		}
	}
	if n := c.unknownPhone.Load(); n != 3 {
		t.Fatal("dropped", n)
	}
	if strings.Count(logs.String(), "another phone_number_id") != 1 || !strings.Contains(logs.String(), "999000111") {
		t.Fatalf("want one rate-limited warning:\n%s", logs.String())
	}
	if st := c.Status(t.Context()); !strings.Contains(st.Detail, "unknown phone_number_id (3 dropped)") {
		t.Fatal(st.Detail)
	}
}

func TestWebhook_MessageWithoutIDOrSenderIsLogged(t *testing.T) {
	var logs bytes.Buffer
	p := testParams(t, "")
	p.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, _ := newCh(t.Context(), p)
	c.handle = func(context.Context, core.InboundMessage) error { return nil }
	body := strings.Replace(inboundBody("123456789"), `"id":"wamid.x"`, `"id":""`, 1)
	postSigned(c, body)
	if !strings.Contains(logs.String(), "no id or sender") {
		t.Fatal(logs.String())
	}
}

// sfh #8: a handler that never accepts cannot hold the request forever.
func TestWebhook_DeliverIsBoundedAnd503(t *testing.T) {
	old := deliverBudget
	deliverBudget = 150 * time.Millisecond
	defer func() { deliverBudget = old }()
	c, _ := newCh(t.Context(), testParams(t, ""))
	c.handle = func(context.Context, core.InboundMessage) error { return errors.New("db locked") }
	start := time.Now()
	if code := postSigned(c, inboundBody("123456789")); code != http.StatusServiceUnavailable {
		t.Fatal(code)
	}
	if time.Since(start) > 3*time.Second {
		t.Fatal("not bounded")
	}
}

func TestServerHasReadAndIdleTimeouts(t *testing.T) {
	c, _ := newCh(t.Context(), testParams(t, ""))
	s := c.newServer()
	if s.ReadTimeout == 0 || s.IdleTimeout == 0 || s.WriteTimeout <= deliverBudget {
		t.Fatal(s.ReadTimeout, s.IdleTimeout, s.WriteTimeout)
	}
}

// sfh #6: an expired or revoked token is retried and alerted, never dead-lettered.
func TestSend_ExpiredTokenIsRetryableWithAlert(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Error validating access token for +573001234567","type":"OAuthException","code":190,"error_subcode":463,"fbtrace_id":"AbC123"}}`)
	}))
	defer srv.Close()
	var logs bytes.Buffer
	p := testParams(t, srv.URL)
	p.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, _ := newCh(t.Context(), p)
	openWindow(t, c, "15550001111")
	_, err := c.Send(t.Context(), core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: "15550001111", Text: "hola", IdempotencyKey: "k1"})
	if err == nil || errors.Is(err, channels.ErrPermanent) || !errors.Is(err, errRetry) || !errors.Is(err, errAuth) {
		t.Fatal(err)
	}
	if !strings.Contains(err.Error(), "fbtrace_id AbC123") || !strings.Contains(err.Error(), "190/463") || strings.Contains(err.Error(), "573001234567") {
		t.Fatal(err)
	}
	if p.Audits.count("cloudapi_auth", "deny") != 1 || !strings.Contains(logs.String(), "level=ERROR") {
		t.Fatal(p.Audits.rows, logs.String())
	}
}

func TestParseAPIError_AuthAndNonJSON(t *testing.T) {
	for _, tc := range []struct{ status, code int }{{401, 0}, {403, 10}, {403, 200}, {400, 190}} {
		body := []byte("{}")
		if tc.code != 0 {
			body = []byte(`{"error":{"code":` + itoa(tc.code) + `}}`)
		}
		if err := parseAPIError(tc.status, body); !errors.Is(err, errRetry) || !errors.Is(err, errAuth) || errors.Is(err, channels.ErrPermanent) {
			t.Fatal(tc, err)
		}
	}
	err := parseAPIError(502, []byte("<html>bad gateway</html>"))
	if !errors.Is(err, errRetry) || !strings.Contains(err.Error(), "not a Graph API error") {
		t.Fatal(err)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

// sfh #7: the body of a download has its own deadline and says so.
func TestFetch_SlowBodyTimesOutWithDistinctError(t *testing.T) {
	old := mediaTimeout
	mediaTimeout = 200 * time.Millisecond
	defer func() { mediaTimeout = old }()
	var base string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v21.0/9001" {
			io.WriteString(w, `{"url":"`+base+`/dl","file_size":100}`)
			return
		}
		w.Header().Set("Content-Length", "100")
		w.Write([]byte("start"))
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer srv.Close()
	base = srv.URL
	c, _ := newCh(t.Context(), testParams(t, srv.URL))
	rc, err := c.Fetch(t.Context(), core.Attachment{Ref: "9001"})
	if err != nil {
		t.Fatal(err)
	}
	defer rc.Close()
	_, err = io.ReadAll(rc)
	if err == nil || !strings.Contains(err.Error(), "media download body timed out") || !errors.Is(err, context.DeadlineExceeded) {
		t.Fatal(err)
	}
}

func TestCheckTemplate_IsExported(t *testing.T) {
	if err := CheckTemplate(core.Template{Name: "Bad Name", Language: "es_CO"}); !errors.Is(err, ErrInvalidTemplate) {
		t.Fatal(err)
	}
	if err := CheckTemplate(core.Template{Name: "hello_world", Language: "es_CO", Parameters: []string{"Ana"}}); err != nil {
		t.Fatal(err)
	}
}
