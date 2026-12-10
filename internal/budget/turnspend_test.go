package budget

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestTurnSpend_AccumulatesIsolatesAndExpires(t *testing.T) {
	now := time.Unix(1000, 0)
	s := NewTurnSpend()
	s.Now = func() time.Time { return now }
	if _, ok := s.Get("a", "t1"); ok {
		t.Fatal("unknown turn reported known")
	}
	s.Add("a", "t1", 5)
	s.Add("a", "t1", 7)
	s.Add("b", "t1", 100)
	s.Add("a", "", 1)
	s.Add("a", "t2", -1)
	if got, ok := s.Get("a", "t1"); !ok || got != 12 {
		t.Fatalf("a/t1 = %d %v", got, ok)
	}
	if got, _ := s.Get("b", "t1"); got != 100 {
		t.Fatalf("tenants must not share spend: %d", got)
	}
	if _, ok := s.Get("a", "t2"); ok {
		t.Fatal("negative add must be ignored")
	}
	now = now.Add(turnSpendTTL + time.Second)
	if _, ok := s.Get("a", "t1"); ok {
		t.Fatal("expired entry still known")
	}
}

func TestTurnSpend_BoundedAndRace(t *testing.T) {
	s := NewTurnSpend()
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < turnSpendMax; i++ {
				s.Add("a", core.TurnID(fmt.Sprintf("t%d-%d", g, i)), 1)
			}
		}()
	}
	wg.Wait()
	s.mu.Lock()
	n := len(s.m)
	s.mu.Unlock()
	if n > turnSpendMax {
		t.Fatalf("map grew to %d, cap %d", n, turnSpendMax)
	}
}
