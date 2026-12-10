package admin

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	pairMaxSessions = 8
	pairTTL         = 3 * time.Minute
	pairKeepDone    = 10 * time.Minute
)

// Pairing session states.
const (
	pairPending = "pending"
	pairPaired  = "paired"
	pairFailed  = "failed"
	pairExpired = "expired"
)

// pairingSource is the optional engine capability that yields a Pairer.
type pairingSource interface {
	ChannelPairer(ctx context.Context, tenant core.TenantID, account string) (ext.Pairer, error)
}

type pairKey struct {
	tenant  core.TenantID
	account string
}

type pairSession struct {
	state     string
	qr        string
	expiresAt time.Time
	endedAt   time.Time
}

type pairView struct {
	State     string `json:"state"`
	QR        string `json:"qr"`
	ExpiresAt string `json:"expires_at"`
}

// pairings holds in-memory QR pairing sessions. The QR string is only ever
// returned to the caller: never logged and never audited.
type pairings struct {
	mu       sync.Mutex
	sessions map[pairKey]*pairSession
	max      int
	ttl      time.Duration
	// event reports lifecycle transitions ("start", "paired", "failed",
	// "expired") for auditing; it never receives QR content.
	event func(tenant core.TenantID, account, actor, what string)
}

func newPairings(max int, ttl time.Duration, event func(core.TenantID, string, string, string)) *pairings {
	return &pairings{sessions: map[pairKey]*pairSession{}, max: max, ttl: ttl, event: event}
}

func (s *pairSession) view() pairView {
	return pairView{State: s.state, QR: s.qr, ExpiresAt: s.expiresAt.UTC().Format(time.RFC3339)}
}

// reapLocked drops finished sessions kept long enough for polling.
func (m *pairings) reapLocked(now time.Time) {
	for k, s := range m.sessions {
		if s.state != pairPending && now.Sub(s.endedAt) > pairKeepDone {
			delete(m.sessions, k)
		}
	}
}

func (m *pairings) get(tenant core.TenantID, account string) (pairView, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reapLocked(time.Now())
	s := m.sessions[pairKey{tenant, account}]
	if s == nil {
		return pairView{}, false
	}
	return s.view(), true
}

// running reports the live session without starting anything.
func (m *pairings) running(tenant core.TenantID, account string) (pairView, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if s := m.sessions[pairKey{tenant, account}]; s != nil && s.state == pairPending {
		return s.view(), true
	}
	return pairView{}, false
}

// start launches a session unless one is already pending for the key.
func (m *pairings) start(tenant core.TenantID, account, actor string, p ext.Pairer) (pairView, error) {
	k := pairKey{tenant, account}
	m.mu.Lock()
	now := time.Now()
	m.reapLocked(now)
	if s := m.sessions[k]; s != nil && s.state == pairPending {
		v := s.view()
		m.mu.Unlock()
		return v, nil
	}
	pending := 0
	for _, s := range m.sessions {
		if s.state == pairPending {
			pending++
		}
	}
	if pending >= m.max {
		m.mu.Unlock()
		return pairView{}, errStatus(http.StatusTooManyRequests, "too many pairing sessions; retry later")
	}
	sess := &pairSession{state: pairPending, expiresAt: now.Add(m.ttl)}
	m.sessions[k] = sess
	ctx, cancel := context.WithDeadline(context.Background(), sess.expiresAt)
	v := sess.view()
	m.mu.Unlock()

	m.event(tenant, account, actor, "start")
	go func() {
		defer cancel()
		err := p.Pair(ctx, func(code string) {
			m.mu.Lock()
			if sess.state == pairPending {
				sess.qr = code
			}
			m.mu.Unlock()
		})
		state := pairPaired
		switch {
		case err == nil:
		case errors.Is(ctx.Err(), context.DeadlineExceeded):
			state = pairExpired
		default:
			state = pairFailed
		}
		m.mu.Lock()
		sess.state, sess.qr, sess.endedAt = state, "", time.Now()
		m.mu.Unlock()
		m.event(tenant, account, actor, state)
	}()
	return v, nil
}

func (s *Server) auditPairing(tenant core.TenantID, account, actor, what string) {
	if s.opts.Engine == nil || s.opts.Engine.Store() == nil {
		return
	}
	ctx := context.Background()
	db, rel, err := s.opts.Engine.Store().Tenant(ctx, tenant)
	if err != nil {
		s.opts.Log.Error("pairing audit unavailable", "tenant", string(tenant), "error", s.opts.Redact(err.Error()))
		return
	}
	defer rel()
	al, err := audit.New(db, tenant, s.opts.Redact)
	if err != nil {
		return
	}
	dec := core.Allow
	if what == pairFailed || what == pairExpired {
		dec = core.Deny
	}
	if err := al.Record(ctx, audit.Event{
		Identity: core.Identity{Tenant: tenant},
		Stage:    "wa_pairing",
		Decision: dec,
		Reason:   what + " wa-bridge/" + account + " by " + actor,
	}); err != nil {
		s.opts.Log.Error("pairing audit failed", "tenant", string(tenant), "error", s.opts.Redact(err.Error()))
	}
}

func (s *Server) handleStartPairing(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	acct := r.PathValue("account")
	if v, ok := s.pairs.running(tid, acct); ok {
		return v, nil
	}
	src, ok := s.opts.Engine.(pairingSource)
	if !ok {
		return nil, core.ErrNotFound
	}
	p, err := src.ChannelPairer(r.Context(), tid, acct)
	if err != nil {
		return nil, err
	}
	return s.pairs.start(tid, acct, principalFrom(r).TokenID, p)
}

func (s *Server) handleGetPairing(r *http.Request) (any, error) {
	v, ok := s.pairs.get(core.TenantID(r.PathValue("agent")), r.PathValue("account"))
	if !ok {
		return nil, core.ErrNotFound
	}
	return v, nil
}
