package cloudapi

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const testTenant core.TenantID = "tenant-a"

// auditRec captures what the adapter sends to the audit log.
type auditRec struct {
	mu   sync.Mutex
	rows []auditRow
}

type auditRow struct{ stage, decision, reason string }

func (a *auditRec) add(_ context.Context, stage, decision, reason string) {
	a.mu.Lock()
	a.rows = append(a.rows, auditRow{stage, decision, reason})
	a.mu.Unlock()
}

func (a *auditRec) count(stage, decision string) (n int) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for _, r := range a.rows {
		if r.stage == stage && (decision == "" || r.decision == decision) {
			n++
		}
	}
	return n
}

// params bundles what a test needs to build a channel.
type params struct {
	Config ext.ChannelConfig
	Deps   channels.Deps
	Dir    string
	Audits *auditRec
	Guard  channels.OutboundGuard
}

func newCh(ctx context.Context, p params) (*Channel, error) { return New(ctx, p.Config, p.Deps) }

func testParams(t *testing.T, baseURL string) params {
	t.Helper()
	dir := t.TempDir()
	db := openTestDB(t, filepath.Join(dir, "agent.db"))
	res := extfake.NewTenantSecretResolver()
	res.SetTenantSecret(testTenant, "tok_ref", "test-access-token")
	res.SetTenantSecret(testTenant, "sec_ref", "test-app-secret")
	res.SetTenantSecret(testTenant, "ver_ref", "test-verify-token")
	out := filepath.Join(dir, "outbound")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	guard := channels.OutboundGuard{Root: out, Key: bytes.Repeat([]byte{9}, 32), Tenant: testTenant}
	aud := &auditRec{}
	return params{
		Dir: dir, Audits: aud, Guard: guard,
		Deps: channels.Deps{
			Secrets:  res,
			Progress: extfake.NewOutboxProgress(),
			Outbound: guard,
			Dir:      dir,
			Audit:    aud.add,
			OpenAgentDB: func(context.Context) (*sql.DB, func(), error) {
				return db, func() {}, nil
			},
		},
		Config: ext.ChannelConfig{
			Name:    "cloudapi",
			Account: "biz-1",
			Tenant:  testTenant,
			Options: map[string]any{
				"phone_number_id": "123456789",
				"listen":          "127.0.0.1:0",
				"base_url":        baseURL,
				"secrets": map[string]any{
					"access_token": "tok_ref",
					"app_secret":   "sec_ref",
					"verify_token": "ver_ref",
				},
			},
		},
	}
}

func openTestDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), path, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func signBody(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func TestNewValidation(t *testing.T) {
	ctx := context.Background()

	p := testParams(t, "")
	ch, err := newCh(ctx, p)
	if err != nil {
		t.Fatalf("valid default base_url failed: %v", err)
	}
	c := ch
	if c.listen != "127.0.0.1:0" || c.baseURL != defaultBaseURL {
		t.Fatalf("unexpected defaults: listen=%q baseURL=%q", c.listen, c.baseURL)
	}

	// Default listen is loopback.
	pDefault := testParams(t, "")
	delete(pDefault.Config.Options, "listen")
	chDef, err := newCh(ctx, pDefault)
	if err != nil {
		t.Fatalf("default listen failed: %v", err)
	}
	if !strings.HasPrefix(chDef.listen, "127.0.0.1:") {
		t.Fatalf("expected loopback default listen, got %q", chDef.listen)
	}

	// Unknown option rejected.
	pBadOpt := testParams(t, "")
	pBadOpt.Config.Options["bogus"] = "1"
	if _, err := newCh(ctx, pBadOpt); err == nil {
		t.Fatal("expected error for unknown option")
	}

	// Non-TLS non-loopback base_url rejected.
	pBadURL := testParams(t, "http://example.com")
	if _, err := newCh(ctx, pBadURL); err == nil {
		t.Fatal("expected error for insecure base_url")
	}

	// Missing phone_number_id rejected.
	pNoPhone := testParams(t, "")
	delete(pNoPhone.Config.Options, "phone_number_id")
	if _, err := newCh(ctx, pNoPhone); err == nil {
		t.Fatal("expected error for missing phone_number_id")
	}
}

// F-066: the webhook accepts only signed deliveries.
func TestWebhookVerifyAndSignature(t *testing.T) {
	ctx := context.Background()
	ch, err := newCh(ctx, testParams(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	c := ch
	c.handle = func(context.Context, core.InboundMessage) error { return nil }
	h := c.Handler()

	// GET valid verify token.
	req := httptest.NewRequest(http.MethodGet, "/webhook?hub.mode=subscribe&hub.verify_token=test-verify-token&hub.challenge=chal_123", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || rec.Body.String() != "chal_123" {
		t.Fatalf("verify GET: code=%d body=%q", rec.Code, rec.Body.String())
	}

	// GET invalid verify token.
	reqBad := httptest.NewRequest(http.MethodGet, "/webhook?hub.mode=subscribe&hub.verify_token=wrong&hub.challenge=chal_123", nil)
	recBad := httptest.NewRecorder()
	h.ServeHTTP(recBad, reqBad)
	if recBad.Code != http.StatusForbidden {
		t.Fatalf("expected 403, got %d", recBad.Code)
	}

	// POST missing signature -> 401.
	body := []byte(`{"object":"whatsapp_business_account"}`)
	reqNoSig := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	recNoSig := httptest.NewRecorder()
	h.ServeHTTP(recNoSig, reqNoSig)
	if recNoSig.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for missing signature, got %d", recNoSig.Code)
	}

	// POST invalid signature -> 401.
	reqBadSig := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(body))
	reqBadSig.Header.Set("X-Hub-Signature-256", "sha256=0000")
	recBadSig := httptest.NewRecorder()
	h.ServeHTTP(recBadSig, reqBadSig)
	if recBadSig.Code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad signature, got %d", recBadSig.Code)
	}

	// POST oversized body -> 413.
	bigBody := bytes.Repeat([]byte("a"), maxWebhookBody+10)
	reqBig := httptest.NewRequest(http.MethodPost, "/webhook", bytes.NewReader(bigBody))
	reqBig.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", bigBody))
	recBig := httptest.NewRecorder()
	h.ServeHTTP(recBig, reqBig)
	if recBig.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("expected 413 for oversized body, got %d", recBig.Code)
	}
}

func TestWebhookInboundBSUIDAndUnknownStatus(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	ch, err := newCh(ctx, testParams(t, ""))
	if err != nil {
		t.Fatal(err)
	}
	c := ch
	now := time.Unix(1750000000, 0).UTC()
	c.now = func() time.Time { return now }

	var got []core.InboundMessage
	var mu sync.Mutex
	runCtx, stop := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() {
		done <- c.Run(runCtx, func(_ context.Context, msg core.InboundMessage) error {
			mu.Lock()
			got = append(got, msg)
			mu.Unlock()
			return nil
		})
	}()

	// Wait for listener.
	var addr string
	for range 50 {
		if addr = c.Addr(); addr != "" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if addr == "" {
		t.Fatal("server did not bind")
	}
	if c.State() != "connected" {
		t.Fatalf("expected connected state, got %q", c.State())
	}

	postWebhook := func(payload string) int {
		b := []byte(payload)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+addr+"/webhook", bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", b))
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}

	// 1. Status callback must be ignored and must NOT open 24h window.
	statusPayload := `{
		"object": "whatsapp_business_account",
		"entry": [{"id": "waba1", "changes": [{"field": "messages", "value": {
			"messaging_product": "whatsapp",
			"metadata": {"phone_number_id": "123456789"},
			"statuses": [{"id": "wamid.status1", "status": "delivered", "recipient_id": "15550001111"}]
		}}]}]
	}`
	if code := postWebhook(statusPayload); code != http.StatusOK {
		t.Fatalf("status webhook code=%d", code)
	}
	if c.checkWindow(ctx, "15550001111") == nil {
		t.Fatal("status callback must not open 24h service window")
	}

	// 2. Inbound message with both phone (from) and BSUID (from_user_id / user_id) + image.
	msgPayload := `{
		"object": "whatsapp_business_account",
		"entry": [{"id": "waba1", "changes": [{"field": "messages", "value": {
			"messaging_product": "whatsapp",
			"metadata": {"phone_number_id": "123456789"},
			"contacts": [{"profile": {"name": "Alice"}, "wa_id": "15550002222", "user_id": "US.13491208655302741918"}],
			"messages": [{
				"from": "15550002222",
				"from_user_id": "US.13491208655302741918",
				"id": "wamid.msg1",
				"timestamp": "1750000000",
				"type": "image",
				"context": {"id": "wamid.prev0"},
				"image": {"id": "media_99", "mime_type": "image/jpeg", "caption": "look"}
			}]
		}}]}]
	}`
	if code := postWebhook(msgPayload); code != http.StatusOK {
		t.Fatalf("inbound webhook code=%d", code)
	}

	// 3. Inbound message with BSUID only (username privacy mode).
	bsuidOnlyPayload := `{
		"object": "whatsapp_business_account",
		"entry": [{"id": "waba1", "changes": [{"field": "messages", "value": {
			"messaging_product": "whatsapp",
			"metadata": {"phone_number_id": "123456789"},
			"contacts": [{"profile": {"name": "Bob"}, "user_id": "CO.9988776655"}],
			"messages": [{
				"from": "CO.9988776655",
				"from_user_id": "CO.9988776655",
				"id": "wamid.msg2",
				"timestamp": "1750000000",
				"type": "text",
				"text": {"body": "hola"}
			}]
		}}]}]
	}`
	if code := postWebhook(bsuidOnlyPayload); code != http.StatusOK {
		t.Fatalf("bsuid-only webhook code=%d", code)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 {
		t.Fatalf("expected 2 inbound messages, got %d", len(got))
	}
	m1 := got[0]
	if m1.PlatformID != "wamid.msg1" || m1.SenderID != "15550002222" || m1.SenderName != "Alice" || m1.ReplyTo != "wamid.prev0" || m1.Text != "look" {
		t.Fatalf("unexpected m1: %+v", m1)
	}
	if !slices.Contains(m1.SenderAliases, "US.13491208655302741918") {
		t.Fatalf("expected BSUID in SenderAliases, got %v", m1.SenderAliases)
	}
	if len(m1.Attachments) != 1 || m1.Attachments[0].Ref != "media_99" || m1.Attachments[0].MIME != "image/jpeg" || m1.Attachments[0].Name != "" {
		t.Fatalf("unexpected attachment: %+v", m1.Attachments)
	}
	if c.checkWindow(ctx, "15550002222") != nil || c.checkWindow(ctx, "US.13491208655302741918") != nil {
		t.Fatal("expected 24h window open for both phone and BSUID alias")
	}

	m2 := got[1]
	if m2.PlatformID != "wamid.msg2" || m2.SenderID != "CO.9988776655" || len(m2.SenderAliases) != 0 || m2.Text != "hola" {
		t.Fatalf("unexpected m2: %+v", m2)
	}

	stop()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if c.State() != "stopped" {
		t.Fatalf("expected stopped state, got %q", c.State())
	}
}

func TestSendTextMediaAnd24hWindow(t *testing.T) {
	ctx := context.Background()

	var mu sync.Mutex
	var sentPayloads []map[string]any
	var uploadedMedia bool
	nextStatus := http.StatusOK
	nextErrBody := ""

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-access-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		if r.URL.Path == "/v21.0/123456789/media" {
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			if r.FormValue("messaging_product") != "whatsapp" {
				http.Error(w, "missing product", http.StatusBadRequest)
				return
			}
			mu.Lock()
			uploadedMedia = true
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"id":"uploaded_media_1"}`)
			return
		}
		if r.URL.Path == "/v21.0/123456789/messages" {
			mu.Lock()
			status := nextStatus
			errBody := nextErrBody
			mu.Unlock()
			if status != http.StatusOK {
				w.WriteHeader(status)
				_, _ = io.WriteString(w, errBody)
				return
			}
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, err.Error(), http.StatusBadRequest)
				return
			}
			mu.Lock()
			sentPayloads = append(sentPayloads, body)
			id := "wamid.out_" + strconv.Itoa(len(sentPayloads))
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"messaging_product":"whatsapp","messages":[{"id":"`+id+`"}]}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	p := testParams(t, srv.URL)
	ch, err := newCh(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	c := ch
	now := time.Unix(1750000000, 0).UTC()
	c.now = func() time.Time { return now }

	// Sending before any inbound message -> ErrPermanent (24h window closed).
	_, err = c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "15550003333",
		Text:    "hi",
	})
	if !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected ErrPermanent when window closed, got %v", err)
	}

	// Open 24h window for phone and BSUID.
	if err := c.recordInbound(ctx, []string{"15550003333", "US.42"}, now); err != nil {
		t.Fatal(err)
	}

	// Send text to phone -> uses "to".
	id, err := c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "15550003333",
		ReplyTo: "wamid.in1",
		Text:    "hello phone",
	})
	if err != nil || id != "wamid.out_1" {
		t.Fatalf("send phone: id=%q err=%v", id, err)
	}

	// Send text to BSUID -> uses "recipient".
	id2, err := c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "US.42",
		Text:    "hello bsuid",
	})
	if err != nil || id2 != "wamid.out_2" {
		t.Fatalf("send bsuid: id=%q err=%v", id2, err)
	}

	// Send local image attachment with caption.
	tmpFile := filepath.Join(p.Guard.Root, "pic.png")
	if err := os.WriteFile(tmpFile, append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...), 0o600); err != nil {
		t.Fatal(err)
	}
	pic := core.Attachment{Path: tmpFile, MIME: "image/png"}
	pic.HandleToken, _ = p.Guard.Sign(pic)
	id3, err := c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel:     "cloudapi",
		Account:     "biz-1",
		ChatID:      "15550003333",
		Text:        "see photo",
		Attachments: []core.Attachment{pic},
	})
	if err != nil || id3 != "wamid.out_3" {
		t.Fatalf("send media: id=%q err=%v", id3, err)
	}

	mu.Lock()
	if !uploadedMedia || len(sentPayloads) != 3 {
		mu.Unlock()
		t.Fatalf("uploadedMedia=%v sentPayloads=%d", uploadedMedia, len(sentPayloads))
	}
	if sentPayloads[0]["to"] != "15550003333" || sentPayloads[0]["recipient"] != nil {
		mu.Unlock()
		t.Fatalf("expected 'to' for phone: %+v", sentPayloads[0])
	}
	if sentPayloads[1]["recipient"] != "US.42" || sentPayloads[1]["to"] != nil {
		mu.Unlock()
		t.Fatalf("expected 'recipient' for BSUID: %+v", sentPayloads[1])
	}
	imgObj, _ := sentPayloads[2]["image"].(map[string]any)
	if imgObj["id"] != "uploaded_media_1" || imgObj["caption"] != "see photo" {
		mu.Unlock()
		t.Fatalf("unexpected media payload: %+v", sentPayloads[2])
	}

	// Meta 131047 error -> ErrPermanent.
	nextStatus = http.StatusBadRequest
	nextErrBody = `{"error":{"code":131047,"type":"OAuthException"}}`
	mu.Unlock()

	_, err = c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "15550003333",
		Text:    "after window",
	})
	if !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected ErrPermanent on 131047, got %v", err)
	}

	// Meta 429 -> transient (NOT ErrPermanent).
	mu.Lock()
	nextStatus = http.StatusTooManyRequests
	nextErrBody = `{"error":{"code":4}}`
	mu.Unlock()

	_, err = c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "15550003333",
		Text:    "rate limited",
	})
	if err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected transient error on 429, got %v", err)
	}

	// Advance clock past 24h -> window expired locally without HTTP call.
	now = now.Add(24*time.Hour + time.Minute)
	_, err = c.Send(ctx, core.OutboundMessage{TenantID: testTenant,
		Channel: "cloudapi",
		Account: "biz-1",
		ChatID:  "15550003333",
		Text:    "expired",
	})
	if !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("expected ErrPermanent after 24h elapsed, got %v", err)
	}
}

func TestFetchMediaHostAndSizeLimits(t *testing.T) {
	ctx := context.Background()

	var srvURL string
	var mediaURL string
	var mediaSize int64
	var mediaBody []byte

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer test-access-token" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/v21.0/9001":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"url":       mediaURL,
				"file_size": mediaSize,
			})
		case "/dl/ok":
			_, _ = w.Write(mediaBody)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	ch, err := newCh(ctx, testParams(t, srvURL))
	if err != nil {
		t.Fatal(err)
	}
	c := ch

	// Valid fetch from allowed test server host.
	mediaURL = srvURL + "/dl/ok"
	mediaBody = []byte("hello-media")
	mediaSize = int64(len(mediaBody))
	rc, err := c.Fetch(ctx, core.Attachment{Ref: "9001"})
	if err != nil {
		t.Fatalf("Fetch failed: %v", err)
	}
	got, err := io.ReadAll(rc)
	rc.Close()
	if err != nil || string(got) != "hello-media" {
		t.Fatalf("unexpected body %q err=%v", got, err)
	}

	// Non-Meta host must be rejected.
	mediaURL = "https://evil.example.com/payload"
	if _, err := c.Fetch(ctx, core.Attachment{Ref: "9001"}); err == nil {
		t.Fatal("expected error for non-Meta media host")
	}

	// Oversized file_size metadata must be rejected.
	mediaURL = srvURL + "/dl/ok"
	mediaSize = channels.MaxAttachment + 1
	if _, err := c.Fetch(ctx, core.Attachment{Ref: "9001"}); err == nil {
		t.Fatal("expected error for oversized media metadata")
	}

	// Verify Meta host allowlist directly.
	for _, good := range []string{
		"https://lookaside.fbsbx.com/whatsapp_business/attachments/?mid=1",
		"https://scontent.xx.fbcdn.net/v/t1/file",
		"https://mmg.whatsapp.net/d/f/abc",
	} {
		if !c.isAllowedMediaURL(good) {
			t.Fatalf("expected %q to be allowed", good)
		}
	}
	for _, bad := range []string{
		"http://lookaside.fbsbx.com/whatsapp_business/attachments/?mid=1",
		"https://user:pass@lookaside.fbsbx.com/file",
		"https://evil-fbsbx.com/file",
		"https://169.254.169.254/latest/meta-data",
	} {
		if c.isAllowedMediaURL(bad) {
			t.Fatalf("expected %q to be rejected", bad)
		}
	}
}
