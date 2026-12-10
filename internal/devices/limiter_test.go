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
		if len(l.keys) > 9 { // maxKeys plus the shared overflow bucket
			t.Fatalf("key table grew to %d", len(l.keys))
		}
		// Once every spray key idles out, slots are reclaimed.
		time.Sleep(2 * time.Hour)
		if !l.Allow("late") || len(l.keys) > 2 {
			t.Fatalf("idle keys not reclaimed: %d", len(l.keys))
		}
	})
}
