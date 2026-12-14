// Package webrelay connects a public website through an outbound-only HTTPS relay.
package webrelay

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const maxFiles = 2 << 20

var conversationID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type incoming struct {
	Tenant       string `json:"tenant"`
	ID           string `json:"id"`
	Conversation string `json:"conversation_id"`
	Text         string `json:"text"`
	TS           int64  `json:"ts"`
	Name         string `json:"name,omitempty"`
}
type file struct {
	Name    string `json:"name"`
	Caption string `json:"caption,omitempty"`
	MIME    string `json:"mime"`
	Data    []byte `json:"data"`
}

// Kind is the channel kind.
const Kind = "webrelay"

// Channel polls a relay; it never opens a listener.
type Channel struct {
	channels.Health
	account, base, token string
	tenant               core.TenantID
	timeout              time.Duration
	client               *http.Client
	guard                channels.OutboundGuard
	log                  *slog.Logger
}

// statusError is a non-2xx answer of the relay.
type statusError struct{ code int }

func (e statusError) Error() string { return fmt.Sprintf("webrelay: HTTP %d", e.code) }

var (
	_ ext.Channel  = (*Channel)(nil)
	_ ext.Reporter = (*Channel)(nil)
)

// Factory returns the ext.ChannelFactory of the web relay.
func Factory(deps channels.Deps) ext.ChannelFactory {
	return channels.NewFactory(Kind, deps, func(ctx context.Context, cfg ext.ChannelConfig, d channels.Deps) (ext.Channel, error) {
		return New(ctx, cfg, d)
	})
}

// New validates options without connecting. The credential comes only from the
// tenant vault (ext.TenantSecretResolver, PurposeChannel) through the reference
// options.secrets.token; the host environment is never read.
func New(ctx context.Context, cfg ext.ChannelConfig, deps channels.Deps) (*Channel, error) {
	if _, ok := cfg.Options["token_env"]; ok {
		return nil, errors.New("webrelay: token_env is not supported; reference a tenant secret with options.secrets.token")
	}
	if err := channels.CheckOptions(cfg, "url", "poll_timeout"); err != nil {
		return nil, err
	}
	o, err := channels.StringOptions(cfg)
	if err != nil {
		return nil, err
	}
	if !core.ValidTenantID(cfg.Tenant) {
		return nil, core.ErrInvalidTenantID
	}
	u, err := url.Parse(o["url"])
	if err != nil || u.Host == "" || u.RawQuery != "" || u.Fragment != "" || (u.Scheme != "https" && u.Scheme != "http") {
		return nil, errors.New("webrelay: invalid URL")
	}
	if err := channels.CheckEndpoint(o["url"]); err != nil {
		return nil, err
	}
	refs, err := channels.SecretRefs(cfg)
	if err != nil {
		return nil, err
	}
	if deps.Secrets == nil || refs["token"] == "" || len(refs) != 1 {
		return nil, errors.New("webrelay: options.secrets.token must name a tenant secret")
	}
	token, err := deps.Secrets.SecretFor(ctx, cfg.Tenant, ext.PurposeChannel, refs["token"])
	if err != nil || token == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("webrelay: the token secret must be a nonempty bearer credential")
	}
	timeout := 25 * time.Second
	if o["poll_timeout"] != "" {
		timeout, err = time.ParseDuration(o["poll_timeout"])
		if err != nil || timeout < time.Second || timeout > 30*time.Second {
			return nil, errors.New("webrelay: poll_timeout must be between 1s and 30s")
		}
	}
	return &Channel{account: cfg.Account, base: strings.TrimRight(o["url"], "/"), token: token, tenant: cfg.Tenant, timeout: timeout,
		client: channels.HTTPClient(timeout + 10*time.Second), guard: deps.Outbound, log: deps.Logger()}, nil
}
func (c *Channel) Name() string    { return Kind }
func (c *Channel) Account() string { return c.account }
func (c *Channel) Fetch(context.Context, core.Attachment) (io.ReadCloser, error) {
	return nil, channels.ErrAttachments
}

func (c *Channel) request(ctx context.Context, method, path string, body any, result any) error {
	var data []byte
	var err error
	if body != nil {
		data, err = json.Marshal(body)
		if err != nil {
			return err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(data))
	if err != nil {
		return errors.New("webrelay: invalid request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.client.Do(req)
	if err != nil {
		// The cause (DNS, TLS, timeout, refused) is kept; the URL it carries has no query secrets.
		return fmt.Errorf("webrelay: %s %s: %w", method, strings.SplitN(path, "?", 2)[0], err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		e := error(statusError{resp.StatusCode})
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 429 {
			return errors.Join(channels.ErrPermanent, e)
		}
		return e
	}
	if result != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(result); err != nil {
			return fmt.Errorf("webrelay: decode %s answer: %w", method, err)
		}
	}
	return nil
}

// Run acknowledges messages accepted durably by the engine and malformed
// messages with an ID that belong to this tenant.
func (c *Channel) Run(ctx context.Context, handle channels.Handler) error {
	defer c.Set("stopped")
	var backoff channels.Backoff
	var ack string
	for ctx.Err() == nil {
		var batch struct {
			Messages []incoming `json:"messages"`
		}
		path := fmt.Sprintf("/api/relay/inbox?timeout=%d&ack=%s", int(c.timeout/time.Second), url.QueryEscape(ack))
		if err := c.request(ctx, http.MethodGet, path, nil, &batch); err != nil {
			c.pollFailed(err)
			if !backoff.Wait(ctx, 0) {
				break
			}
			continue
		}
		c.Set("connected")
		backoff.Reset()
		ack = ""
		foreign := false
		for _, m := range batch.Messages {
			if m.Tenant != string(c.tenant) {
				// A claim for another tenant (or none) is never delivered.
				c.log.Warn("webrelay: message for another tenant dropped", "account", c.account, "message_id", m.ID)
				foreign = true
				continue
			}
			if !conversationID.MatchString(m.Conversation) || m.ID == "" || len([]rune(m.Text)) > 1000 || m.TS <= 0 {
				c.log.Warn("webrelay: invalid message dropped", "account", c.account, "message_id", m.ID,
					"valid_conversation", conversationID.MatchString(m.Conversation), "text_runes", len([]rune(m.Text)), "ts", m.TS)
				ack = m.ID
				continue
			}
			msg := core.InboundMessage{PlatformID: m.ID, Channel: c.Name(), Account: c.account, ChatID: m.Conversation, SenderID: "web:" + m.Conversation, SenderName: m.Name, Text: m.Text, SentAt: time.UnixMilli(m.TS)}
			if err := channels.Deliver(ctx, handle, msg, channels.Backoff{}); err != nil {
				return err
			}
			// Relay batches contain one message, keeping acknowledgment and retry unambiguous.
			ack = m.ID
		}
		if foreign && ack == "" {
			c.Set("reconnecting")
			if !backoff.Wait(ctx, 0) {
				break
			}
		}
	}
	return ctx.Err()
}

// pollFailed records a failed poll: it is logged with its cause, and a rejected
// credential (401/403) is reported as its own state so the operator can see it.
func (c *Channel) pollFailed(err error) {
	var se statusError
	if errors.As(err, &se) && (se.code == http.StatusUnauthorized || se.code == http.StatusForbidden) {
		c.Set("unauthorized")
		c.log.Error("webrelay: the relay rejected the token; renew the tenant secret", "account", c.account, "error", err)
		return
	}
	c.Set("reconnecting")
	c.log.Warn("webrelay: poll failed; retrying with backoff", "account", c.account, "error", err)
}

func (c *Channel) Send(ctx context.Context, msg core.OutboundMessage) (string, error) {
	if msg.TenantID != c.tenant {
		return "", errors.Join(channels.ErrPermanent, errors.New("webrelay: message belongs to another tenant"))
	}
	if !conversationID.MatchString(msg.ChatID) || msg.Template != nil || len(msg.Attachments) > 5 {
		return "", errors.Join(channels.ErrPermanent, errors.New("webrelay: invalid destination or payload"))
	}
	text := msg.Text
	if msg.Interactive != nil {
		formatted, err := channels.FormatInteractiveText(msg.Interactive)
		if err != nil {
			return "", errors.Join(channels.ErrPermanent, err)
		}
		text = formatted
	}
	files := []file{}
	total := 0
	for _, a := range msg.Attachments {
		f, err := c.guard.OpenOutbound(a)
		if err != nil {
			return "", err
		}
		data, err := io.ReadAll(io.LimitReader(f, maxFiles+1))
		f.Close()
		if err != nil {
			return "", err
		}
		total += len(data)
		if total > maxFiles {
			return "", errors.Join(channels.ErrPermanent, errors.New("webrelay: attachments exceed 2 MiB"))
		}
		files = append(files, file{Name: a.Name, MIME: a.MIME, Caption: a.Caption, Data: data})
	}
	body := struct {
		Tenant       string `json:"tenant"`
		Conversation string `json:"conversation_id"`
		ID           string `json:"id"`
		Text         string `json:"text"`
		Attachments  []file `json:"attachments"`
	}{string(c.tenant), msg.ChatID, msg.IdempotencyKey, text, files}
	var reply struct {
		ID string `json:"id"`
	}
	err := c.request(ctx, http.MethodPost, "/api/relay/reply", body, &reply)
	return reply.ID, err
}
