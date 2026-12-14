package cloudapi

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const maxWebhookBody = 2 << 20 // 2 MiB

func (c *Channel) handleWebhook(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		c.handleVerify(w, r)
	case http.MethodPost:
		c.handleEvent(w, r)
	default:
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
	}
}

func (c *Channel) handleVerify(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	mode := q.Get("hub.mode")
	token := q.Get("hub.verify_token")
	challenge := q.Get("hub.challenge")

	if mode != "subscribe" || subtle.ConstantTimeCompare([]byte(token), []byte(c.verifyToken)) != 1 {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, challenge)
}

// clockSkew is how far in the future a message time is still believed.
const clockSkew = 5 * time.Minute

// deliverBudget bounds how long one webhook request waits for the engine to
// store its messages; a variable so that tests can shorten it.
var deliverBudget = 20 * time.Second

// noteUnknownPhone counts a payload for another or an empty phone_number_id and
// logs at Warn, at most once a minute.
func (c *Channel) noteUnknownPhone(got string) {
	c.unknownPhone.Add(1)
	now := c.now().UnixNano()
	last := c.unknownPhoneLog.Load()
	if now-last >= int64(time.Minute) && c.unknownPhoneLog.CompareAndSwap(last, now) {
		c.log.Warn("cloudapi: webhook for another phone_number_id dropped; check options.phone_number_id and the Meta app routing",
			"account", c.account, "received", got, "configured", c.phoneNumberID, "dropped_total", c.unknownPhone.Load())
	}
}
func (c *Channel) handleEvent(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxWebhookBody)
	rawBody, err := io.ReadAll(r.Body)
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			http.Error(w, "payload too large", http.StatusRequestEntityTooLarge)
			return
		}
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}

	if !verifySignature(r.Header.Get("X-Hub-Signature-256"), c.appSecret, rawBody) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	var payload webhookPayload
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		http.Error(w, "bad request", http.StatusBadRequest)
		return
	}
	if payload.Object != "whatsapp_business_account" {
		w.WriteHeader(http.StatusOK)
		return
	}

	c.mu.Lock()
	handle := c.handle
	c.mu.Unlock()
	if handle == nil {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}

	statusStoreFailed := false
	// Deliver is bounded: past the budget the webhook answers 503 and Meta redelivers.
	deliverCtx, cancelDeliver := context.WithTimeout(r.Context(), deliverBudget)
	defer cancelDeliver()
	for _, entry := range payload.Entry {
		for _, change := range entry.Changes {
			if change.Field != "messages" && change.Field != fieldMessageEchoes {
				continue
			}
			val := change.Value
			// A payload without a phone_number_id, or for another number, is never ours (A12).
			if val.Metadata.PhoneNumberID == "" || val.Metadata.PhoneNumberID != c.phoneNumberID {
				c.noteUnknownPhone(val.Metadata.PhoneNumberID)
				continue
			}
			if change.Field == fieldMessageEchoes {
				for _, e := range val.MessageEchoes {
					echo, ok := c.toEcho(e, val.Metadata.DisplayPhoneNumber)
					if !ok {
						c.log.Warn("cloudapi: echo skipped: it has no id or recipient, or is not from the business number", "account", c.account)
						continue
					}
					if err := c.deps.ReportEcho(deliverCtx, echo); err != nil {
						c.log.Warn("cloudapi: echo not taken by the engine; Meta will redeliver", "account", c.account, "message_id", echo.PlatformID, "error", err)
						http.Error(w, "service unavailable", http.StatusServiceUnavailable)
						return
					}
				}
				continue
			}
			for _, status := range val.Statuses {
				if err := c.recordStatus(r.Context(), status); err != nil {
					c.log.Warn("cloudapi: could not record delivery status", "account", c.account, "message_id", status.ID, "status", status.Status, "error", err)
					statusStoreFailed = true
				}
			}
			contactsByID := indexContacts(val.Contacts)
			for _, m := range val.Messages {
				inbound, allIDs, bsuids := c.toInbound(m, contactsByID)
				if inbound.PlatformID == "" || inbound.SenderID == "" {
					c.log.Warn("cloudapi: inbound message skipped: it has no id or sender", "account", c.account,
						"has_id", inbound.PlatformID != "", "has_sender", inbound.SenderID != "")
					continue
				}
				c.rememberBSUIDs(bsuids)
				now := c.now()
				if m.Type != "system" && !inbound.SentAt.IsZero() && !inbound.SentAt.After(now.Add(clockSkew)) {
					// A local clock slightly behind Meta's must not leave the window closed.
					at := inbound.SentAt
					if at.After(now) {
						at = now
					}
					if err := c.recordInbound(r.Context(), allIDs, at); err != nil {
						c.log.Warn("cloudapi: could not record inbound service window", "account", c.account, "message_id", inbound.PlatformID, "error", err)
						// Let the inbound handler accept during a DB outage. Outbound
						// checks will retry while the window store is unavailable.
						if !errors.Is(err, errWindowStoreUnavailable) {
							http.Error(w, "could not record inbound service window", http.StatusInternalServerError)
							return
						}
					}
				}
				if inbound.SentAt.IsZero() {
					inbound.SentAt = now
				}
				b := channels.Backoff{Min: 100 * time.Millisecond, Max: 5 * time.Second}
				if err := channels.Deliver(deliverCtx, handle, inbound, b); err != nil {
					c.log.Warn("cloudapi: inbound not stored within the delivery budget; Meta will redeliver", "account", c.account, "message_id", inbound.PlatformID, "error", err)
					http.Error(w, "service unavailable", http.StatusServiceUnavailable)
					return
				}
			}
		}
	}

	if statusStoreFailed {
		c.log.Warn("cloudapi: could not record delivery status")
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
		return
	}
	w.WriteHeader(http.StatusOK)
}

func verifySignature(header, secret string, rawBody []byte) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	got, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil || len(got) != sha256.Size {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(rawBody)
	want := mac.Sum(nil)
	return hmac.Equal(got, want)
}

func indexContacts(contacts []webhookContact) map[string]webhookContact {
	out := make(map[string]webhookContact, len(contacts)*2)
	for _, ct := range contacts {
		if ct.WAID != "" {
			out[ct.WAID] = ct
		}
		if ct.UserID != "" {
			out[ct.UserID] = ct
		}
	}
	return out
}

func (c *Channel) toInbound(m webhookMessage, contacts map[string]webhookContact) (core.InboundMessage, []string, []string) {
	senderID := m.From
	if senderID == "" {
		senderID = m.FromUserID
	}

	var ct webhookContact
	var found bool
	if m.From != "" {
		ct, found = contacts[m.From]
	}
	if !found && m.FromUserID != "" {
		ct = contacts[m.FromUserID]
	}

	var allIDs []string
	addID := func(id string) {
		if id != "" && !slices.Contains(allIDs, id) {
			allIDs = append(allIDs, id)
		}
	}
	addID(senderID)
	addID(m.From)
	addID(m.FromUserID)
	addID(ct.WAID)
	addID(ct.UserID)

	var aliases []string
	for _, id := range allIDs {
		if id != senderID {
			aliases = append(aliases, id)
		}
	}

	var bsuids []string
	if m.FromUserID != "" {
		bsuids = append(bsuids, m.FromUserID)
	}
	if ct.UserID != "" && !slices.Contains(bsuids, ct.UserID) {
		bsuids = append(bsuids, ct.UserID)
	}
	if looksLikeBSUID(m.From) && !slices.Contains(bsuids, m.From) {
		bsuids = append(bsuids, m.From)
	}

	var sentAt time.Time
	if sec, err := strconv.ParseInt(m.Timestamp, 10, 64); err == nil && sec > 0 {
		sentAt = time.Unix(sec, 0).UTC()
	}

	text, atts := extractContent(m)

	return core.InboundMessage{
		PlatformID:    m.ID,
		Channel:       c.Name(),
		Account:       c.account,
		ChatID:        senderID,
		SenderID:      senderID,
		SenderAliases: aliases,
		SenderName:    ct.Profile.Name,
		Text:          text,
		Attachments:   atts,
		ReplyTo:       m.Context.ID,
		SentAt:        sentAt,
	}, allIDs, bsuids
}

// fieldMessageEchoes is the webhook field Meta uses for messages the business
// typed in the WhatsApp Business app (Coexistence).
const fieldMessageEchoes = "smb_message_echoes"

// toEcho maps a message_echoes entry: the chat is the customer (to), the sender
// is the business number (from).
func (c *Channel) toEcho(m webhookMessage, business string) (core.InboundMessage, bool) {
	if m.ID == "" || m.To == "" {
		return core.InboundMessage{}, false
	}
	// An echo is by definition sent from the business number: when that number
	// is known and the sender differs, it is not ours.
	if b, f := phoneDigits(business), phoneDigits(m.From); b != "" && f != "" && b != f {
		return core.InboundMessage{}, false
	}
	var sentAt time.Time
	if sec, err := strconv.ParseInt(m.Timestamp, 10, 64); err == nil && sec > 0 {
		sentAt = time.Unix(sec, 0).UTC()
	}
	if sentAt.IsZero() || sentAt.After(c.now().Add(clockSkew)) {
		sentAt = c.now()
	}
	text, atts := extractContent(m)
	return core.InboundMessage{
		PlatformID:  m.ID,
		Channel:     c.Name(),
		Account:     c.account,
		ChatID:      m.To,
		SenderID:    m.From,
		Text:        text,
		Attachments: atts,
		SentAt:      sentAt,
	}, true
}

func phoneDigits(s string) string {
	var b strings.Builder
	for _, r := range s {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func extractContent(m webhookMessage) (string, []core.Attachment) {
	switch m.Type {
	case "text":
		return m.Text.Body, nil
	case "image":
		return m.Image.Caption, mediaSlice(m.Image)
	case "audio":
		return "", mediaSlice(m.Audio)
	case "video":
		return m.Video.Caption, mediaSlice(m.Video)
	case "document":
		return m.Document.Caption, mediaSlice(m.Document)
	case "sticker":
		return "", mediaSlice(m.Sticker)
	case "button":
		return interactiveReplyText(m.Button.Text, m.Button.Payload), nil
	case "interactive":
		if m.Interactive.ButtonReply.Title != "" || m.Interactive.ButtonReply.ID != "" {
			return interactiveReplyText(m.Interactive.ButtonReply.Title, m.Interactive.ButtonReply.ID), nil
		}
		return interactiveReplyText(m.Interactive.ListReply.Title, m.Interactive.ListReply.ID), nil
	default:
		return "", nil
	}
}

func interactiveReplyText(title, id string) string {
	title = strings.TrimSpace(title)
	id = strings.TrimSpace(id)
	switch {
	case title != "" && id != "" && title != id:
		return title + " (" + id + ")"
	case title != "":
		return title
	default:
		return id
	}
}

func mediaSlice(med *webhookMedia) []core.Attachment {
	if med == nil || med.ID == "" {
		return nil
	}
	return []core.Attachment{{
		Ref:  med.ID,
		MIME: med.MIMEType,
	}}
}

type webhookPayload struct {
	Object string `json:"object"`
	Entry  []struct {
		ID      string `json:"id"`
		Changes []struct {
			Field string `json:"field"`
			Value struct {
				Metadata struct {
					PhoneNumberID      string `json:"phone_number_id"`
					DisplayPhoneNumber string `json:"display_phone_number"`
				} `json:"metadata"`
				Contacts []webhookContact `json:"contacts"`
				Messages []webhookMessage `json:"messages"`
				Statuses []webhookStatus  `json:"statuses"`
				// MessageEchoes is set for the smb_message_echoes field.
				MessageEchoes []webhookMessage `json:"message_echoes"`
			} `json:"value"`
		} `json:"changes"`
	} `json:"entry"`
}

type webhookStatus struct {
	ID        string `json:"id"`
	Status    string `json:"status"`
	Timestamp string `json:"timestamp"`
	Errors    []struct {
		Code int64 `json:"code"`
	} `json:"errors"`
	Pricing *struct {
		Billable *bool  `json:"billable"`
		Category string `json:"category"`
		Type     string `json:"type"`
	} `json:"pricing"`
}

type webhookContact struct {
	Profile struct {
		Name string `json:"name"`
	} `json:"profile"`
	WAID   string `json:"wa_id"`
	UserID string `json:"user_id"`
}

type webhookMessage struct {
	From       string `json:"from"`
	FromUserID string `json:"from_user_id"`
	To         string `json:"to"`
	ID         string `json:"id"`
	Timestamp  string `json:"timestamp"`
	Type       string `json:"type"`
	Context    struct {
		ID string `json:"id"`
	} `json:"context"`
	Text struct {
		Body string `json:"body"`
	} `json:"text"`
	Image    *webhookMedia `json:"image"`
	Audio    *webhookMedia `json:"audio"`
	Video    *webhookMedia `json:"video"`
	Document *webhookMedia `json:"document"`
	Sticker  *webhookMedia `json:"sticker"`
	Button   struct {
		Text    string `json:"text"`
		Payload string `json:"payload"`
	} `json:"button"`
	Interactive struct {
		Type        string `json:"type"`
		ButtonReply struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"button_reply"`
		ListReply struct {
			ID    string `json:"id"`
			Title string `json:"title"`
		} `json:"list_reply"`
	} `json:"interactive"`
}

type webhookMedia struct {
	ID       string `json:"id"`
	MIMEType string `json:"mime_type"`
	Caption  string `json:"caption"`
}
