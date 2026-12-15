package main

import (
	"container/list"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
	"google.golang.org/protobuf/proto"
)

const (
	kind    = "wa-bridge"
	maxText = 4096
	// sendGap spaces consecutive messages of one account.
	sendGap = 2 * time.Second
	// fatalDelay holds back a restart after WhatsApp ended the session, so that
	// the bridge does not keep reconnecting a banned or replaced account.
	fatalDelay = time.Hour
)

// permanentError marks a failure that a retry cannot fix.
type permanentError struct{ err error }

func (e permanentError) Error() string { return e.err.Error() }
func (e permanentError) Unwrap() error { return e.err }

func permanent(err error) error { return permanentError{err} }

func isPermanent(err error) bool {
	var p permanentError
	return errors.As(err, &p)
}

// client is the part of whatsmeow the bridge uses.
type client interface {
	Paired() bool
	// Self returns the phone number and LID identities of the account.
	Self() (jid, lid types.JID)
	// Handle registers the event handler. Returning false leaves a message
	// unacknowledged. For undecryptable messages it also suppresses retries.
	Handle(func(any) bool)
	QR(ctx context.Context) (<-chan wm.QRChannelItem, error)
	Connect(ctx context.Context) error
	Disconnect()
	Connected() bool
	GenerateMessageID() types.MessageID
	Send(ctx context.Context, to types.JID, msg *waE2E.Message, id types.MessageID) error
	Typing(ctx context.Context, to types.JID, composing bool) error
	// Presence shows the account as online or not.
	Presence(ctx context.Context, available bool) error
	Download(ctx context.Context, msg wm.DownloadableMessage, file wm.File) error
	// Upload stores an outbound file on the WhatsApp servers.
	Upload(ctx context.Context, data []byte, kind wm.MediaType) (wm.UploadResponse, error)
}

// sink receives inbound messages. It reports true only when the core stored the
// message durably, so that the bridge never acknowledges a message that was lost.
type sink interface {
	deliver(ctx context.Context, account string, msg Inbound) bool
}

// acct is one linked WhatsApp account with its own session database.
type acct struct {
	account  string
	dir      string
	path     string // session database wa-session-<account>.db
	groupAll bool
	// allow holds the chats, as JID strings, that may receive a message before
	// they wrote: the operator allow list. Everything else is reply-only.
	allow map[string]bool

	open   func(ctx context.Context, db *sql.DB) (client, error)
	gap    time.Duration
	fatal  time.Duration
	settle time.Duration // wait after pairing for the first login

	// retryMin and retryMax bound the growing wait after a failed attempt (5 s and 5 min when zero).
	retryMin, retryMax time.Duration

	state atomic.Value // string
	sink  atomic.Pointer[sinkBox]

	mu  sync.Mutex
	cli client // non-nil while run is connected
	db  *sql.DB

	sendMu   sync.Mutex
	lastSend time.Time

	onlineFor    time.Duration // how long a typing call keeps the account online
	offlineMu    sync.Mutex
	offlineTimer *time.Timer

	deliveryMu sync.Mutex
	sentIDs    map[types.MessageID]*list.Element
	sentOrder  list.List

	coexistenceMu   sync.Mutex
	breakers        map[types.JID]decryptBreaker
	sweepAt         time.Time
	lastDegraded    map[string]time.Time
	recoveryPending bool
	awaitingDecrypt bool
	suppressed      atomic.Uint64

	cfgMu   sync.RWMutex
	running bool // the connection loop runs
	pairing bool // a pair call runs
}

type sinkBox struct{ s sink }

func newAcct(dir, account string) *acct {
	return &acct{account: account, dir: dir, path: sessionPath(dir, account), allow: map[string]bool{},
		open: openClient, gap: sendGap, fatal: fatalDelay, settle: time.Minute, onlineFor: typingOnline}
}

func (c *acct) setState(s string) { c.state.Store(s) }

func (c *acct) getState() string {
	s, _ := c.state.Load().(string)
	if s == "" {
		return "stopped"
	}
	cli, _ := c.session()
	if s == "connected" && cli != nil && !cli.Connected() {
		return "reconnecting"
	}
	return s
}

func (c *acct) setSink(s sink) { c.sink.Store(&sinkBox{s}) }

func (c *acct) session() (client, *sql.DB) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.cli, c.db
}

// configure applies the options of an attach call.
func (c *acct) configure(p AttachParams) error {
	var all bool
	switch p.GroupTrigger {
	case "", "mention":
	case "all":
		all = true
	default:
		return permanent(errors.New("bridge: group_trigger must be mention or all"))
	}
	allow := allowList(p.Allow)
	c.cfgMu.Lock()
	c.groupAll, c.allow = all, allow
	c.cfgMu.Unlock()
	return nil
}

func (c *acct) isGroupAll() bool {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.groupAll
}

func (c *acct) isAllowed(jid string) bool {
	c.cfgMu.RLock()
	defer c.cfgMu.RUnlock()
	return c.allow[jid]
}

// loop keeps the account connected until ctx ends. A session that ended
// (banned, replaced, logged out) is held back before the next attempt.
func (c *acct) loop(ctx context.Context) {
	delay := retryDelay{min: c.retryMin, max: c.retryMax}
	for ctx.Err() == nil {
		started := time.Now()
		hold, err := c.run(ctx)
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > time.Minute {
			delay.reset() // it ran for a while: start again from the minimum
		}
		if hold <= 0 {
			hold = delay.next()
		}
		slog.Warn("bridge: session ended; reconnecting later", "account", c.account, "error", err, "retry_in", hold)
		select {
		case <-ctx.Done():
			return
		case <-time.After(hold):
		}
	}
}

// retryDelay doubles from min to max (5 s and 5 min when zero).
type retryDelay struct {
	min, max time.Duration
	cur      time.Duration
}

func (r *retryDelay) next() time.Duration {
	lo, hi := r.min, r.max
	if lo <= 0 {
		lo = 5 * time.Second
	}
	if hi <= 0 {
		hi = 5 * time.Minute
	}
	r.cur = min(max(2*r.cur, lo), hi)
	return r.cur
}

func (r *retryDelay) reset() { r.cur = 0 }

// connectFailureHold decides how long to wait after a connect failure. A
// logged-out, banned or outdated client is retried only after the fatal delay:
// reconnecting every few seconds can make a ban worse. Other reasons (server
// errors) return 0 and fall under the growing backoff of loop.
func connectFailureHold(r events.ConnectFailureReason, fatal time.Duration) time.Duration {
	switch {
	case r.IsLoggedOut(), r == events.ConnectFailureTempBanned, r == events.ConnectFailureClientOutdated,
		r == events.ConnectFailureBadUserAgent, r == events.ConnectFailureCATExpired, r == events.ConnectFailureCATInvalid:
		return fatal
	}
	return 0
}

// run connects and blocks until the session ends. It returns how long to wait
// before the next attempt.
func (c *acct) run(ctx context.Context) (time.Duration, error) {
	c.setState("connecting")
	state := "stopped"
	defer func() { c.setState(state) }()
	db, err := openSession(ctx, c.path)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	cli, err := c.open(ctx, db)
	if err != nil {
		return 0, err
	}
	if !cli.Paired() {
		state = "unpaired"
		return 30 * time.Second, errors.New("bridge: the account is not linked; run pair")
	}

	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	type end struct {
		state string
		hold  time.Duration
	}
	ended := make(chan end, 1)
	finish := func(s string, hold time.Duration) {
		select {
		case ended <- end{s, hold}:
		default:
		}
	}
	cli.Handle(func(evt any) bool {
		switch e := evt.(type) {
		case *events.Connected:
			c.setState("connected")
			slog.Info("bridge: connected", "account", c.account)
		case *events.Disconnected:
			c.setState("reconnecting")
			slog.Warn("bridge: disconnected", "account", c.account)
		case *events.KeepAliveTimeout:
			slog.Warn("bridge: WhatsApp keepalive timed out", "account", c.account,
				"consecutive_failures", e.ErrorCount, "last_success", e.LastSuccess)
		case *events.KeepAliveRestored:
			slog.Info("bridge: WhatsApp keepalive recovered", "account", c.account)
		case *events.LoggedOut:
			c.degraded("logged_out", time.Now())
			finish("logged out", c.fatal)
		case *events.StreamReplaced:
			finish("replaced by another client", c.fatal)
		case *events.ClientOutdated:
			finish("client outdated", c.fatal)
		case *events.TemporaryBan:
			finish("temporarily banned", max(c.fatal, e.Expire))
		case *events.ConnectFailure:
			slog.Warn("bridge: connection refused", "account", c.account, "reason", e.Reason.String())
			finish("connection refused ("+e.Reason.NumberString()+")", connectFailureHold(e.Reason, c.fatal))
		case *events.UndecryptableMessage:
			if !c.dropHostedLID(e.Info.MessageSource) &&
				!c.allowDecryptRetry(e.Info.Chat.ToNonAD(), time.Now()) {
				// Acknowledge and drop. whatsmeow has no separate retry receipt
				// control. Dropped messages are lost to the bridge, and the
				// degraded state asks the owner to check the phone.
				count := c.suppressed.Add(1)
				slog.Warn("bridge: suppressed undecryptable messages", "account", c.account, "count", count)
			}
			return true
		case *events.Receipt:
			if readByAccount(e) {
				// Without an ack WhatsApp sends the receipt again once the core is back.
				return c.push("read", ReadEvent{Account: c.account, MessageIDs: e.MessageIDs})
			}
		case *events.Message:
			if c.dropHostedLID(e.Info.MessageSource) {
				return true
			}
			c.decrypted(e.Info.Chat.ToNonAD(), time.Now())
			msg, chats, ok := c.inbound(cli, e)
			if e.Info.IsFromMe {
				if ok {
					c.push("echo", msg)
				}
				return true
			}
			if e.Message.GetPollUpdateMessage() != nil {
				msg.Vote = readPollVote(ctx, cli, e, msg.ChatID, c.account)
				ok = msg.Vote != nil
			}
			if !ok {
				return true
			}
			// Recorded first: the reply may be sent before the core answers.
			if err := remember(ctx, db, chats...); err != nil {
				slog.Error("bridge: recording a chat", "account", c.account, "error", err)
				return false
			}
			box := c.sink.Load()
			if box == nil {
				return false // no core attached: WhatsApp delivers it again
			}
			return box.s.deliver(ctx, c.account, msg)
		}
		return true
	})
	c.mu.Lock()
	c.cli, c.db = cli, db
	c.mu.Unlock()
	defer func() {
		cancel() // releases a handler waiting for the core
		cli.Disconnect()
		c.mu.Lock()
		c.cli, c.db = nil, nil
		c.mu.Unlock()
	}()
	if err := cli.Connect(ctx); err != nil {
		return 0, fmt.Errorf("bridge: connect: %w", err)
	}
	select {
	case <-ctx.Done():
		return 0, ctx.Err()
	case e := <-ended:
		state = e.state
		c.setState(e.state)
		slog.Error("bridge: session ended", "account", c.account, "reason", e.state)
		return e.hold, fmt.Errorf("bridge: session ended: %s", e.state)
	}
}

// readByAccount reports whether a person read a direct chat on another device of
// this account. The bridge itself never marks messages as read.
func readByAccount(e *events.Receipt) bool {
	if !e.IsFromMe || e.IsGroup {
		return false
	}
	switch e.Type {
	case types.ReceiptTypeRead, types.ReceiptTypeReadSelf, types.ReceiptTypePlayed, types.ReceiptTypePlayedSelf:
		return len(e.MessageIDs) > 0
	}
	return false
}

// pair shows QR codes through onQR until the phone links this device. The
// account must not be running.
func (c *acct) pair(ctx context.Context, onQR func(code string)) error {
	db, err := openSession(ctx, c.path)
	if err != nil {
		return err
	}
	defer db.Close()
	cli, err := c.open(ctx, db)
	if err != nil {
		return err
	}
	if cli.Paired() {
		return permanent(fmt.Errorf("bridge: already linked; unlink it on the phone and delete wa-session-%s.db to link again", c.account))
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	loggedIn := make(chan struct{}, 1)
	cli.Handle(func(evt any) bool {
		switch evt.(type) {
		case *events.Connected:
			select {
			case loggedIn <- struct{}{}:
			default:
			}
		case *events.LoggedOut:
			c.degraded("logged_out", time.Now())
		case *events.Message:
			return false // left for the running account
		}
		return true
	})
	codes, err := cli.QR(ctx)
	if err != nil {
		return fmt.Errorf("bridge: pairing: %w", err)
	}
	defer cli.Disconnect()
	if err := cli.Connect(ctx); err != nil {
		return fmt.Errorf("bridge: connect: %w", err)
	}
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case item, ok := <-codes:
			switch {
			case !ok:
				return errors.New("bridge: pairing ended without linking")
			case item.Event == wm.QRChannelEventCode:
				onQR(item.Code)
			case item.Event == wm.QRChannelSuccess.Event:
				// The first login after linking uploads the keys.
				select {
				case <-loggedIn:
					return nil
				case <-time.After(c.settle):
					return errors.New("bridge: linked, but the first login did not finish; attach the account to complete it")
				case <-ctx.Done():
					return ctx.Err()
				}
			case item.Error != nil:
				return fmt.Errorf("bridge: pairing: %w", item.Error)
			default:
				return fmt.Errorf("bridge: pairing: %s", item.Event)
			}
		}
	}
}

// allowList reads the operator allow list: JIDs, or plain phone numbers. An
// entry that does not parse, or names a group, is ignored (fail closed).
func allowList(chats []string) map[string]bool {
	out := map[string]bool{}
	for _, s := range chats {
		s = strings.TrimPrefix(strings.TrimSpace(s), "+")
		if s != "" && !strings.Contains(s, "@") {
			s += "@" + types.DefaultUserServer
		}
		if j, err := chatJID(s); err == nil && j.Server != types.GroupServer {
			out[j.String()] = true
		}
	}
	return out
}

// mayWrite reports whether to may receive a message: the chat wrote first, the
// operator listed it, or the core marked this very message as approved. Groups
// only ever get replies.
func (c *acct) mayWrite(ctx context.Context, db *sql.DB, to types.JID, approved bool) (bool, error) {
	if ok, err := knows(ctx, db, to.String()); err != nil || ok {
		return ok, err
	}
	return to.Server != types.GroupServer && (c.isAllowed(to.String()) || approved), nil
}

// sendPiece delivers one piece of a message: text, a poll or an attachment. The
// core splits messages and keeps the progress; the message id is derived from
// the idempotency key and the piece so that WhatsApp drops a duplicate.
func (c *acct) sendPiece(ctx context.Context, p SendParams) (string, error) {
	to, err := chatJID(p.ChatID)
	if err != nil {
		return "", permanent(err)
	}
	cli, db := c.session()
	if cli == nil || !cli.Connected() {
		return "", errors.New("bridge: not connected")
	}
	ok, err := c.mayWrite(ctx, db, to, p.Approved)
	if err != nil {
		return "", err
	}
	if !ok {
		return "", permanent(errors.New("bridge: reply-only: this chat never wrote first"))
	}
	var out *waE2E.Message
	switch {
	case p.Poll != nil:
		builder, ok := cli.(interface {
			buildPoll(string, []string, int) *waE2E.Message
		})
		if !ok || to.Server == types.GroupServer || len(p.Poll.Options) < 2 {
			return "", permanent(errors.New("bridge: poll unavailable"))
		}
		out = builder.buildPoll(p.Poll.Question, p.Poll.Options, max(p.Poll.SelectableMax, 1))
	case p.Attachment != nil:
		if out, err = c.media(ctx, cli, *p.Attachment, p.Data); err != nil {
			return "", err
		}
	default:
		if p.Text == "" || len([]rune(p.Text)) > maxText*2 {
			return "", permanent(errors.New("bridge: empty or oversized text piece"))
		}
		out = &waE2E.Message{Conversation: proto.String(p.Text)}
	}
	var id types.MessageID
	if p.IdempotencyKey != "" {
		key := pieceKey(p.IdempotencyKey, p.Piece)
		id = wm.WebMessageIDPrefix + strings.ToUpper(hex.EncodeToString(key[:9]))
	} else {
		id = cli.GenerateMessageID()
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if d := c.gap - time.Since(c.lastSend); d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			return "", ctx.Err()
		}
	}
	c.lastSend = time.Now()
	// A sync copy can arrive before Send returns, even if its response is lost.
	c.trackSend(id, c.lastSend)
	if err := cli.Send(ctx, to, out, id); err != nil {
		return "", fmt.Errorf("bridge: send: %w", err)
	}
	return to.String() + "|" + string(id), nil
}

// media uploads an outbound file and builds its message. The core already
// confined the file to the outbound directory and checked content and token.
func (c *acct) media(ctx context.Context, cli client, att Attachment, data []byte) (*waE2E.Message, error) {
	if len(data) == 0 || len(data) > 50<<20 {
		return nil, permanent(errors.New("bridge: attachment is empty or too large"))
	}
	kind := wm.MediaDocument
	switch {
	case strings.HasPrefix(att.MIME, "image/"):
		kind = wm.MediaImage
	case att.MIME == "video/mp4":
		kind = wm.MediaVideo
	case strings.HasPrefix(att.MIME, "audio/"):
		kind = wm.MediaAudio
	}
	up, err := cli.Upload(ctx, data, kind)
	if err != nil {
		return nil, fmt.Errorf("bridge: upload: %w", err)
	}
	switch kind {
	case wm.MediaImage:
		img := &waE2E.ImageMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: proto.String(att.MIME)}
		if att.Caption != "" {
			img.Caption = proto.String(att.Caption)
		}
		return &waE2E.Message{ImageMessage: img}, nil
	case wm.MediaVideo:
		v := &waE2E.VideoMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: proto.String(att.MIME),
			Seconds: optional(att.Seconds), Width: optional(att.Width), Height: optional(att.Height)}
		if att.Caption != "" {
			v.Caption = proto.String(att.Caption)
		}
		return &waE2E.Message{VideoMessage: v}, nil
	case wm.MediaAudio:
		// A voice note is Opus in Ogg; WhatsApp shows it as a recording.
		mime, ptt := att.MIME, att.MIME == "audio/ogg"
		if ptt {
			mime = "audio/ogg; codecs=opus"
		}
		return &waE2E.Message{AudioMessage: &waE2E.AudioMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
			FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: proto.String(mime),
			Seconds: optional(att.Seconds), PTT: proto.Bool(ptt)}}, nil
	}
	doc := &waE2E.DocumentMessage{URL: &up.URL, DirectPath: &up.DirectPath, MediaKey: up.MediaKey,
		FileEncSHA256: up.FileEncSHA256, FileSHA256: up.FileSHA256, FileLength: &up.FileLength, Mimetype: proto.String(att.MIME),
		FileName: proto.String(att.Name)}
	if att.Caption != "" {
		doc.Caption = proto.String(att.Caption)
	}
	return &waE2E.Message{DocumentMessage: doc}, nil
}

// optional returns v, or nil when it is zero (unknown).
func optional(v uint32) *uint32 {
	if v == 0 {
		return nil
	}
	return &v
}

// chatJID accepts the id of one person or group; never a broadcast list, the
// status feed or a newsletter.
func chatJID(s string) (types.JID, error) {
	j, err := types.ParseJID(s)
	if err != nil || j.User == "" || !personal(j.Server) {
		return types.JID{}, errors.New("bridge: invalid chat id")
	}
	return j.ToNonAD(), nil
}

func personal(server string) bool {
	return server == types.DefaultUserServer || server == types.HiddenUserServer || server == types.GroupServer
}

// typing shows or clears the typing indicator of a chat that wrote first.
func (c *acct) typing(ctx context.Context, chatID string, active bool) error {
	to, err := chatJID(chatID)
	cli, db := c.session()
	if err != nil || cli == nil {
		return nil
	}
	if ok, err := knows(ctx, db, to.String()); err != nil || !ok {
		return err
	}
	if active {
		// WhatsApp shows the indicator of an account that is online.
		if err := cli.Presence(ctx, true); err != nil {
			slog.Debug("bridge: going online failed", "account", c.account, "error", err)
		}
	}
	c.offlineLater(cli)
	return cli.Typing(ctx, to, active)
}

// typingOnline outlives the pause between two typing calls of the engine.
const typingOnline = 15 * time.Second

// offlineLater takes the account offline once typing calls stop, also when the
// engine died: an account left online can silence notifications on the phone.
func (c *acct) offlineLater(cli client) {
	c.offlineMu.Lock()
	defer c.offlineMu.Unlock()
	if c.offlineTimer != nil {
		c.offlineTimer.Stop()
	}
	c.offlineTimer = time.AfterFunc(c.onlineFor, func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := cli.Presence(ctx, false); err != nil {
			slog.Debug("bridge: going offline failed", "account", c.account, "error", err)
		}
	})
}

// pieceKey identifies one piece of a message.
func pieceKey(idempotencyKey string, i int) [32]byte {
	return sha256Sum(fmt.Appendf(nil, "%s\x00%d", idempotencyKey, i))
}

func sha256Sum(b []byte) [32]byte { return sha256.Sum256(b) }
