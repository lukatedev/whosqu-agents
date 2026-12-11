package devices

import (
	"strconv"
	"testing"
	"testing/synctest"
	"time"
)

func TestAttemptLimiter_PerKeyWindowSlides(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAttemptLimiter(3, 100, time.Minute, 10, nil)
		for range 3 {
			if !l.Allow("a") {
				t.Fatal("under the limit was refused")
			}
		}
		if l.Allow("a") {
			t.Fatal("4th attempt allowed")
		}
		if !l.Allow("b") {
			t.Fatal("limit leaked across keys")
		}
		time.Sleep(time.Minute - time.Second)
		if l.Allow("a") {
			t.Fatal("refused attempts must not slide the window forward early")
		}
		time.Sleep(time.Second)
		if !l.Allow("a") {
			t.Fatal("window did not reopen")
		}
	})
}

func TestAttemptLimiter_GlobalLimitAcrossKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAttemptLimiter(5, 4, time.Minute, 100, nil)
		for i := range 4 {
			if !l.Allow("k" + strconv.Itoa(i)) {
				t.Fatal("refused under global limit")
			}
		}
		if l.Allow("fresh") {
			t.Fatal("global limit not enforced")
		}
		time.Sleep(time.Minute)
		if !l.Allow("fresh") {
			t.Fatal("global window did not reopen")
		}
	})
}

func TestAttemptLimiter_MemoryBoundedByMaxKeys(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAttemptLimiter(2, 100000, time.Hour, 8, nil)
		for i := range 1000 {
			l.Allow("spray" + strconv.Itoa(i))
		}
		if len(l.keys) > 8 {
			t.Fatalf("key table grew to %d", len(l.keys))
		}
		// Once every spray key idles out, slots are reclaimed.
		time.Sleep(2 * time.Hour)
		if !l.Allow("late") || len(l.keys) > 2 {
			t.Fatalf("idle keys not reclaimed: %d", len(l.keys))
		}
	})
}

func TestAttemptLimiter_FullTableEvictsOldestInsteadOfSharingABucket(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAttemptLimiter(1, 0, time.Hour, 4, nil)
		for i := range 4 {
			l.Allow("k" + strconv.Itoa(i))
		}
		// A new key gets its own bucket even though the table is full.
		if !l.Allow("new1") || !l.Allow("new2") {
			t.Fatal("new keys must not share one overflow bucket")
		}
		if len(l.keys) != 4 || l.lru.Len() != 4 {
			t.Fatalf("table size %d/%d, want 4", len(l.keys), l.lru.Len())
		}
		if !l.Allow("k0") {
			t.Fatal("oldest key should have been evicted and start fresh")
		}
	})
}

func TestAttemptLimiter_ZeroGlobalMeansNoGlobalCap(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := NewAttemptLimiter(1, 0, time.Minute, 100, nil)
		for i := range 50 {
			if !l.Allow("k" + strconv.Itoa(i)) {
				t.Fatalf("key %d refused without a global cap", i)
			}
		}
		if len(l.total) != 0 {
			t.Fatal("global list grew while disabled")
		}
	})
}

func TestSourceKey_IPv6By64IPv4AsIs(t *testing.T) {
	cases := map[string]string{
		"192.0.2.1":               "192.0.2.1",
		"2001:db8:1:2:aaaa::1":    "2001:db8:1:2::/64",
		"2001:db8:1:2:bbbb:c:d:e": "2001:db8:1:2::/64",
		"2001:db8:1:3::1":         "2001:db8:1:3::/64",
		"::ffff:192.0.2.9":        "192.0.2.9",
		"not-an-ip":               "not-an-ip",
	}
	for in, want := range cases {
		if got := SourceKey(in); got != want {
			t.Errorf("SourceKey(%q) = %q, want %q", in, got, want)
		}
	}
}
