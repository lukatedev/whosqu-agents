package budget

import (
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	turnSpendTTL = 2 * time.Hour
	turnSpendMax = 4096
)

type turnKey struct {
	tenant core.TenantID
	turn   core.TurnID
}

type turnEntry struct {
	micro int64
	seen  time.Time
}

// TurnSpend accumulates the settled model spend of each turn in memory so policy quotas can
// read it while the turn is still running. It is safe for concurrent use. Entries are dropped
// by Forget when a turn ends, after a TTL, or oldest-first beyond a hard cap, so the map stays
// bounded. A turn with no recorded settlement is unknown (Get returns ok=false).
type TurnSpend struct {
	Now func() time.Time // defaults to time.Now

	mu sync.Mutex
	m  map[turnKey]turnEntry
}

// NewTurnSpend returns an empty accumulator.
func NewTurnSpend() *TurnSpend { return &TurnSpend{m: make(map[turnKey]turnEntry)} }

func (s *TurnSpend) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}

// Add records micro-USD settled for turn. A zero amount still marks the turn as known.
// Empty tenant or turn and negative amounts are ignored.
func (s *TurnSpend) Add(tenant core.TenantID, turn core.TurnID, micro int64) {
	if s == nil || tenant == "" || turn == "" || micro < 0 {
		return
	}
	now := s.now()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.m == nil {
		s.m = make(map[turnKey]turnEntry)
	}
	s.evictLocked(now)
	k := turnKey{tenant, turn}
	e := s.m[k]
	if e.micro > 1<<62-micro {
		e.micro = 1<<62 - 1 // saturate instead of overflowing
	} else {
		e.micro += micro
	}
	e.seen = now
	s.m[k] = e
}

// Get returns the spend settled so far for turn; ok is false for an unknown turn.
func (s *TurnSpend) Get(tenant core.TenantID, turn core.TurnID) (micro int64, ok bool) {
	if s == nil {
		return 0, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[turnKey{tenant, turn}]
	if !ok || s.now().Sub(e.seen) > turnSpendTTL {
		return 0, false
	}
	return e.micro, true
}

// Forget drops a finished turn.
func (s *TurnSpend) Forget(tenant core.TenantID, turn core.TurnID) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.m, turnKey{tenant, turn})
	s.mu.Unlock()
}

func (s *TurnSpend) evictLocked(now time.Time) {
	if len(s.m) < turnSpendMax/2 {
		return
	}
	for k, e := range s.m {
		if now.Sub(e.seen) > turnSpendTTL {
			delete(s.m, k)
		}
	}
	for len(s.m) >= turnSpendMax {
		var oldest turnKey
		var at time.Time
		first := true
		for k, e := range s.m {
			if first || e.seen.Before(at) {
				oldest, at, first = k, e.seen, false
			}
		}
		delete(s.m, oldest)
	}
}
