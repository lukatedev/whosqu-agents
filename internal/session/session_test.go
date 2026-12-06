package session_test

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestActors_CapEvictsIdleAndRejectsWhenAllBusy(t *testing.T) {
	actors := session.NewActorsWithCap(4, 2, time.Minute)
	defer func() { <-actors.Close() }()

	// Submit two quick jobs on distinct keys so both become idle actors at cap=2.
	doneA := make(chan struct{})
	doneB := make(chan struct{})
	if !actors.Submit("chat-a", func() { close(doneA) }) {
		t.Fatal("submit chat-a failed")
	}
	<-doneA
	// Small pause so chat-b has a strictly newer lastUsed timestamp.
	time.Sleep(5 * time.Millisecond)
	if !actors.Submit("chat-b", func() { close(doneB) }) {
		t.Fatal("submit chat-b failed")
	}
	<-doneB

	// Wait briefly until both actors clear their running flag.
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		if actors.Active() == 2 {
			// Try submitting chat-c which should evict the LRU idle actor (chat-a).
			doneC := make(chan struct{})
			if actors.Submit("chat-c", func() { close(doneC) }) {
				<-doneC
				if got := actors.Active(); got > 2 {
					t.Fatalf("active actors = %d, exceeded cap 2", got)
				}
				break
			}
		}
		time.Sleep(5 * time.Millisecond)
	}

	// Now occupy both slots with blocking jobs and verify a 3rd key is rejected (cap enforced).
	started1 := make(chan struct{})
	started2 := make(chan struct{})
	release := make(chan struct{})
	if !actors.Submit("busy-1", func() { close(started1); <-release }) {
		// Evict idle actors first if needed.
		t.Fatal("submit busy-1 failed")
	}
	<-started1
	if !actors.Submit("busy-2", func() { close(started2); <-release }) {
		t.Fatal("submit busy-2 failed")
	}
	<-started2

	if actors.Submit("busy-3", func() {}) {
		close(release)
		t.Fatal("expected Submit to reject 3rd actor when all 2 slots are busy")
	}
	if got := actors.Active(); got != 2 {
		close(release)
		t.Fatalf("active actors = %d, want 2", got)
	}
	close(release)
}

func TestActors_SerialPerKeyAndIdleExit(t *testing.T) {
	actors := session.NewActorsWithCap(16, 8, 30*time.Millisecond)
	defer func() { <-actors.Close() }()

	var mu sync.Mutex
	var order []int
	var running atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 10; i++ {
		n := i
		wg.Add(1)
		ok := actors.Submit("same-chat", func() {
			defer wg.Done()
			if running.Add(1) != 1 {
				t.Errorf("concurrent execution on same key")
			}
			time.Sleep(2 * time.Millisecond)
			mu.Lock()
			order = append(order, n)
			mu.Unlock()
			running.Add(-1)
		})
		if !ok {
			t.Fatalf("submit %d rejected", i)
		}
	}
	wg.Wait()
	if len(order) != 10 {
		t.Fatalf("ran %d jobs, want 10", len(order))
	}
	for i, v := range order {
		if v != i {
			t.Fatalf("out-of-order execution: got %v", order)
		}
	}

	// Wait for idle exit.
	deadline := time.Now().Add(time.Second)
	for actors.Active() > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := actors.Active(); got != 0 {
		t.Fatalf("idle actor did not exit, active=%d", got)
	}
}

func TestStore_ConversationBindsDirectPrincipalAndTurns(t *testing.T) {
	ctx := context.Background()
	db, err := store.Open(ctx, filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })

	s := session.NewStore(db)
	conv, err := s.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow",
		Account: "acct1",
		ChatID:  "chat-1",
	}, "customer", "principal-a")
	if err != nil {
		t.Fatalf("Conversation: %v", err)
	}

	var storedPrincipal string
	if err := db.QueryRowContext(ctx, "SELECT principal_id FROM conversations WHERE id = ?", string(conv)).Scan(&storedPrincipal); err != nil {
		t.Fatal(err)
	}
	if storedPrincipal != "principal-a" {
		t.Fatalf("conversations.principal_id = %q, want principal-a", storedPrincipal)
	}

	// Same inbox_id yields the exact same Turn (idempotent crash recovery).
	t1, err := s.Open(ctx, conv, "inbox-1")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t2, err := s.Open(ctx, conv, "inbox-1")
	if err != nil {
		t.Fatalf("Open repeat: %v", err)
	}
	if t1.ID != t2.ID {
		t.Fatalf("Open not idempotent: %q != %q", t1.ID, t2.ID)
	}
	if err := s.SetState(ctx, t1.ID, session.WaitingApproval, "hitl"); err != nil {
		t.Fatalf("SetState: %v", err)
	}
	waiting, err := s.Waiting(ctx)
	if err != nil || len(waiting) != 1 || waiting[0].ID != t1.ID {
		t.Fatalf("Waiting = (%+v, %v), want [%s]", waiting, err, t1.ID)
	}
}
