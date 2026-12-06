package session_test

import (
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/session"
)

// Regression (go review #2): an accepted job is in flight from Submit onward, so
// an actor whose job has left the mailbox but not yet started is never evicted
// (which would run two jobs for one key concurrently).
func TestActors_NeverEvictsActorWithAcceptedJob(t *testing.T) {
	for i := 0; i < 300; i++ {
		actors := session.NewActorsWithCap(4, 1, time.Minute)
		release := make(chan struct{})
		if !actors.Submit("a", func() { <-release }) {
			t.Fatal("first submit rejected")
		}
		// No wait for the job to start: the old running flag was set only after
		// the actor received from the mailbox, leaving a window for eviction.
		if actors.Submit("b", func() {}) {
			close(release)
			<-actors.Close()
			t.Fatalf("iteration %d: actor with an accepted job was evicted", i)
		}
		close(release)
		<-actors.Close()
	}
}

func TestActors_JobPanicIsContained(t *testing.T) {
	actors := session.NewActors(4, time.Minute)
	defer func() { <-actors.Close() }()
	done := make(chan struct{})
	actors.Submit("k", func() { panic("boom") })
	if !actors.Submit("k", func() { close(done) }) {
		t.Fatal("submit after panic rejected")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("actor did not survive a panicking job")
	}
}
