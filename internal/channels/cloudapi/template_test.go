package cloudapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type optInFunc func(OptInQuery) (bool, error)

func (f optInFunc) TemplateOptIn(_ context.Context, db *sql.DB, q OptInQuery) (bool, error) {
	if db == nil {
		return false, errors.New("no database")
	}
	return f(q)
}

func templateMessage() core.OutboundMessage {
	return core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: testChat,
		Template: &core.Template{Name: "order_ready", Language: "es_CO", Parameters: []string{"Pedido 12", "mañana"}}}
}

// recordingChannel answers every send with a new message id and keeps the bodies.
func recordingChannel(t *testing.T, p params, optIn OptIn) (*Channel, *[]map[string]any) {
	t.Helper()
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c.optIn = optIn
	var bodies []map[string]any
	c.client.Transport = fakeTransport(func(r *http.Request) (*http.Response, error) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		bodies = append(bodies, m)
		body := fmt.Sprintf(`{"messages":[{"id":"wamid.t.%d"}]}`, len(bodies))
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return c, &bodies
}

func auditCount(t *testing.T, p params, stage, decision string) int {
	t.Helper()
	return p.Audits.count(stage, decision)
}

// F-084: an approved template goes out without an open window after the opt-in
// check; free-form text stays blocked; no opt-in check or no opt-in refuses.
func TestF084TemplateOutsideWindow(t *testing.T) {
	ctx := t.Context()
	p := testParams(t, "")
	var asked []OptInQuery
	c, bodies := recordingChannel(t, p, optInFunc(func(q OptInQuery) (bool, error) {
		asked = append(asked, q)
		return q.ChatID == testChat, nil
	}))

	if _, err := c.Send(ctx, outboundForStateTest()); !errors.Is(err, channels.ErrPermanent) || len(*bodies) != 0 {
		t.Fatalf("free-form text outside the window: err=%v sends=%d", err, len(*bodies))
	}
	id, err := c.Send(ctx, templateMessage())
	if err != nil || id != "wamid.t.1" {
		t.Fatalf("template: id=%q err=%v", id, err)
	}
	got, _ := json.Marshal((*bodies)[0])
	want := `{"messaging_product":"whatsapp","recipient_type":"individual","template":{"components":[{"parameters":[{"text":"Pedido 12","type":"text"},{"text":"mañana","type":"text"}],"type":"body"}],"language":{"code":"es_CO"},"name":"order_ready"},"to":"15550004444","type":"template"}`
	if string(got) != want {
		t.Fatalf("payload:\n%s\nwant\n%s", got, want)
	}
	if len(asked) != 1 || asked[0] != (OptInQuery{Tenant: testTenant, Account: "biz-1", PhoneNumberID: "123456789", ChatID: testChat}) {
		t.Fatalf("opt-in query %+v", asked)
	}

	other := templateMessage()
	other.ChatID = "15550009999"
	if _, err := c.Send(ctx, other); !errors.Is(err, channels.ErrPermanent) || len(*bodies) != 1 {
		t.Fatalf("no opt-in: err=%v sends=%d", err, len(*bodies))
	}
	bad := templateMessage()
	bad.Template.Parameters = []string{"two\nlines"}
	if _, err := c.Send(ctx, bad); !errors.Is(err, channels.ErrPermanent) || len(*bodies) != 1 {
		t.Fatalf("invalid parameter: err=%v", err)
	}
	mixed := templateMessage()
	mixed.Text = "free text"
	if _, err := c.Send(ctx, mixed); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("template with text: err=%v", err)
	}

	// Not wired, or a failing check: fail closed.
	for _, optIn := range []OptIn{nil, optInFunc(func(OptInQuery) (bool, error) { return true, errors.New("down") })} {
		unwired, sent := recordingChannel(t, p, optIn)
		if _, err := unwired.Send(ctx, templateMessage()); !errors.Is(err, channels.ErrPermanent) || len(*sent) != 0 {
			t.Fatalf("fail closed: err=%v sends=%d", err, len(*sent))
		}
	}
	if allow, deny := auditCount(t, p, "cloudapi_template", "allow"), auditCount(t, p, "cloudapi_template", "deny"); allow != 1 || deny != 3 {
		t.Fatalf("audit allow=%d deny=%d", allow, deny)
	}

	var kind string
	db, release, _ := p.Deps.OpenAgentDB(ctx)
	defer release()
	if err := db.QueryRow("SELECT kind FROM cloudapi_delivery WHERE platform_id = 'wamid.t.1'").Scan(&kind); err != nil || kind != "template" {
		t.Fatalf("delivery kind %q err %v", kind, err)
	}
}

// F-085: Meta error codes decide between retry with backoff and a permanent
// failure, and a send whose outcome is unknown is never repeated.
func TestF085ErrorClassification(t *testing.T) {
	for code, retry := range map[int]bool{
		130429: true, 131056: true, 80007: true, 131000: true, 131016: true, 133004: true, 2: true, 4: true,
		131047: false, 131048: false, 131026: false, 131049: false, 131050: false, 130403: false,
		132000: false, 132001: false, 132007: false, 132012: false, 132015: false, 132016: false,
	} {
		for _, status := range []int{400, 500} {
			err := parseAPIError(status, []byte(fmt.Sprintf(`{"error":{"code":%d,"message":"(#%d) private text"}}`, code, code)))
			if errors.Is(err, channels.ErrPermanent) == retry || errors.Is(err, errRetry) != retry {
				t.Fatalf("code %d status %d: %v", code, status, err)
			}
			if strings.Contains(err.Error(), "private") {
				t.Fatalf("error echoes provider text: %v", err)
			}
		}
	}
	// Unknown codes follow the HTTP status.
	for status, retry := range map[int]bool{429: true, 503: true, 400: false, 401: false} {
		if err := parseAPIError(status, []byte(`{"error":{"code":999999}}`)); errors.Is(err, channels.ErrPermanent) == retry {
			t.Fatalf("status %d: %v", status, err)
		}
	}

	ctx := t.Context()
	p := testParams(t, "")
	c, _ := recordingChannel(t, p, optInFunc(func(OptInQuery) (bool, error) { return true, nil }))
	c.client = channels.HTTPClient(5 * time.Second)

	// Meta read the request and the connection dropped: the outcome is unknown.
	var hits atomic.Int32
	drop := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		_, _ = io.ReadAll(r.Body)
		conn, _, _ := w.(http.Hijacker).Hijack()
		conn.Close()
	}))
	defer drop.Close()
	c.baseURL = drop.URL
	if _, err := c.Send(ctx, templateMessage()); !errors.Is(err, channels.ErrPermanent) || hits.Load() != 1 {
		t.Fatalf("dropped after write: hits=%d err=%v", hits.Load(), err)
	}
	if n := auditCount(t, p, "cloudapi_send", "deny"); n != 1 {
		t.Fatalf("unknown outcome audits %d", n)
	}

	// Accepted without a readable id: never repeated either.
	garbled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "{") }))
	defer garbled.Close()
	c.baseURL = garbled.URL
	if _, err := c.Send(ctx, templateMessage()); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("garbled success: %v", err)
	}

	// Nothing reached Meta: retried.
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	c.baseURL = "http://" + ln.Addr().String()
	ln.Close()
	if _, err := c.Send(ctx, templateMessage()); errors.Is(err, channels.ErrPermanent) || !errors.Is(err, errRetry) {
		t.Fatalf("connection refused: %v", err)
	}
}

// F-086: sends respect the per-number throughput and the per-recipient pair
// limit; a send that would wait past its deadline is retried later.
func TestF086SendRateLimits(t *testing.T) {
	for _, opt := range []map[string]string{
		{"rate_per_second": "0"}, {"rate_per_second": "x"}, {"pair_interval": "-1s"}, {"pair_burst": "0"},
	} {
		if _, err := newSendLimits(opt); err == nil {
			t.Fatalf("%v accepted", opt)
		}
	}
	l, err := newSendLimits(nil)
	if err != nil || float64(l.number.Limit()) != 80 || l.number.Burst() != 80 || l.pairBurst != 45 || l.pairEvery != 1/6.0 {
		t.Fatalf("defaults: %v %v", l, err)
	}

	ctx := t.Context()
	p := testParams(t, "")
	p.Config.Options["pair_interval"] = "1h"
	p.Config.Options["pair_burst"] = "2"
	c, bodies := recordingChannel(t, p, optInFunc(func(OptInQuery) (bool, error) { return true, nil }))
	short := func() context.Context {
		ctx, cancel := context.WithTimeout(ctx, 200*time.Millisecond)
		t.Cleanup(cancel)
		return ctx
	}
	for range 2 {
		if _, err := c.Send(short(), templateMessage()); err != nil {
			t.Fatal(err)
		}
	}
	_, err = c.Send(short(), templateMessage())
	if errors.Is(err, channels.ErrPermanent) || !errors.Is(err, errRetry) || len(*bodies) != 2 {
		t.Fatalf("pair limit: sends=%d err=%v", len(*bodies), err)
	}
	other := templateMessage()
	other.ChatID = "15550007777"
	if _, err := c.Send(short(), other); err != nil {
		t.Fatalf("another recipient waits for nobody: %v", err)
	}

	p.Config.Options["rate_per_second"] = "0.5"
	c, bodies = recordingChannel(t, p, optInFunc(func(OptInQuery) (bool, error) { return true, nil }))
	if _, err := c.Send(short(), templateMessage()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Send(short(), other); !errors.Is(err, errRetry) || len(*bodies) != 1 {
		t.Fatalf("number limit: sends=%d err=%v", len(*bodies), err)
	}
}

// F-087: delivered service messages per number and month, the free tier, Meta's
// pricing object and a dated price, with an unknown cost when none applies.
func TestF087ServiceUsage(t *testing.T) {
	ctx := t.Context()
	p := testParams(t, "")
	p.Config.Options["free_service_messages"] = "2"
	p.Config.Options["billing_timezone"] = "America/Bogota"
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	var sends int
	c := channelForStateTest(t, p, &now, &sends)
	chats := []string{"573000000001", "573000000002", "573000000003", "15550001111"}
	for _, chat := range chats {
		stateWebhook(t, c, fmt.Sprintf(`{"messages":[{"id":"in.%s","from":%q,"type":"text","timestamp":"%d"}]}`, chat, chat, now.Unix()), true, http.StatusOK)
	}
	var ids []string
	for _, chat := range chats {
		msg := outboundForStateTest()
		msg.ChatID = chat
		id, err := c.Send(ctx, msg)
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, id)
	}
	status := func(id, state, pricing string, at time.Time) {
		t.Helper()
		v := fmt.Sprintf(`{"statuses":[{"id":%q,"status":%q,"timestamp":"%d"%s}]}`, id, state, at.Unix(), pricing)
		stateWebhook(t, c, v, true, http.StatusOK)
	}
	free := `,"pricing":{"billable":false,"pricing_model":"PMP","type":"free_customer_service","category":"service","subtype":"free_tier"}`
	// Two free deliveries reported by Meta, one estimated past the free tier,
	// one past the tier to a market without a price.
	status(ids[0], "delivered", free, now)
	status(ids[1], "sent", "", now)
	status(ids[1], "read", free, now.Add(time.Minute))
	status(ids[2], "delivered", "", now.Add(2*time.Minute))
	status(ids[2], "delivered", "", now.Add(time.Hour)) // a repeat keeps the first time

	specs := []UsageSpec{{Account: "biz-1", PhoneNumberID: "123456789", Options: map[string]string{"free_service_messages": "2", "billing_timezone": "America/Bogota"}}}
	db, release, _ := p.Deps.OpenAgentDB(ctx)
	defer release()
	usage, err := Usage(ctx, specs, "UTC", db, 2, now)
	if err != nil || len(usage) != 1 {
		t.Fatalf("usage %+v err %v", usage, err)
	}
	u := usage[0]
	if u.Month != "2026-11" || u.Timezone != "America/Bogota" || u.PhoneNumberID != "123456789" || u.ServiceMessages != 3 ||
		u.FreeTier != 2 || u.BillableService != 1 || u.ReportedByMeta != 2 || u.UnpricedBillable != 0 ||
		u.CostMicro == nil || *u.CostMicro != 2_945_500 || *u.Price != defaultPrice {
		t.Fatalf("usage %+v", u)
	}

	status(ids[3], "delivered", "", now.Add(3*time.Minute))
	usage, _ = Usage(ctx, specs, "UTC", db, 2, now)
	if u := usage[0]; u.BillableService != 2 || u.UnpricedBillable != 1 || u.CostMicro != nil {
		t.Fatalf("unpriced market: %+v", u)
	}
	// Meta's pricing object overrides the estimate.
	status(ids[3], "delivered", `,"pricing":{"billable":false,"category":"service","type":"free_customer_service"}`, now)
	usage, _ = Usage(ctx, specs, "UTC", db, 2, now)
	if u := usage[0]; u.BillableService != 1 || u.CostMicro == nil {
		t.Fatalf("pricing object: %+v", u)
	}

	// A configured price replaces the built-in one; the month follows the billing timezone.
	specs[0].Options = map[string]string{"service_price": "0.0040",
		"service_price_currency": "USD", "service_price_date": "2026-11-01", "service_price_market": "57", "free_service_messages": "2"}
	if _, err := db.Exec("UPDATE cloudapi_delivery SET delivered_at = ? WHERE platform_id = ?",
		time.Date(2026, 11, 1, 3, 0, 0, 0, time.UTC).Unix(), ids[0]); err != nil {
		t.Fatal(err)
	}
	usage, _ = Usage(ctx, specs, "UTC", db, 2, now)
	if len(usage) != 1 || usage[0].Price.Currency != "USD" || *usage[0].CostMicro != 4000 {
		t.Fatalf("configured price: %+v", usage)
	}
	specs[0].Options["billing_timezone"] = "America/Bogota"
	usage, _ = Usage(ctx, specs, "UTC", db, 2, now)
	if len(usage) != 2 || usage[0].Month != "2026-10" || usage[1].ServiceMessages != 3 {
		t.Fatalf("billing timezone: %+v", usage)
	}

	for _, opts := range []map[string]string{
		{"service_price": "1"},
		{"service_price": "-1", "service_price_currency": "COP", "service_price_date": "2026-10-01", "service_price_market": "57"},
		{"service_price": "1", "service_price_currency": "cop", "service_price_date": "2026-10-01", "service_price_market": "57"},
		{"free_service_messages": "-1"}, {"billing_timezone": "Mars/Base"},
	} {
		if _, err := pricingOptions(opts); err == nil {
			t.Fatalf("%v accepted", opts)
		}
	}
}
