package cloudapi

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// metaServer is a fake Graph API that records uploads and message bodies.
type metaServer struct {
	*httptest.Server
	mu       sync.Mutex
	requests int
	uploads  int
	messages []map[string]any
	failFrom int // 1-based message number from which sends fail with a temporary error; 0 = never
}

func newMeta(t *testing.T) *metaServer {
	t.Helper()
	m := &metaServer{}
	m.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.requests++
		switch {
		case strings.HasSuffix(r.URL.Path, "/media"):
			m.uploads++
			fmt.Fprintf(w, `{"id":"%d"}`, 7000+m.uploads)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if m.failFrom > 0 && len(m.messages)+1 >= m.failFrom {
				w.WriteHeader(http.StatusInternalServerError)
				io.WriteString(w, `{"error":{"code":131016}}`)
				return
			}
			m.messages = append(m.messages, body)
			fmt.Fprintf(w, `{"messages":[{"id":"wamid.m%d"}]}`, len(m.messages))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(m.Close)
	return m
}

func (m *metaServer) requestCount() int { m.mu.Lock(); defer m.mu.Unlock(); return m.requests }

func openWindow(t *testing.T, c *Channel, chat string) {
	t.Helper()
	if err := c.recordInbound(t.Context(), []string{chat}, c.now()); err != nil {
		t.Fatal(err)
	}
}

func pngAttachment(t *testing.T, p params, name string, mime string, data []byte) core.Attachment {
	t.Helper()
	path := filepath.Join(p.Guard.Root, name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	att := core.Attachment{Path: path, MIME: mime, Name: name}
	tok, err := p.Guard.Sign(att)
	if err != nil {
		t.Fatal(err)
	}
	att.HandleToken = tok
	return att
}

var pngBytes = append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 40)...)

// Security test #4 (A12): a signed payload with an empty or foreign
// phone_number_id never reaches the inbox, and the channel refuses to exist
// without a phone_number_id.
func TestCloudAPIWebhook_RejectsEmptyAndForeignPhoneNumberID(t *testing.T) {
	p := testParams(t, "")
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	var delivered atomic.Int32
	c.handle = func(context.Context, core.InboundMessage) error { delivered.Add(1); return nil }
	post := func(meta string) int {
		body := `{"object":"whatsapp_business_account","entry":[{"changes":[{"field":"messages","value":{` + meta +
			`"messages":[{"id":"wamid.x","from":"15550001111","type":"text","timestamp":"1750000000","text":{"body":"hola"}}]}}]}]}`
		r := httptest.NewRequest(http.MethodPost, "/webhook", strings.NewReader(body))
		r.Header.Set("X-Hub-Signature-256", signBody("test-app-secret", []byte(body)))
		w := httptest.NewRecorder()
		c.Handler().ServeHTTP(w, r)
		return w.Code
	}
	for name, meta := range map[string]string{
		"empty":   `"metadata":{"phone_number_id":""},`,
		"absent":  ``,
		"foreign": `"metadata":{"phone_number_id":"999000111"},`,
	} {
		if code := post(meta); code != http.StatusOK {
			t.Fatalf("%s: code %d", name, code)
		}
		if delivered.Load() != 0 {
			t.Fatalf("%s: message reached the inbox", name)
		}
	}
	var windows int
	db, release, _ := p.Deps.OpenAgentDB(t.Context())
	defer release()
	if err := db.QueryRow("SELECT count(*) FROM cloudapi_windows").Scan(&windows); err != nil || windows != 0 {
		t.Fatalf("windows=%d err=%v", windows, err)
	}
	if post(`"metadata":{"phone_number_id":"123456789"},`); delivered.Load() != 1 {
		t.Fatal("own phone_number_id must still be delivered")
	}
	for _, empty := range []string{"", "   "} {
		bad := testParams(t, "")
		bad.Config.Options["phone_number_id"] = empty
		if _, err := newCh(t.Context(), bad); err == nil {
			t.Fatalf("channel built with phone_number_id %q", empty)
		}
	}
}

// Security test #5 (2.2, 2.8): outbound media goes through OpenOutbound; a
// symlink to a database, a SQLite file labelled audio/mp4 and a remote link
// fail permanently before any HTTP request.
func TestCloudAPIUploadMedia_UsesOpenOutboundAndRejectsSymlinkAndSpoofedMIME(t *testing.T) {
	meta := newMeta(t)
	p := testParams(t, meta.URL)
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return time.Unix(1750000000, 0) }
	const chat = "15550006666"
	openWindow(t, c, chat)

	db := filepath.Join(p.Dir, "agent.db")
	link := filepath.Join(p.Guard.Root, "agent-db.pdf")
	if err := os.Symlink(db, link); err != nil {
		t.Fatal(err)
	}
	spoof := filepath.Join(p.Guard.Root, "spoof.m4a")
	if err := os.WriteFile(spoof, append([]byte("SQLite format 3\x00"), make([]byte, 64)...), 0o600); err != nil {
		t.Fatal(err)
	}
	before := meta.requestCount()
	for name, att := range map[string]core.Attachment{
		"symlink":     {Path: link, MIME: "application/pdf", HandleToken: "x"},
		"spoofed":     {Path: spoof, MIME: "audio/mp4", HandleToken: "x"},
		"metadata ip": {Ref: "http://169.254.169.254/latest/meta-data", MIME: "image/png"},
		"outside":     {Path: db, MIME: "application/pdf"},
	} {
		_, err := c.Send(t.Context(), core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: chat, Attachments: []core.Attachment{att}})
		if !errors.Is(err, channels.ErrPermanent) {
			t.Fatalf("%s: want permanent failure, got %v", name, err)
		}
	}
	if meta.requestCount() != before {
		t.Fatal("an HTTP request was issued for a refused attachment")
	}
	// A file with a stale token is refused too; a valid one is uploaded.
	ok := pngAttachment(t, p, "ok.png", "image/png", pngBytes)
	stale := ok
	stale.HandleToken = "00"
	if _, err := c.Send(t.Context(), core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: chat, Attachments: []core.Attachment{stale}}); !errors.Is(err, channels.ErrPermanent) || meta.requestCount() != before {
		t.Fatalf("stale token: %v", err)
	}
	if _, err := c.Send(t.Context(), core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: chat, Attachments: []core.Attachment{ok}}); err != nil {
		t.Fatal(err)
	}
	// The upload cap is the outbound 50 MiB, not the inbound 15 MiB (2.2).
	if channels.MaxOutboundAttachment != 50<<20 {
		t.Fatal("outbound cap")
	}
}

// 2.3-2.10 in one place: durable progress, webp captions, Attachment.Caption,
// DB errors are retryable, permanent fetch errors, one window check per send.
func TestCloudAPI_CaptionsStickerDBRetryPermanentFetchAndSingleWindowCheck(t *testing.T) {
	ctx := t.Context()
	meta := newMeta(t)
	p := testParams(t, meta.URL)
	var opens atomic.Int32
	inner := p.Deps.OpenAgentDB
	p.Deps.OpenAgentDB = func(ctx context.Context) (*sql.DB, func(), error) { opens.Add(1); return inner(ctx) }
	c, err := newCh(ctx, p)
	if err != nil {
		t.Fatal(err)
	}
	c.now = func() time.Time { return time.Unix(1750000000, 0) }
	const chat = "15550006666"
	openWindow(t, c, chat)
	msg := func(key, text string, atts ...core.Attachment) core.OutboundMessage {
		return core.OutboundMessage{TenantID: testTenant, Channel: "cloudapi", Account: "biz-1", ChatID: chat, IdempotencyKey: key, Text: text, Attachments: atts}
	}

	// 2.3: text + 2 attachments; the second attachment fails temporarily and a
	// retry (even from a new process) resends only that piece.
	a1 := pngAttachment(t, p, "a1.png", "image/png", pngBytes)
	a2 := pngAttachment(t, p, "a2.png", "image/png", pngBytes)
	meta.mu.Lock()
	meta.failFrom = 3
	meta.mu.Unlock()
	octx := channels.WithOutboxID(ctx, 11)
	if _, err := c.Send(octx, msg("k3", "two files", a1, a2)); err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("want temporary failure, got %v", err)
	}
	meta.mu.Lock()
	meta.failFrom = 0
	meta.mu.Unlock()
	restarted, err := newCh(ctx, p) // same durable progress store
	if err != nil {
		t.Fatal(err)
	}
	restarted.now = c.now
	id, err := restarted.Send(octx, msg("k3", "two files", a1, a2))
	if err != nil || id != "wamid.m1" {
		t.Fatalf("resume: id=%q err=%v", id, err)
	}
	meta.mu.Lock()
	texts := 0
	for _, m := range meta.messages {
		if m["type"] == "text" {
			texts++
		}
	}
	n := len(meta.messages)
	meta.mu.Unlock()
	if texts != 1 || n != 3 {
		t.Fatalf("duplicate sends: texts=%d messages=%d", texts, n)
	}

	// 2.4: a caption on a webp sticker is sent as text, never lost.
	meta.mu.Lock()
	meta.messages = nil
	meta.mu.Unlock()
	webp := pngAttachment(t, p, "s.webp", "image/webp", append([]byte("RIFF\x00\x00\x00\x00WEBPVP8 "), make([]byte, 32)...))
	webp.Caption = "mira esto"
	if _, err := c.Send(ctx, msg("", "", webp)); err != nil {
		t.Fatal(err)
	}
	meta.mu.Lock()
	if len(meta.messages) != 2 || meta.messages[0]["type"] != "text" || meta.messages[1]["type"] != "sticker" {
		meta.mu.Unlock()
		t.Fatalf("sticker caption: %+v", meta.messages)
	}
	if st, _ := meta.messages[1]["sticker"].(map[string]any); st["caption"] != nil {
		meta.mu.Unlock()
		t.Fatal("sticker carries a caption")
	}
	// 2.5: Attachment.Caption becomes the media caption.
	meta.messages = nil
	meta.mu.Unlock()
	img := pngAttachment(t, p, "c.png", "image/png", pngBytes)
	img.Caption = "pie de foto"
	if _, err := c.Send(ctx, msg("", "", img)); err != nil {
		t.Fatal(err)
	}
	meta.mu.Lock()
	if im, _ := meta.messages[0]["image"].(map[string]any); len(meta.messages) != 1 || im["caption"] != "pie de foto" {
		meta.mu.Unlock()
		t.Fatalf("attachment caption lost: %+v", meta.messages)
	}
	meta.messages = nil
	meta.mu.Unlock()

	// 2.10: one window lookup per Send, then one accepted-record per piece.
	opens.Store(0)
	if _, err := c.Send(ctx, msg("", strings.Repeat("x", maxTextUnits+1))); err != nil {
		t.Fatal(err)
	}
	if got := opens.Load(); got != 1+2 {
		t.Fatalf("agent DB opened %d times for 2 pieces, want 3 (1 window + 2 records)", got)
	}

	// 2.6: a database failure is temporary.
	bad := p
	bad.Deps.OpenAgentDB = func(context.Context) (*sql.DB, func(), error) { return nil, nil, errors.New("SQLITE_BUSY") }
	cb, err := newCh(ctx, bad)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cb.Send(ctx, msg("", "hi")); err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("db error must be retryable: %v", err)
	}

	// 2.7: permanent fetch failures.
	var (
		mu       sync.Mutex
		mediaURL string
		size     int64
		dlStatus = http.StatusOK
	)
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch r.URL.Path {
		case "/v21.0/4242":
			json.NewEncoder(w).Encode(map[string]any{"url": mediaURL, "file_size": size})
		case "/dl":
			w.WriteHeader(dlStatus)
			w.Write(bytes.Repeat([]byte("x"), 8))
		}
	}))
	defer srv.Close()
	fp := testParams(t, srv.URL)
	fc, err := newCh(ctx, fp)
	if err != nil {
		t.Fatal(err)
	}
	fetch := func() error {
		rc, err := fc.Fetch(ctx, core.Attachment{Ref: "4242"})
		if rc != nil {
			rc.Close()
		}
		return err
	}
	set := func(url string, sz int64, st int) { mu.Lock(); mediaURL, size, dlStatus = url, sz, st; mu.Unlock() }
	set(srv.URL+"/dl", channels.MaxAttachment+1, 200)
	if err := fetch(); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("oversize file_size: %v", err)
	}
	set("https://evil.example.com/x", 1, 200)
	if err := fetch(); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("foreign host: %v", err)
	}
	set(srv.URL+"/dl", 8, 404)
	if err := fetch(); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("download 404: %v", err)
	}
	set(srv.URL+"/dl", 8, 503)
	if err := fetch(); err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("download 503 must be retryable: %v", err)
	}
	if _, err := fc.Fetch(ctx, core.Attachment{Ref: "../x"}); !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("bad ref: %v", err)
	}
}

func TestCloudAPI_BSUIDCacheIsBoundedLRU(t *testing.T) {
	s := newBSUIDSet(3)
	for _, id := range []string{"a", "b", "c"} {
		s.add(id)
	}
	s.has("a") // a becomes most recent
	s.add("d")
	if s.has("b") || !s.has("a") || !s.has("c") || !s.has("d") || len(s.items) != 3 {
		t.Fatal("LRU eviction wrong")
	}
}

func TestCloudAPI_RejectsForeignTenantMessage(t *testing.T) {
	meta := newMeta(t)
	p := testParams(t, meta.URL)
	c, _ := newCh(t.Context(), p)
	c.now = func() time.Time { return time.Unix(1750000000, 0) }
	openWindow(t, c, "15550006666")
	_, err := c.Send(t.Context(), core.OutboundMessage{TenantID: "tenant-b", Channel: "cloudapi", Account: "biz-1", ChatID: "15550006666", Text: "x"})
	if !errors.Is(err, channels.ErrPermanent) || meta.requestCount() != 0 {
		t.Fatalf("foreign tenant: %v", err)
	}
}
