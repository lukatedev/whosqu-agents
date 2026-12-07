package limits

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestLimiterCanBeDiscardedOnlyAfterRefill(t *testing.T) {
	profile := core.Profile{TenantID: "shop", ID: "public", Kind: core.ProfilePublic}
	id, err := core.NewIdentity(profile.TenantID, profile, "contact", core.TrustUntrusted, core.OriginDirect, "", "")
	if err != nil {
		t.Fatal(err)
	}
	rate := Rate{PerSecond: 0.5, Burst: 4}
	limiter := NewTenantLimiter(id.Tenant, []core.ProfileID{id.Profile}, RateConfig{
		Principal: rate, Chat: rate, Tenant: rate, Profile: rate, Guest: rate,
	})
	if !limiter.FullyRefilled(time.Now()) || !limiter.Allow(id, "chat") {
		t.Fatal("fresh limiter must have tokens")
	}
	if limiter.FullyRefilled(time.Now()) {
		t.Fatal("discarding a live bucket would restore a consumed token")
	}
	if !limiter.FullyRefilled(time.Now().Add(3 * time.Second)) {
		t.Fatal("tokens should be fully restored after refill")
	}
}

func TestLimits_NoisyTenantCannotStallOrStarveOtherTenants(t *testing.T) {
	// Security test #26: independent LRU shards and a capped, bounded fair queue.
	makeID := func(tenant core.TenantID) core.Identity {
		t.Helper()
		p := core.Profile{TenantID: tenant, ID: "public", Kind: core.ProfilePublic}
		id, err := core.NewIdentity(tenant, p, "fixture", core.TrustCustomer, core.OriginDirect, "fixture", "fixture")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	a, b := makeID("noisy"), makeID("quiet")
	const cap = 128
	rate := Rate{PerSecond: 100000, Burst: 20000}
	cfg := RateConfig{Principal: rate, Chat: rate, Profile: rate, Tenant: rate, BucketCap: cap}
	la := NewTenantLimiter(a.Tenant, []core.ProfileID{a.Profile}, cfg)
	lb := NewTenantLimiter(b.Tenant, []core.ProfileID{b.Profile}, cfg)
	fair := NewFair(4, 32, 8)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	measure := func() time.Duration {
		t.Helper()
		durations := make([]time.Duration, 300)
		for i := range durations {
			start := time.Now()
			if !lb.Allow(b, "quiet-chat") {
				t.Fatal("quiet tenant rate was exhausted")
			}
			release, err := fair.Acquire(ctx, b)
			if err != nil {
				t.Fatal(err)
			}
			durations[i] = time.Since(start)
			release()
		}
		slices.Sort(durations)
		return durations[len(durations)*99/100]
	}
	baseline := measure()

	first, err := fair.Acquire(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	defer first()
	second, err := fair.Acquire(ctx, a)
	if err != nil {
		t.Fatal(err)
	}
	defer second()
	waitContext, stopWaiters := context.WithCancel(ctx)
	defer stopWaiters()
	var flood sync.WaitGroup
	for worker := range 8 {
		flood.Go(func() {
			for i := range 1250 {
				id := a
				id.Principal = core.PrincipalID(fmt.Sprintf("sender-%d-%d", worker, i))
				if !la.Allow(id, string(id.Principal)) {
					t.Error("fixture sender unexpectedly rate limited")
				}
			}
		})
	}
	for range 8 {
		flood.Go(func() {
			release, err := fair.Acquire(waitContext, a)
			if release != nil {
				release()
				t.Error("noisy tenant acquired a third slot")
			} else if !errors.Is(err, context.Canceled) {
				t.Errorf("noisy waiter: %v", err)
			}
		})
	}
	for {
		fair.mu.Lock()
		queued := fair.waiting
		fair.mu.Unlock()
		if queued == 8 {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal("noisy tenant did not fill its waiter queue")
		case <-time.After(time.Millisecond):
		}
	}
	if _, err := fair.Acquire(ctx, a); !errors.Is(err, ErrBusy) {
		t.Fatalf("queue should reject excess waiters: %v", err)
	}
	during := measure()
	stopWaiters()
	flood.Wait()
	if count := la.BucketCount(); count != cap {
		t.Fatalf("noisy tenant has %d buckets, want bounded LRU of %d", count, cap)
	}
	if count := lb.BucketCount(); count != 2 {
		t.Fatalf("quiet tenant buckets changed after the flood: %d", count)
	}
	// A small noise floor keeps this relative p99 comparison stable under
	// scheduler preemption and the race detector.
	if during > 10*baseline+5*time.Millisecond {
		t.Fatalf("quiet tenant p99 regressed under flood: baseline %s, during %s", baseline, during)
	}
}
