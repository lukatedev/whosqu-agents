package cloudapi

import (
	"bytes"
	"container/list"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	defaultBaseURL     = "https://graph.facebook.com"
	defaultAPIVersion  = "v21.0"
	defaultListen      = "127.0.0.1:8080"
	defaultWebhookPath = "/webhook"
	maxTextUnits       = 4096
	maxCaptionRunes    = 1024
	serviceWindow      = 24 * time.Hour
	httpTimeout        = 30 * time.Second // small API calls: connect, headers and body
)

// mediaTimeout bounds one media upload or download, body included; a variable
// so that tests can shorten it.
var mediaTimeout = 2 * time.Minute

// Kind is the channel kind.
const Kind = "cloudapi"

// maxBSUIDs bounds the remembered business-scoped user ids.
const maxBSUIDs = 10000

// Channel is the WhatsApp Cloud API adapter implementing ext.Channel.
type Channel struct {
	tenant        core.TenantID
	account       string
	phoneNumberID string
	accessToken   string
	appSecret     string
	verifyToken   string
	baseURL       string
	apiVersion    string
	listen        string
	webhookPath   string
	client        *http.Client
	health        channels.Health
	resume        channels.Resumer

	// unknownPhone counts webhook payloads for another phone_number_id.
	unknownPhone    atomic.Int64
	unknownPhoneLog atomic.Int64 // unix nanoseconds of the last warning
	authFailureLog  atomic.Int64 // unix nanoseconds of the last alert
	now             func() time.Time
	deps            channels.Deps
	openAgentDB     func(context.Context) (*sql.DB, func(), error)
	log             *slog.Logger
	optIn           OptIn // nil refuses every template
	limits          *sendLimits
	pricing         pricing

	mu     sync.Mutex
	handle channels.Handler
	addr   string
	bsuids *bsuidSet
}

var (
	_ ext.Channel  = (*Channel)(nil)
	_ ext.Reporter = (*Channel)(nil)
)

// Factory returns the ext.ChannelFactory of the Cloud API; optIn may be nil, which
// refuses every template (fail closed).
func Factory(deps channels.Deps, optIn OptIn) ext.ChannelFactory {
	return channels.NewFactory(Kind, deps, func(ctx context.Context, cfg ext.ChannelConfig, d channels.Deps) (ext.Channel, error) {
		c, err := New(ctx, cfg, d)
		if err != nil {
			return nil, err
		}
		c.optIn = optIn
		return c, nil
	})
}

// New builds a WhatsApp Cloud API channel adapter from config and tenant secrets.
func New(ctx context.Context, cfg ext.ChannelConfig, deps channels.Deps) (*Channel, error) {
	if err := channels.CheckOptions(cfg,
		"phone_number_id", "listen", "webhook_path", "base_url", "api_version",
		"rate_per_second", "pair_interval", "pair_burst",
		"service_price", "service_price_currency", "service_price_date", "service_price_market",
		"free_service_messages", "billing_timezone",
	); err != nil {
		return nil, err
	}
	if !core.ValidTenantID(cfg.Tenant) {
		return nil, core.ErrInvalidTenantID
	}
	opts, err := channels.StringOptions(cfg)
	if err != nil {
		return nil, err
	}
	refs, err := channels.SecretRefs(cfg)
	if err != nil {
		return nil, err
	}
	limits, err := newSendLimits(opts)
	if err != nil {
		return nil, err
	}
	prices, err := pricingOptions(opts)
	if err != nil {
		return nil, err
	}
	phoneID := strings.TrimSpace(opts["phone_number_id"])
	if phoneID == "" {
		return nil, errors.New("cloudapi: phone_number_id option is required")
	}
	baseURL := opts["base_url"]
	if err := channels.CheckEndpoint(baseURL); err != nil {
		return nil, fmt.Errorf("cloudapi: base_url: %w", err)
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	apiVersion := opts["api_version"]
	if apiVersion == "" {
		apiVersion = defaultAPIVersion
	}
	listen := opts["listen"]
	if listen == "" {
		listen = defaultListen
	}
	webhookPath := opts["webhook_path"]
	if webhookPath == "" {
		webhookPath = defaultWebhookPath
	}
	if !strings.HasPrefix(webhookPath, "/") {
		webhookPath = "/" + webhookPath
	}

	if deps.Secrets == nil {
		return nil, errors.New("cloudapi: secrets resolver is required")
	}
	accessToken, err := requireSecret(ctx, deps.Secrets, cfg.Tenant, refs, "access_token")
	if err != nil {
		return nil, err
	}
	appSecret, err := requireSecret(ctx, deps.Secrets, cfg.Tenant, refs, "app_secret")
	if err != nil {
		return nil, err
	}
	verifyToken, err := requireSecret(ctx, deps.Secrets, cfg.Tenant, refs, "verify_token")
	if err != nil {
		return nil, err
	}
	if deps.OpenAgentDB == nil {
		return nil, errors.New("cloudapi: agent database is required")
	}
	c := &Channel{
		tenant:        cfg.Tenant,
		account:       cfg.Account,
		phoneNumberID: phoneID,
		accessToken:   accessToken,
		appSecret:     appSecret,
		verifyToken:   verifyToken,
		baseURL:       baseURL,
		apiVersion:    apiVersion,
		listen:        listen,
		webhookPath:   webhookPath,
		client:        newClient(),
		now:           time.Now,
		deps:          deps,
		openAgentDB:   deps.OpenAgentDB,
		log:           deps.Logger(),
		bsuids:        newBSUIDSet(maxBSUIDs),
		limits:        limits,
		pricing:       prices,
	}
	c.resume = channels.Resumer{Tenant: cfg.Tenant, Progress: deps.Progress, Log: deps.Logger()}
	return c, nil
}

// newClient returns a client without an overall timeout: the connect and
// response-header waits are bounded here and every call sets a context deadline
// that fits its size (httpTimeout, or mediaTimeout for a media body).
func newClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSHandshakeTimeout = 10 * time.Second
	tr.ResponseHeaderTimeout = httpTimeout
	c := channels.HTTPClient(0)
	c.Transport = tr
	return c
}

func requireSecret(ctx context.Context, r ext.TenantSecretResolver, tenant core.TenantID, refs map[string]string, key string) (string, error) {
	ref := refs[key]
	if ref == "" {
		return "", fmt.Errorf("cloudapi: secret %q is required", key)
	}
	val, err := r.SecretFor(ctx, tenant, ext.PurposeChannel, ref)
	if err != nil {
		return "", fmt.Errorf("cloudapi: resolve %s: %w", key, err)
	}
	if val == "" {
		return "", fmt.Errorf("cloudapi: secret %q is empty", key)
	}
	return val, nil
}

// Name implements channels.Channel.
func (c *Channel) Name() string { return Kind }

// Account implements channels.Channel.
func (c *Channel) Account() string { return c.account }

// Status implements ext.Reporter.
func (c *Channel) Status(ctx context.Context) ext.ChannelStatus {
	st := c.health.Status(ctx)
	if n := c.unknownPhone.Load(); n > 0 {
		st.Detail += fmt.Sprintf("; webhook for unknown phone_number_id (%d dropped)", n)
	}
	return st
}

// State is the short state word.
func (c *Channel) State() string { return c.health.State() }

// Addr returns the bound listener address once Run has started listening.
func (c *Channel) Addr() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.addr
}

// Handler returns the webhook http.Handler.
func (c *Channel) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc(c.webhookPath, c.handleWebhook)
	return mux
}

// Run starts the webhook HTTP server and blocks until ctx is cancelled.
func (c *Channel) Run(ctx context.Context, handle channels.Handler) error {
	if handle == nil {
		return errors.New("cloudapi: handler is required")
	}
	c.mu.Lock()
	c.handle = handle
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.handle = nil
		c.addr = ""
		c.mu.Unlock()
		c.health.Set("stopped")
	}()

	ln, err := net.Listen("tcp", c.listen)
	if err != nil {
		return fmt.Errorf("cloudapi: listen %s: %w", c.listen, err)
	}
	c.mu.Lock()
	c.addr = ln.Addr().String()
	c.mu.Unlock()
	c.health.Set("connected")

	srv := c.newServer()

	errCh := make(chan error, 1)
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
			return
		}
		errCh <- nil
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
		shutCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shutCtx)
		<-errCh
		return ctx.Err()
	}
}

// newServer returns the webhook server. Its timeouts keep a slow or idle peer
// from holding a connection before the signature is checked.
func (c *Channel) newServer() *http.Server {
	return &http.Server{
		Handler:           c.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      deliverBudget + 15*time.Second,
		IdleTimeout:       2 * time.Minute,
	}
}

// piece is one platform message of a Send: a text or one attachment with its caption.
type piece struct {
	text    string
	att     *core.Attachment
	caption string
}

// captionKinds are the media types of the Cloud API that accept a caption.
func captionKind(kind string) bool { return kind == "image" || kind == "video" || kind == "document" }

// plan splits a message into pieces. A caption goes on the attachment when the
// type supports one (a sticker or audio does not, 2.4) and is sent as a text
// piece first otherwise, so it is never dropped. Attachment.Caption is honoured
// (2.5); a single short Text is used as the caption of a single attachment.
func plan(msg core.OutboundMessage) []piece {
	var out []piece
	text := msg.Text
	single := len(msg.Attachments) == 1
	var tail []piece
	for i := range msg.Attachments {
		att := msg.Attachments[i]
		caption := att.Caption
		kind := mediaTypeFromMIME(att.MIME)
		if caption == "" && single && text != "" && captionKind(kind) && utf8.RuneCountInString(text) <= maxCaptionRunes {
			caption, text = text, ""
		}
		if caption != "" && (!captionKind(kind) || utf8.RuneCountInString(caption) > maxCaptionRunes) {
			for _, p := range channels.Split(caption, maxTextUnits) {
				tail = append(tail, piece{text: p})
			}
			caption = ""
		}
		tail = append(tail, piece{att: &att, caption: caption})
	}
	for _, p := range channels.Split(text, maxTextUnits) {
		out = append(out, piece{text: p})
	}
	return append(out, tail...)
}

// Send delivers a text and/or media message within the 24h service window, or
// an approved template at any time. The window is checked once per message (2.10)
// and progress is durable per piece (2.3).
func (c *Channel) Send(ctx context.Context, msg core.OutboundMessage) (string, error) {
	if msg.Channel != c.Name() || msg.Account != c.account {
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: message for another channel"))
	}
	if err := channels.CheckTenant(c.tenant, msg.TenantID); err != nil {
		return "", err
	}
	if msg.ChatID == "" {
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: empty chat id"))
	}
	if msg.Template != nil {
		return c.sendTemplate(ctx, msg)
	}
	if msg.Interactive != nil {
		if err := channels.ValidateInteractive(msg.Interactive); err != nil {
			return "", errors.Join(channels.ErrPermanent, err)
		}
		if err := c.checkWindow(ctx, msg.ChatID); err != nil {
			return "", err
		}
		return c.resume.Send(ctx, msg.IdempotencyKey, 1, func(int) (string, error) {
			return c.sendInteractive(ctx, msg.ChatID, msg.ReplyTo, msg.Interactive)
		})
	}
	pieces := plan(msg)
	if len(pieces) == 0 {
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: empty message"))
	}
	if err := c.checkWindow(ctx, msg.ChatID); err != nil {
		return "", err
	}
	return c.resume.Send(ctx, msg.IdempotencyKey, len(pieces), func(i int) (string, error) {
		p := pieces[i]
		replyTo := ""
		if i == 0 {
			replyTo = msg.ReplyTo
		}
		if p.att != nil {
			return c.sendAttachment(ctx, msg.ChatID, replyTo, *p.att, p.caption)
		}
		return c.sendText(ctx, msg.ChatID, replyTo, p.text)
	})
}

func (c *Channel) sendText(ctx context.Context, chatID, replyTo, text string) (string, error) {
	payload := c.baseOutbound(chatID)
	if replyTo != "" {
		payload["context"] = map[string]string{"message_id": replyTo}
	}
	payload["type"] = "text"
	payload["text"] = map[string]any{"body": text}
	return c.postMessage(ctx, chatID, payload, kindService)
}

func (c *Channel) sendInteractive(ctx context.Context, chatID, replyTo string, iv *core.Interactive) (string, error) {
	payload := c.baseOutbound(chatID)
	if replyTo != "" {
		payload["context"] = map[string]string{"message_id": replyTo}
	}
	interactive := map[string]any{
		"body": map[string]any{"text": strings.TrimSpace(iv.Body)},
	}
	if h := strings.TrimSpace(iv.Header); h != "" {
		interactive["header"] = map[string]any{"type": "text", "text": h}
	}
	if f := strings.TrimSpace(iv.Footer); f != "" {
		interactive["footer"] = map[string]any{"text": f}
	}
	switch iv.Kind {
	case channels.InteractiveButtons:
		interactive["type"] = "button"
		btns := make([]map[string]any, 0, len(iv.Buttons))
		for _, b := range iv.Buttons {
			btns = append(btns, map[string]any{
				"type": "reply",
				"reply": map[string]string{
					"id":    strings.TrimSpace(b.ID),
					"title": strings.TrimSpace(b.Title),
				},
			})
		}
		interactive["action"] = map[string]any{"buttons": btns}
	case channels.InteractiveList:
		interactive["type"] = "list"
		sections := make([]map[string]any, 0, len(iv.Sections))
		for _, s := range iv.Sections {
			rows := make([]map[string]any, 0, len(s.Rows))
			for _, r := range s.Rows {
				row := map[string]any{
					"id":    strings.TrimSpace(r.ID),
					"title": strings.TrimSpace(r.Title),
				}
				if d := strings.TrimSpace(r.Description); d != "" {
					row["description"] = d
				}
				rows = append(rows, row)
			}
			sec := map[string]any{"rows": rows}
			if t := strings.TrimSpace(s.Title); t != "" {
				sec["title"] = t
			}
			sections = append(sections, sec)
		}
		interactive["action"] = map[string]any{
			"button":   strings.TrimSpace(iv.ButtonText),
			"sections": sections,
		}
	case channels.InteractiveCTAURL:
		interactive["type"] = "cta_url"
		interactive["action"] = map[string]any{
			"name": "cta_url",
			"parameters": map[string]string{
				"display_text": strings.TrimSpace(iv.ButtonText),
				"url":          strings.TrimSpace(iv.URL),
			},
		}
	default:
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: unsupported interactive kind"))
	}
	payload["type"] = "interactive"
	payload["interactive"] = interactive
	return c.postMessage(ctx, chatID, payload, kindService)
}

// mediaID matches the opaque id Meta gives an uploaded media object.
var mediaID = regexp.MustCompile(`^[0-9]{1,64}$`)

func (c *Channel) sendAttachment(ctx context.Context, chatID, replyTo string, att core.Attachment, caption string) (string, error) {
	kind := mediaTypeFromMIME(att.MIME)
	mediaObj := map[string]any{}

	switch {
	case att.Path != "":
		mediaID, err := c.uploadMedia(ctx, att)
		if err != nil {
			return "", err
		}
		mediaObj["id"] = mediaID
	case mediaID.MatchString(att.Ref):
		mediaObj["id"] = att.Ref
	default:
		// Remote links are never fetched or forwarded: only files that passed
		// OpenOutbound or ids Meta issued.
		return "", errors.Join(channels.ErrPermanent, errors.New("cloudapi: attachment has no file or media id"))
	}

	if caption != "" && captionKind(kind) {
		mediaObj["caption"] = caption
	}
	if kind == "document" && att.Name != "" {
		mediaObj["filename"] = att.Name
	}

	payload := c.baseOutbound(chatID)
	if replyTo != "" {
		payload["context"] = map[string]string{"message_id": replyTo}
	}
	payload["type"] = kind
	payload[kind] = mediaObj
	return c.postMessage(ctx, chatID, payload, kindService)
}

func (c *Channel) baseOutbound(chatID string) map[string]any {
	payload := map[string]any{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
	}
	if c.isBSUID(chatID) {
		payload["recipient"] = chatID
	} else {
		payload["to"] = chatID
	}
	return payload
}

// Message kinds of cloudapi_delivery: service messages need an open window.
const (
	kindService  = "service"
	kindTemplate = "template"
)

func (c *Channel) postMessage(ctx context.Context, chatID string, payload map[string]any, kind string) (string, error) {
	if err := c.limits.wait(ctx, chatID); err != nil {
		return "", err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(ctx, httpTimeout)
	defer cancel()
	endpoint := fmt.Sprintf("%s/%s/%s/messages", c.baseURL, c.apiVersion, url.PathEscape(c.phoneNumberID))
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.accessToken)
	req.Header.Set("Content-Type", "application/json")
	var wrote atomic.Bool
	req = req.WithContext(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		WroteRequest: func(info httptrace.WroteRequestInfo) { wrote.Store(info.Err == nil) },
	}))

	// Once the request is written Meta may have accepted it, and the API has no
	// idempotency key: an unanswered send is never repeated.
	unknown := func(err error) error {
		c.log.Error("cloudapi: send outcome unknown; not retried to avoid a duplicate", "account", c.account, "error", err)
		c.deps.RecordAudit(ctx, "cloudapi_send", "deny", "send outcome unknown; not retried to avoid a duplicate")
		return errors.Join(channels.ErrPermanent, fmt.Errorf("cloudapi: send outcome unknown: %w", err))
	}
	resp, err := c.client.Do(req)
	if err != nil {
		if wrote.Load() {
			return "", unknown(err)
		}
		return "", errors.Join(errRetry, err)
	}
	defer resp.Body.Close()

	respBytes, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && err != nil {
		return "", unknown(err)
	}
	if err != nil {
		return "", errors.Join(errRetry, err)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", c.apiError(ctx, resp.StatusCode, respBytes)
	}

	var parsed struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil || len(parsed.Messages) == 0 || parsed.Messages[0].ID == "" {
		return "", unknown(errors.New("accepted without a message id"))
	}
	id := parsed.Messages[0].ID
	if err := c.recordAccepted(ctx, id, kind, chatID); err != nil {
		// Meta accepted the message. Returning an error here could resend it.
		c.log.Warn("cloudapi: could not record accepted send", "account", c.account, "message_id", id, "error", err)
	}
	return id, nil
}

func (c *Channel) rememberBSUIDs(bsuidIDs []string) {
	for _, id := range bsuidIDs {
		if id != "" {
			c.bsuids.add(id)
		}
	}
}

func (c *Channel) isBSUID(id string) bool {
	return c.bsuids.has(id) || looksLikeBSUID(id)
}

// bsuidSet is a bounded LRU set of business-scoped user ids.
type bsuidSet struct {
	mu    sync.Mutex
	max   int
	order *list.List
	items map[string]*list.Element
}

func newBSUIDSet(max int) *bsuidSet {
	return &bsuidSet{max: max, order: list.New(), items: map[string]*list.Element{}}
}

func (s *bsuidSet) add(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e, ok := s.items[id]; ok {
		s.order.MoveToFront(e)
		return
	}
	s.items[id] = s.order.PushFront(id)
	if s.order.Len() > s.max {
		last := s.order.Back()
		s.order.Remove(last)
		delete(s.items, last.Value.(string))
	}
}

func (s *bsuidSet) has(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.items[id]
	if ok {
		s.order.MoveToFront(e)
	}
	return ok
}

// Meta BSUID format: {ISO Country Code}.{Alphanumeric}, e.g. US.13491208655302741918.
func looksLikeBSUID(id string) bool {
	if len(id) < 4 || id[2] != '.' {
		return false
	}
	return id[0] >= 'A' && id[0] <= 'Z' && id[1] >= 'A' && id[1] <= 'Z'
}

func mediaTypeFromMIME(mime string) string {
	mime = strings.ToLower(strings.TrimSpace(strings.Split(mime, ";")[0]))
	switch {
	case strings.HasPrefix(mime, "image/"):
		if mime == "image/webp" {
			return "sticker"
		}
		return "image"
	case strings.HasPrefix(mime, "audio/"):
		return "audio"
	case strings.HasPrefix(mime, "video/"):
		return "video"
	default:
		return "document"
	}
}
