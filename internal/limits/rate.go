// Package limits provides tenant-scoped request admission and concurrency control.
package limits

import (
	"container/list"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type Rate struct {
	PerSecond float64
	Burst     int
}

type RateConfig struct {
	Principal, Chat, Profile, Tenant, Guest Rate
	BucketCap                               int
}

type bucket struct {
	tokens float64
	at     time.Time
}

func (b bucket) refill(rate Rate, now time.Time) bucket {
	if b.at.IsZero() {
		return bucket{tokens: float64(rate.Burst), at: now}
	}
	if now.After(b.at) {
		b.tokens = min(float64(rate.Burst), b.tokens+now.Sub(b.at).Seconds()*rate.PerSecond)
		b.at = now
	}
	return b
}

type bucketKey struct {
	profile core.ProfileID
	kind    string
	value   string
}

type entry struct {
	key bucketKey
	b   bucket
}

type TenantLimiter struct {
	mu       sync.Mutex
	tenant   core.TenantID
	cfg      RateConfig
	total    bucket
	guest    bucket
	profiles map[core.ProfileID]bucket
	buckets  map[bucketKey]*list.Element
	lru      list.List
}

// NewTenantLimiter allocates independent state for a configured tenant. Profiles
// are registered up front so caller-supplied IDs cannot expand their bucket map.
func NewTenantLimiter(tenant core.TenantID, profiles []core.ProfileID, cfg RateConfig) *TenantLimiter {
	if cfg.BucketCap < 2 {
		cfg.BucketCap = 4096
	}
	if cfg.Guest.Burst == 0 && cfg.Guest.PerSecond == 0 {
		cfg.Guest = Rate{Burst: cfg.Tenant.Burst * 3 / 4, PerSecond: cfg.Tenant.PerSecond * .75}
	}
	l := &TenantLimiter{tenant: tenant, cfg: cfg, profiles: make(map[core.ProfileID]bucket), buckets: make(map[bucketKey]*list.Element)}
	for _, id := range profiles {
		l.profiles[id] = bucket{}
	}
	return l
}

func (l *TenantLimiter) Allow(id core.Identity, chat string) bool {
	if !id.Valid() || id.Tenant != l.tenant || chat == "" {
		return false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	cfg := l.cfg
	profile, ok := l.profiles[id.Profile]
	if !ok {
		return false
	}
	guest := id.EffectiveTrust() < core.TrustStaff
	l.total = l.total.refill(cfg.Tenant, now)
	l.guest = l.guest.refill(cfg.Guest, now)
	profile = profile.refill(cfg.Profile, now)
	if l.total.tokens < 1 || profile.tokens < 1 || (guest && l.guest.tokens < 1) {
		return false
	}
	senderKey := bucketKey{id.Profile, "principal", string(id.Principal)}
	chatKey := bucketKey{id.Profile, "chat", chat}
	sender := l.lookup(senderKey).refill(cfg.Principal, now)
	room := l.lookup(chatKey).refill(cfg.Chat, now)
	if sender.tokens < 1 || room.tokens < 1 {
		return false
	}
	l.total.tokens--
	if guest {
		l.guest.tokens--
	}
	profile.tokens--
	l.profiles[id.Profile] = profile
	sender.tokens--
	room.tokens--
	// Touch both existing keys before inserting a new one. This preserves each
	// participating bucket even when the LRU is at capacity.
	l.touch(senderKey)
	l.touch(chatKey)
	l.put(senderKey, sender)
	l.put(chatKey, room)
	return true
}

func (l *TenantLimiter) lookup(key bucketKey) bucket {
	if e := l.buckets[key]; e != nil {
		return e.Value.(entry).b
	}
	return bucket{}
}

func (l *TenantLimiter) touch(key bucketKey) {
	if e := l.buckets[key]; e != nil {
		l.lru.MoveToFront(e)
	}
}

func (l *TenantLimiter) put(key bucketKey, b bucket) {
	if e := l.buckets[key]; e != nil {
		e.Value = entry{key, b}
		l.lru.MoveToFront(e)
		return
	}
	if len(l.buckets) == l.cfg.BucketCap {
		old := l.lru.Back()
		delete(l.buckets, old.Value.(entry).key)
		l.lru.Remove(old)
	}
	l.buckets[key] = l.lru.PushFront(entry{key, b})
}

func (l *TenantLimiter) BucketCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

// FullyRefilled reports when dropping the limiter cannot grant extra tokens.
func (l *TenantLimiter) FullyRefilled(now time.Time) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	full := func(b bucket, r Rate) bool { return b.refill(r, now).tokens >= float64(r.Burst) }
	if !full(l.total, l.cfg.Tenant) || !full(l.guest, l.cfg.Guest) {
		return false
	}
	for _, b := range l.profiles {
		if !full(b, l.cfg.Profile) {
			return false
		}
	}
	for e := l.lru.Front(); e != nil; e = e.Next() {
		bucket := e.Value.(entry)
		rate := l.cfg.Chat
		if bucket.key.kind == "principal" {
			rate = l.cfg.Principal
		}
		if !full(bucket.b, rate) {
			return false
		}
	}
	return true
}
