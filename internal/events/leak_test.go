package events_test

import (
	"bytes"
	"runtime"
	"runtime/pprof"
	"testing"
	"time"
)

// goroutineLeaks runs the runtime's goroutineleak detector and returns how many
// goroutines are blocked forever on unreachable synchronisation.
func goroutineLeaks() (int, string) {
	runtime.GC()
	p := pprof.Lookup("goroutineleak")
	if p == nil {
		return 0, "goroutineleak profile unavailable"
	}
	var b bytes.Buffer
	_ = p.WriteTo(&b, 1)
	return p.Count(), b.String()
}

// requireNoLeaks fails if more goroutines are leaked than at baseline (the
// negative control below leaks one on purpose and cannot release it).
func requireNoLeaks(t *testing.T, baseline int) {
	t.Helper()
	if pprof.Lookup("goroutineleak") == nil {
		t.Fatal("goroutineleak profile is not available in this toolchain")
	}
	var n int
	var dump string
	for range 20 {
		if n, dump = goroutineLeaks(); n <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutine leaks = %d (baseline %d)\n%s", n, baseline, dump)
}

// TestLeakHelper_DetectsALeak is the negative control: the helper must see a
// goroutine parked forever on a channel nobody references.
func TestLeakHelper_DetectsALeak(t *testing.T) {
	base, _ := goroutineLeaks()
	func() {
		ch := make(chan struct{})
		go func() { <-ch }()
	}()
	var n int
	for range 50 {
		if n, _ = goroutineLeaks(); n > base {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("leak helper did not detect a leaked goroutine")
}
