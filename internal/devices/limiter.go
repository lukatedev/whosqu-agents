package devices

import (
	"container/list"
	"net/netip"
	"sync"
	"time"
)

// AttemptLimiter is a sliding-window limiter for unauthenticated endpoints,
// with a limit per key and an optional global one. Memory is bounded: at most
// maxKeys keys, each holding at most perKey timestamps. When the key table is
// full the least recently used key is evicted, so a flood of new sources only
// ever churns its own entries and never shares a bucket with a legitimate one.
type AttemptLimiter struct {
	perKey, global, maxKeys int
	window                  time.Duration
	now                     func() time.Time

	mu    sync.Mutex
	keys  map[string]*list.Element // value: *bucket; front = most recently used
	lru   *list.List
	total []time.Time
}

type bucket struct {
	key  string
	ts   []time.Time
	last time.Time // last use, accepted or refused: LRU order follows it
}

// NewAttemptLimiter allows perKey attempts per key and global attempts overall
// within window; global <= 0 disables the global cap. A nil now means
// time.Now; maxKeys < 1 is treated as 1024.
func NewAttemptLimiter(perKey, global int, window time.Duration, maxKeys int, now func() time.Time) *AttemptLimiter {
	if now == nil {
		now = time.Now
	}
	if maxKeys < 1 {
		maxKeys = 1024
	}
	return &AttemptLimiter{perKey: perKey, global: global, maxKeys: maxKeys, window: window, now: now,
		keys: map[string]*list.Element{}, lru: list.New()}
}

func trim(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	return ts[i:]
}

// SourceKey is the limiter key of a remote address: IPv4 as is, IPv6 by its
// /64, because a single host usually controls a whole /64 and would otherwise
// mint unlimited keys. Unparseable input is returned unchanged.
func SourceKey(ip string) string {
	a, err := netip.ParseAddr(ip)
	if err != nil {
		return ip
	}
	a = a.Unmap()
	if a.Is6() {
		p, err := a.Prefix(64)
		if err != nil {
			return ip
		}
		return p.String()
	}
	return a.String()
}

// Allow records an attempt and reports whether it is within both limits.
// Refused attempts are not recorded, so hammering does not extend the lockout.
func (l *AttemptLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	if l.global > 0 {
		l.total = trim(l.total, cutoff)
		if len(l.total) >= l.global {
			return false
		}
	}
	el, known := l.keys[key]
	if !known {
		// The back is the least recently used: reclaim idle keys in O(1) each.
		for old := l.lru.Back(); old != nil && now.Sub(old.Value.(*bucket).last) > l.window; old = l.lru.Back() {
			delete(l.keys, old.Value.(*bucket).key)
			l.lru.Remove(old)
		}
		if len(l.keys) >= l.maxKeys {
			old := l.lru.Back()
			delete(l.keys, old.Value.(*bucket).key)
			l.lru.Remove(old)
		}
		el = l.lru.PushFront(&bucket{key: key})
		l.keys[key] = el
	} else {
		l.lru.MoveToFront(el)
	}
	b := el.Value.(*bucket)
	b.last = now
	b.ts = trim(b.ts, cutoff)
	if len(b.ts) >= l.perKey {
		return false
	}
	b.ts = append(b.ts, now)
	if l.global > 0 {
		l.total = append(l.total, now)
	}
	return true
}
