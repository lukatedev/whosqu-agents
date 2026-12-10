// Helpers shared by the platform adapters.

package channels

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// MaxAttachment caps all inbound attachments at 15 MiB to bound the data
// downloaded and processed from external senders. Outbound sends use
// WhatsApp's per-kind limits and our MaxOutboundAttachment ceiling instead.
const MaxAttachment = 15 << 20

// secretsOption is the reserved options key that maps a purpose to a secret reference.
const secretsOption = "secrets"

// commonOptions are accepted by every adapter; they are read outside the adapter.
var commonOptions = []string{"transcription_model", secretsOption}

// StringOptions flattens the channel options to strings. Only scalar values are
// accepted (strings, booleans and numbers); the reserved "secrets" map is
// skipped, see SecretRefs.
func StringOptions(c ext.ChannelConfig) (map[string]string, error) {
	out := make(map[string]string, len(c.Options))
	for k, v := range c.Options {
		switch t := v.(type) {
		case nil:
			out[k] = ""
		case string:
			out[k] = t
		case bool, int, int64, uint64, float64:
			out[k] = fmt.Sprint(t)
		default:
			if k == secretsOption {
				continue
			}
			return nil, fmt.Errorf("channels: %s: option %q must be a scalar", c.Name, k)
		}
	}
	return out, nil
}

// SecretRefs returns the purpose to secret-reference map of options.secrets.
// References are resolved only through the tenant vault (ext.TenantSecretResolver).
func SecretRefs(c ext.ChannelConfig) (map[string]string, error) {
	raw, ok := c.Options[secretsOption]
	if !ok || raw == nil {
		return map[string]string{}, nil
	}
	out := map[string]string{}
	switch m := raw.(type) {
	case map[string]string:
		for k, v := range m {
			out[k] = v
		}
	case map[string]any:
		for k, v := range m {
			s, ok := v.(string)
			if !ok {
				return nil, fmt.Errorf("channels: %s: secret reference %q must be a string", c.Name, k)
			}
			out[k] = s
		}
	default:
		return nil, fmt.Errorf("channels: %s: options.secrets must be a map", c.Name)
	}
	return out, nil
}

// CheckOptions rejects option keys that neither the adapter nor the engine
// knows, so that a typo does not silently keep a default.
func CheckOptions(c ext.ChannelConfig, known ...string) error {
	for k := range c.Options {
		if !slices.Contains(known, k) && !slices.Contains(commonOptions, k) {
			return fmt.Errorf("channels: %s: unknown option %q", c.Name, k)
		}
	}
	return nil
}

// GroupAll reads the "group_trigger" option. By default ("mention") a group
// message is delivered only when it mentions the bot or replies to it; "all"
// delivers every message of a routed group.
func GroupAll(c ext.ChannelConfig) (bool, error) {
	switch c.Options["group_trigger"] {
	case nil, "", "mention":
		return false, nil
	case "all":
		return true, nil
	}
	return false, fmt.Errorf("channels: %s: group_trigger must be mention or all", c.Name)
}

// CheckEndpoint accepts an empty value (the public endpoint), a TLS URL, or a
// plain URL on a loopback address, so that a token never crosses a network in
// the clear.
func CheckEndpoint(raw string) error {
	if raw == "" {
		return nil
	}
	u, err := url.Parse(raw)
	if err == nil && u.Host != "" && u.User == nil {
		switch u.Scheme {
		case "https", "wss":
			return nil
		case "http", "ws":
			if ip := net.ParseIP(u.Hostname()); u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()) {
				return nil
			}
		}
	}
	return errors.New("channels: endpoint must use TLS, or be on a loopback address")
}

// HTTPClient returns a client that follows no redirect: a redirect could carry
// a credential or a download to another host.
func HTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

// Backoff grows the delay between attempts from Min to Max.
type Backoff struct {
	Min, Max time.Duration // 1 s and 1 min when zero
	next     time.Duration
}

// Wait sleeps for at least floor and the current delay. It reports false when
// ctx ended.
func (b *Backoff) Wait(ctx context.Context, floor time.Duration) bool {
	lo, hi := b.Min, b.Max
	if lo <= 0 {
		lo = time.Second
	}
	if hi <= 0 {
		hi = time.Minute
	}
	b.next = min(max(2*b.next, lo), hi)
	return Sleep(ctx, max(b.next, floor))
}

// Reset starts again from Min.
func (b *Backoff) Reset() { b.next = 0 }

// Sleep waits for d and reports false when ctx ended first.
func Sleep(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// Deliver hands msg to handle until it is accepted, so that an adapter never
// acknowledges a message the engine did not store.
func Deliver(ctx context.Context, handle Handler, msg core.InboundMessage, b Backoff) error {
	for {
		if err := handle(ctx, msg); err == nil {
			return nil
		}
		if !b.Wait(ctx, 0) {
			return ctx.Err()
		}
	}
}

// Pulse calls f now and then every interval until ctx ends.
func Pulse(ctx context.Context, interval time.Duration, f func(context.Context)) {
	for ctx.Err() == nil {
		f(ctx)
		Sleep(ctx, interval)
	}
}

// Split cuts text into pieces of at most limit UTF-16 code units, preferably at
// a paragraph, line or word boundary. Blank pieces are left out.
func Split(text string, limit int) []string {
	limit = max(limit, 2)
	var out []string
	add := func(s string) {
		if s = strings.Trim(s, "\n "); s != "" {
			out = append(out, s)
		}
	}
	for text != "" {
		end, units := 0, 0
		for end < len(text) {
			r, size := utf8.DecodeRuneInString(text[end:])
			n := 1
			if r > 0xFFFF {
				n = 2
			}
			if units+n > limit {
				break
			}
			units, end = units+n, end+size
		}
		if end < len(text) {
			for _, sep := range []string{"\n\n", "\n", " "} {
				// A boundary in the first half would waste most of the piece.
				if i := strings.LastIndex(text[:end], sep); i > end/2 {
					end = i + len(sep)
					break
				}
			}
		}
		add(text[:end])
		text = text[end:]
	}
	return out
}

// PieceKey identifies one piece of a message for platforms that deduplicate
// sends by a client supplied id.
func PieceKey(idempotencyKey string, i int) [sha256.Size]byte {
	return sha256.Sum256(fmt.Appendf(nil, "%s\x00%d", idempotencyKey, i))
}

// Status implements ext.Reporter for adapters that embed Health.
func (s *Health) Status(context.Context) ext.ChannelStatus {
	st := s.State()
	return ext.ChannelStatus{Connected: st == "connected", Detail: st}
}

// Health holds the connection state of an adapter. The zero value reports
// "stopped".
type Health struct{ v atomic.Value }

// Set changes the state.
func (s *Health) Set(v string) { s.v.Store(v) }

// State returns the state word.
func (s *Health) State() string {
	if v, ok := s.v.Load().(string); ok {
		return v
	}
	return "stopped"
}

// ErrAttachments means an adapter was asked to send files, which none does yet.
var ErrAttachments = fmt.Errorf("%w: outbound attachments are not supported", ErrPermanent)

type outboxIDKey struct{}

// WithOutboxID tells channels which durable outbox row a Send belongs to, so that
// per-piece progress survives a restart (ext.OutboxProgress).
func WithOutboxID(ctx context.Context, id int64) context.Context {
	return context.WithValue(ctx, outboxIDKey{}, id)
}

// OutboxID returns the outbox row id set by WithOutboxID.
func OutboxID(ctx context.Context) (int64, bool) {
	id, ok := ctx.Value(outboxIDKey{}).(int64)
	return id, ok
}

// maxMemResume bounds the in-memory fallback of Resumer.
const maxMemResume = 256

// Resumer remembers how far a split message got, so that a retry does not repeat
// the pieces already delivered. With ext.OutboxProgress and an outbox id in the
// context the state is durable (outbox_progress); otherwise it falls back to a
// small bounded in-memory map that evicts the oldest entry only.
type Resumer struct {
	Tenant   core.TenantID
	Progress ext.OutboxProgress
	// Log receives the warnings of the Resumer; nil uses the default logger.
	Log *slog.Logger

	// markDelay is the pause before the first retry of Progress.Mark (tests shorten it).
	markDelay time.Duration

	warnOnce sync.Once
	mu       sync.Mutex
	mem      map[string]memProgress
	order    []string
}

type memProgress struct {
	pieces int
	id     string
}

// Send calls send for every piece not delivered yet and returns the platform id
// of the first one. Permanent failures and failures before any progress leave no
// state behind.
func (r *Resumer) Send(ctx context.Context, key string, n int, send func(i int) (string, error)) (string, error) {
	if n <= 0 {
		return "", errors.Join(ErrPermanent, errors.New("channels: empty message"))
	}
	if outboxID, ok := OutboxID(ctx); ok && r.Progress != nil {
		return r.durable(ctx, outboxID, n, send)
	}
	if n > 1 {
		// Progress is lost on restart and after maxMemResume keys: a retry can repeat pieces.
		r.warnOnce.Do(func() {
			log := r.Log
			if log == nil {
				log = slog.Default()
			}
			log.Warn("channels: multi-piece send without durable progress; a retry after a restart may repeat pieces",
				"tenant", r.Tenant, "pieces", n, "progress_wired", r.Progress != nil)
		})
	}
	return r.memory(key, n, send)
}

func (r *Resumer) durable(ctx context.Context, outboxID int64, n int, send func(i int) (string, error)) (string, error) {
	var first string
	for i := 0; i < n; i++ {
		pid, done, err := r.Progress.Done(ctx, r.Tenant, outboxID, i)
		if err != nil {
			return "", fmt.Errorf("channels: read send progress: %w", err)
		}
		if !done {
			if pid, err = send(i); err != nil {
				return "", err
			}
			if err := r.mark(ctx, outboxID, i, pid); err != nil {
				// The piece is out but unrecorded: a retry would send it again, so the
				// outcome is unknown and the message is not retried.
				log := r.Log
				if log == nil {
					log = slog.Default()
				}
				log.Error("channels: piece sent but its progress could not be recorded; not retried to avoid a duplicate",
					"tenant", r.Tenant, "outbox_id", outboxID, "piece", i, "error", err)
				return "", errors.Join(ErrPermanent, fmt.Errorf("channels: record send progress (outcome unknown): %w", err))
			}
		}
		if i == 0 {
			first = pid
		}
	}
	return first, nil
}

// mark records a delivered piece, retrying briefly and past a cancelled ctx: the
// send already happened, so recording it must not depend on the caller's deadline.
func (r *Resumer) mark(ctx context.Context, outboxID int64, i int, pid string) error {
	ctx = context.WithoutCancel(ctx)
	delay := r.markDelay
	if delay <= 0 {
		delay = 100 * time.Millisecond
	}
	var err error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			time.Sleep(delay)
			delay *= 2
		}
		if err = r.Progress.Mark(ctx, r.Tenant, outboxID, i, pid); err == nil {
			return nil
		}
	}
	return err
}

func (r *Resumer) memory(key string, n int, send func(i int) (string, error)) (string, error) {
	r.mu.Lock()
	p := r.mem[key]
	r.mu.Unlock()
	for i := p.pieces; i < n; i++ {
		id, err := send(i)
		if err != nil {
			r.mu.Lock()
			switch {
			case errors.Is(err, ErrPermanent) || p.pieces == 0:
				r.forget(key)
			default:
				r.store(key, p)
			}
			r.mu.Unlock()
			return "", err
		}
		if i == 0 {
			p.id = id
		}
		p.pieces = i + 1
	}
	r.mu.Lock()
	r.forget(key)
	r.mu.Unlock()
	return p.id, nil
}

// store and forget need r.mu.
func (r *Resumer) store(key string, p memProgress) {
	if r.mem == nil {
		r.mem = map[string]memProgress{}
	}
	if _, ok := r.mem[key]; !ok {
		if len(r.mem) >= maxMemResume {
			delete(r.mem, r.order[0])
			r.order = r.order[1:]
		}
		r.order = append(r.order, key)
	}
	r.mem[key] = p
}

func (r *Resumer) forget(key string) {
	if _, ok := r.mem[key]; !ok {
		return
	}
	delete(r.mem, key)
	if i := slices.Index(r.order, key); i >= 0 {
		r.order = slices.Delete(r.order, i, i+1)
	}
}
