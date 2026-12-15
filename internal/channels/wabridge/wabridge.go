// Package wabridge is the engine side of the WhatsApp linked-device channel. It
// implements ext.Channel, ext.Typer, ext.Reporter, ext.Pairer and
// ext.SubjectHandler over the 0600 Unix socket of cmd/whosqu-wa-bridge, the only
// process that links whatsmeow. The unofficial client is opt-in: a channel needs
// options.risk_acceptance set to Acceptance.
package wabridge

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// Kind is the channel kind.
const Kind = "wa-bridge"

// Acceptance is the sentence the operator writes to opt in to the unofficial client.
const Acceptance = "I accept that WhatsApp may ban this number for using an unofficial client"

const maxText = 4096

const bridgeKeepAlive = 30 * time.Second

var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// Channel is one WhatsApp account served by the bridge.
type Channel struct {
	channels.Health
	tenant   core.TenantID
	account  string
	socket   string
	group    string
	accept   string
	allow    []string
	guard    channels.OutboundGuard
	resume   channels.Resumer
	log      func(msg string, args ...any)
	retry    channels.Backoff
	callWait time.Duration

	deps     channels.Deps
	side     chan sideEvent
	degraded string // last reported degraded reason; empty when healthy

	mu   sync.Mutex
	sess *session
}

// sideEvent is a pushed bridge event that is not an inbound message.
type sideEvent struct {
	echo  *core.InboundMessage
	read  *readEvent
	state *stateEvent
}

type readEvent struct {
	Account    string   `json:"account"`
	MessageIDs []string `json:"message_ids"`
}

type stateEvent struct {
	Account string `json:"account"`
	State   string `json:"state"`
	Reason  string `json:"reason,omitempty"`
}

var (
	_ ext.Channel        = (*Channel)(nil)
	_ ext.Typer          = (*Channel)(nil)
	_ ext.Reporter       = (*Channel)(nil)
	_ ext.Pairer         = (*Channel)(nil)
	_ ext.SubjectHandler = subject{}
)

// Factory returns the ext.ChannelFactory of the bridge client.
func Factory(deps channels.Deps) ext.ChannelFactory {
	return channels.NewFactory(Kind, deps, func(ctx context.Context, cfg ext.ChannelConfig, d channels.Deps) (ext.Channel, error) {
		return New(ctx, cfg, d)
	})
}

// New validates the options without connecting.
func New(_ context.Context, cfg ext.ChannelConfig, deps channels.Deps) (*Channel, error) {
	if err := channels.CheckOptions(cfg, "risk_acceptance", "group_trigger", "socket"); err != nil {
		return nil, err
	}
	if !core.ValidTenantID(cfg.Tenant) {
		return nil, core.ErrInvalidTenantID
	}
	o, err := channels.StringOptions(cfg)
	if err != nil {
		return nil, err
	}
	if o["risk_acceptance"] != Acceptance {
		return nil, fmt.Errorf("wabridge: this connection is unofficial; to opt in set options.risk_acceptance to %q", Acceptance)
	}
	if _, err := channels.GroupAll(cfg); err != nil {
		return nil, err
	}
	refs, err := channels.SecretRefs(cfg)
	if err != nil || len(refs) > 0 {
		return nil, errors.New("wabridge: it uses no secrets; link the account with the pair command")
	}
	if !accountName.MatchString(cfg.Account) {
		return nil, errors.New("wabridge: account must be lowercase letters, digits, - or _")
	}
	if o["socket"] == "" {
		return nil, errors.New("wabridge: options.socket is required")
	}
	c := &Channel{tenant: cfg.Tenant, account: cfg.Account, socket: o["socket"], group: o["group_trigger"], accept: o["risk_acceptance"],
		allow: slices.Clone(deps.Allow), guard: deps.Outbound, callWait: 3 * time.Minute,
		deps: deps, side: make(chan sideEvent, 64),
		retry: channels.Backoff{Min: time.Second, Max: 30 * time.Second}}
	lg := deps.Logger()
	c.resume = channels.Resumer{Tenant: cfg.Tenant, Progress: deps.Progress, Log: lg}
	c.log = lg.Warn
	return c, nil
}

// Name implements ext.Channel.
func (c *Channel) Name() string { return Kind }

// Account implements ext.Channel.
func (c *Channel) Account() string { return c.account }

type attachParams struct {
	Account        string   `json:"account"`
	GroupTrigger   string   `json:"group_trigger,omitempty"`
	RiskAcceptance string   `json:"risk_acceptance"`
	Allow          []string `json:"allow,omitempty"`
}

type inboundEvent struct {
	Account string              `json:"account"`
	Seq     int64               `json:"seq"`
	Message core.InboundMessage `json:"message"`
}

type ackParams struct {
	Account string `json:"account"`
	Seq     int64  `json:"seq"`
	OK      bool   `json:"ok"`
}

func (c *Channel) current() *session {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.sess
}

func (c *Channel) setSession(s *session) {
	c.mu.Lock()
	c.sess = s
	c.mu.Unlock()
}

func (c *Channel) rpc(ctx context.Context) (*session, error) {
	s := c.current()
	if s == nil {
		return nil, errors.Join(errBridgeDown, errors.New("not connected"))
	}
	select {
	case <-s.done:
		return nil, errors.Join(errBridgeDown, errors.New("connection closed"))
	default:
	}
	return s, nil
}

// Run connects to the bridge, attaches the account and delivers inbound
// messages until ctx ends. A lost connection is re-established with backoff; the
// bridge keeps the WhatsApp session meanwhile.
func (c *Channel) Run(ctx context.Context, handle ext.Handler) error {
	defer c.Set("stopped")
	for ctx.Err() == nil {
		c.Set("connecting")
		err := c.serve(ctx, handle)
		c.setSession(nil)
		if ctx.Err() != nil {
			break
		}
		c.Set("reconnecting")
		c.log("wabridge: connection lost", "account", c.account, "error", err)
		if !c.retry.Wait(ctx, 0) {
			break
		}
	}
	return ctx.Err()
}

func (c *Channel) serve(ctx context.Context, handle ext.Handler) error {
	inbound := make(chan inboundEvent, 64)
	s, err := dial(ctx, c.socket, func(m message) {
		switch m.Event {
		case "inbound":
			var e inboundEvent
			if json.Unmarshal(m.Params, &e) == nil && e.Account == c.account {
				select {
				case inbound <- e:
				default: // full: left unacknowledged, WhatsApp redelivers
					c.log("wabridge: inbound queue full", "account", c.account)
				}
			}
		case "echo":
			var msg core.InboundMessage
			if json.Unmarshal(m.Params, &msg) == nil && msg.Account == c.account {
				c.queueSide(sideEvent{echo: &msg})
			}
		case "read":
			var rd readEvent
			if json.Unmarshal(m.Params, &rd) == nil && rd.Account == c.account {
				c.queueSide(sideEvent{read: &rd})
			}
		case "state":
			var st stateEvent
			if json.Unmarshal(m.Params, &st) == nil && st.Account == c.account {
				c.queueSide(sideEvent{state: &st})
			}
		}
	}, c.log)
	if err != nil {
		return err
	}
	defer s.close()
	var res struct {
		State string `json:"state"`
	}
	if err := s.control(ctx, "attach", attachParams{Account: c.account, GroupTrigger: c.group, RiskAcceptance: c.accept, Allow: c.allow}, &res); err != nil {
		return err
	}
	c.setSession(s)
	c.Set("connected")
	c.retryReset()
	return c.receive(ctx, s, handle, inbound, bridgeKeepAlive)
}

func (c *Channel) receive(ctx context.Context, s *session, handle ext.Handler, inbound <-chan inboundEvent, keepAlive time.Duration) error {
	ticker := time.NewTicker(keepAlive)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-s.done:
			return errors.Join(errBridgeDown, s.cause())
		case <-ticker.C:
			if err := s.control(ctx, "hello", nil, nil); err != nil {
				return fmt.Errorf("wabridge: keepalive: %w", err)
			}
		case e := <-inbound:
			// The bridge waits for the ack of each message, so a queued echo or
			// read came before this one.
			for queued := true; queued; {
				select {
				case side := <-c.side:
					c.handleSide(ctx, side)
				default:
					queued = false
				}
			}
			c.deliver(ctx, s, handle, e)
		case e := <-c.side:
			c.handleSide(ctx, e)
		}
	}
}

func (c *Channel) queueSide(e sideEvent) {
	select {
	case c.side <- e:
	default: // an echo is best effort; a state change is repeated by the bridge
		c.log("wabridge: event queue full", "account", c.account)
	}
}

// handleSide reports an echo or a degraded state to the engine. The echo is
// never acknowledged: the bridge does not wait for one.
func (c *Channel) handleSide(ctx context.Context, e sideEvent) {
	switch {
	case e.echo != nil:
		m := *e.echo
		m.Channel, m.Account = c.Name(), c.account
		if err := c.deps.ReportEcho(ctx, m); err != nil {
			c.log("wabridge: the engine did not take an echo", "account", c.account, "error", err)
		}
	case e.read != nil:
		if err := c.deps.ReportRead(ctx, c.Name(), c.account, e.read.MessageIDs); err != nil {
			c.log("wabridge: the engine did not take a read", "account", c.account, "error", err)
		}
	case e.state != nil:
		if e.state.State != "degraded" {
			c.degraded = ""
			return
		}
		reason := degradedReason(e.state.Reason)
		if reason == c.degraded {
			return
		}
		c.degraded = reason
		c.deps.ReportDegraded(ctx, c.Name(), c.account, reason)
	}
}

// degradedReason limits a bridge-provided reason to the known codes: it reaches
// the audit log and the event bus, so free text from the socket is never kept.
func degradedReason(r string) string {
	switch r {
	case "undecryptable_burst", "hosted_lid_session", "logged_out", "recovered":
		return r
	}
	return "unknown"
}

func (c *Channel) retryReset() { c.retry.Reset() }

// deliver hands one message to the engine and acknowledges it to the bridge
// only when the engine stored it.
func (c *Channel) deliver(ctx context.Context, s *session, handle ext.Handler, e inboundEvent) {
	m := e.Message
	m.Channel, m.Account = c.Name(), c.account
	herr := handle(ctx, m)
	ok := herr == nil
	if herr != nil {
		c.log("wabridge: the engine did not store an inbound message; it is not acknowledged and WhatsApp will redeliver",
			"account", c.account, "seq", e.Seq, "error", herr)
	}
	actx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	if err := s.call(actx, "ack", ackParams{Account: c.account, Seq: e.Seq, OK: ok}, nil); err != nil {
		c.log("wabridge: acknowledging a message", "account", c.account, "error", err)
	}
}

type sendParams struct {
	Account        string           `json:"account"`
	ChatID         string           `json:"chat_id"`
	IdempotencyKey string           `json:"idempotency_key,omitempty"`
	Piece          int              `json:"piece"`
	Approved       bool             `json:"approved,omitempty"`
	Text           string           `json:"text,omitempty"`
	Poll           *core.Poll       `json:"poll,omitempty"`
	Attachment     *core.Attachment `json:"attachment,omitempty"`
	Data           []byte           `json:"data,omitempty"`
}

// Send implements ext.Channel. The message is split into pieces (text, poll or
// one attachment each) and progress is durable per piece, so a retry resumes
// after the pieces already delivered. A chat that never wrote first receives
// nothing unless the operator listed it or the message carries a valid
// approval seal.
func (c *Channel) Send(ctx context.Context, msg core.OutboundMessage) (string, error) {
	if msg.Channel != c.Name() || msg.Account != c.account {
		return "", errors.Join(channels.ErrPermanent, errors.New("wabridge: message for another channel"))
	}
	if err := channels.CheckTenant(c.tenant, msg.TenantID); err != nil {
		return "", err
	}
	if msg.Template != nil {
		return "", errors.Join(channels.ErrPermanent, errors.New("wabridge: templates are not supported"))
	}
	type piece struct {
		text string
		poll *core.Poll
		att  *core.Attachment
	}
	var pieces []piece
	if msg.Interactive != nil {
		text, err := channels.FormatInteractiveText(msg.Interactive)
		if err != nil {
			return "", errors.Join(channels.ErrPermanent, err)
		}
		for _, t := range channels.Split(text, maxText) {
			pieces = append(pieces, piece{text: t})
		}
	} else if msg.Poll != nil {
		pieces = append(pieces, piece{poll: msg.Poll})
	} else {
		for _, t := range channels.Split(msg.Text, maxText) {
			pieces = append(pieces, piece{text: t})
		}
	}
	for i := range msg.Attachments {
		pieces = append(pieces, piece{att: &msg.Attachments[i]})
	}
	return c.resume.Send(ctx, msg.IdempotencyKey, len(pieces), func(i int) (string, error) {
		p := pieces[i]
		params := sendParams{Account: c.account, ChatID: msg.ChatID, IdempotencyKey: msg.IdempotencyKey, Piece: i,
			Approved: msg.IsApproved(), Text: p.text, Poll: p.poll}
		if p.att != nil {
			// The guard checks content, per-kind size and handle token before
			// returning a private copy. The bridge never sees a local path.
			f, err := c.guard.OpenOutbound(*p.att)
			if err != nil {
				return "", err
			}
			data, err := io.ReadAll(f)
			f.Close()
			if err != nil {
				return "", errors.Join(channels.ErrPermanent, errors.New("wabridge: attachment cannot be read"))
			}
			a := *p.att
			a.Path, a.HandleToken = "", ""
			params.Attachment, params.Data = &a, data
		}
		s, err := c.rpc(ctx)
		if err != nil {
			return "", err
		}
		cctx, cancel := context.WithTimeout(ctx, c.callWait)
		defer cancel()
		var res struct {
			PlatformID string `json:"platform_id"`
		}
		if err := s.call(cctx, "send", params, &res); err != nil {
			return "", err
		}
		return res.PlatformID, nil
	})
}

// Fetch implements ext.Channel: the bridge downloads and decrypts the file.
func (c *Channel) Fetch(ctx context.Context, att core.Attachment) (io.ReadCloser, error) {
	s, err := c.rpc(ctx)
	if err != nil {
		return nil, err
	}
	var res struct {
		Data []byte `json:"data"`
	}
	if err := s.call(ctx, "fetch", map[string]string{"account": c.account, "ref": att.Ref}, &res); err != nil {
		return nil, err
	}
	if len(res.Data) > channels.MaxAttachment {
		return nil, errors.Join(channels.ErrPermanent, errors.New("wabridge: file is too large"))
	}
	return io.NopCloser(bytes.NewReader(res.Data)), nil
}

// Typing implements ext.Typer. It is best effort.
func (c *Channel) Typing(ctx context.Context, chatID string, active bool) error {
	s, err := c.rpc(ctx)
	if err != nil {
		return err
	}
	return s.call(ctx, "typing", map[string]any{"account": c.account, "chat_id": chatID, "active": active}, nil)
}

// Status implements ext.Reporter.
func (c *Channel) Status(ctx context.Context) ext.ChannelStatus {
	s, err := c.rpc(ctx)
	if err != nil {
		return ext.ChannelStatus{Detail: "bridge unreachable"}
	}
	var res struct {
		State     string `json:"state"`
		Connected bool   `json:"connected"`
	}
	cctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := s.call(cctx, "status", map[string]string{"account": c.account}, &res); err != nil {
		return ext.ChannelStatus{Detail: "bridge unreachable"}
	}
	return ext.ChannelStatus{Connected: res.Connected, Detail: res.State}
}

// Pair implements ext.Pairer: onQR gets each QR code until the phone links this
// device. It uses its own connection, so it works without Run; the account must
// not be attached.
func (c *Channel) Pair(ctx context.Context, onQR func(code string)) error {
	s, err := dial(ctx, c.socket, func(m message) {
		if m.Event != "qr" {
			return
		}
		var e struct {
			Account string `json:"account"`
			Code    string `json:"code"`
		}
		if json.Unmarshal(m.Params, &e) == nil && e.Account == c.account {
			onQR(e.Code)
		}
	}, c.log)
	if err != nil {
		return err
	}
	defer s.close()
	return s.call(ctx, "pair", map[string]string{"account": c.account}, nil)
}

func (c *Channel) subjectName() string { return "wa-bridge:" + c.account }

// jids derives the WhatsApp addresses of a contact from its identities.
func jids(ctx context.Context, db *sql.DB, p core.PrincipalID) ([]string, error) {
	const query = `SELECT DISTINCT kind, value FROM contact_identities WHERE platform IN ('whatsapp', 'wa-bridge')`
	var rows *sql.Rows
	var err error
	if p == "" {
		rows, err = db.QueryContext(ctx, query)
	} else {
		rows, err = db.QueryContext(ctx, query+" AND contact_id = ?", string(p))
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var kind, value string
		if err := rows.Scan(&kind, &value); err != nil {
			return nil, err
		}
		value = strings.TrimPrefix(strings.TrimSpace(value), "+")
		switch {
		case value == "":
		case strings.Contains(value, "@"):
			out = append(out, value)
		case kind == "lid":
			out = append(out, value+"@lid")
		case kind == "jid" || kind == "phone":
			out = append(out, value+"@s.whatsapp.net")
		}
	}
	return out, rows.Err()
}

// SubjectHandler: the bridge holds contact names, LID maps and the reply-only
// list of a person in its session database; Erase removes them (Ley 1581).
type subject struct{ c *Channel }

// Subject returns the ext.SubjectHandler that erases people from the session database of this account.
func (c *Channel) Subject() ext.SubjectHandler { return subject{c} }

func (s subject) Name() string { return s.c.subjectName() }

// Export has nothing to add: the session database holds encryption state and
// chat ids, not content.
func (s subject) Export(context.Context, core.TenantID, *sql.DB, core.PrincipalID) (any, error) {
	return nil, nil
}

func (s subject) Erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	return s.c.erase(ctx, tenant, db, p)
}

func (s subject) Merge(context.Context, core.TenantID, *sql.DB, core.PrincipalID, core.PrincipalID) error {
	return nil
}

// ForgetTenant removes the tenant's known WhatsApp identities from this
// account's bridge cache before its local contact database is deleted.
func (c *Channel) ForgetTenant(ctx context.Context, tenant core.TenantID, db *sql.DB) error {
	return c.erase(ctx, tenant, db, "")
}

func (c *Channel) erase(ctx context.Context, tenant core.TenantID, db *sql.DB, p core.PrincipalID) error {
	if tenant != c.tenant {
		return errors.Join(channels.ErrPermanent, errors.New("wabridge: erasure for another tenant"))
	}
	list, err := jids(ctx, db, p)
	if err != nil {
		return err
	}
	if len(list) == 0 {
		if p != "" {
			c.log("wabridge: contact erasure found no WhatsApp addresses", "account", c.account)
		}
		return nil
	}
	s, err := dial(ctx, c.socket, nil, c.log)
	if err != nil {
		return err
	}
	defer s.close()
	for len(list) > 0 {
		n := min(len(list), 200)
		if err := s.control(ctx, "forget", map[string]any{"account": c.account, "jids": list[:n]}, nil); err != nil {
			return err
		}
		list = list[n:]
	}
	return nil
}
