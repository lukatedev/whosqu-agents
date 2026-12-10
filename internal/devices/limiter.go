package devices

import (
	"sync"
	"time"
)

// AttemptLimiter is a sliding-window limiter for unauthenticated endpoints,
// with a limit per key and a global one. Memory is bounded: at most maxKeys
// keys, each holding at most perKey timestamps. When the key table is full,
// new keys share one overflow bucket instead of growing the map.
type AttemptLimiter struct {
	perKey, global, maxKeys int
	window                  time.Duration
	now                     func() time.Time

	mu    sync.Mutex
	keys  map[string][]time.Time
	total []time.Time
}

const overflowKey = "\x00overflow"

// NewAttemptLimiter allows perKey attempts per key and global attempts overall
// within window. A nil now means time.Now; maxKeys < 1 is treated as 1024.
func NewAttemptLimiter(perKey, global int, window time.Duration, maxKeys int, now func() time.Time) *AttemptLimiter {
	if now == nil {
		now = time.Now
	}
	if maxKeys < 1 {
		maxKeys = 1024
	}
	return &AttemptLimiter{perKey: perKey, global: global, maxKeys: maxKeys, window: window, now: now, keys: map[string][]time.Time{}}
}

func trim(ts []time.Time, cutoff time.Time) []time.Time {
	i := 0
	for i < len(ts) && !ts[i].After(cutoff) {
		i++
	}
	return ts[i:]
}

// Allow records an attempt and reports whether it is within both limits.
// Refused attempts are not recorded, so hammering does not extend the lockout.
func (l *AttemptLimiter) Allow(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	cutoff := now.Add(-l.window)
	l.total = trim(l.total, cutoff)
	if len(l.total) >= l.global {
		return false
	}
	if _, known := l.keys[key]; !known && len(l.keys) >= l.maxKeys {
		for k, ts := range l.keys { // free the slots of idle keys first
			if ts = trim(ts, cutoff); len(ts) == 0 {
				delete(l.keys, k)
			} else {
				l.keys[k] = ts
			}
		}
		if len(l.keys) >= l.maxKeys {
			key = overflowKey
		}
	}
	ts := trim(l.keys[key], cutoff)
	if len(ts) >= l.perKey {
		l.keys[key] = ts
		return false
	}
	l.keys[key] = append(ts, now)
	l.total = append(l.total, now)
	return true
}
