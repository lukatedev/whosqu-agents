package storage

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"
)

// Review sfh #9: a stalled writer must not block the others forever.
func TestLockWrites_TimesOutWhileAnotherWriterHoldsTheLock(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	held, err := LockWrites(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if f, err := LockWrites(ctx, root); !errors.Is(err, ErrLockTimeout) || f != nil {
		t.Fatalf("a busy lock did not time out: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the wait was not bounded by the context: %v", elapsed)
	}
	_ = held.Close()
	next, err := LockWrites(t.Context(), root)
	if err != nil {
		t.Fatalf("the lock was not released: %v", err)
	}
	_ = next.Close()
}

func TestLockWrites_ReleasedWaiterAcquiresTheLock(t *testing.T) {
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	held, err := LockWrites(t.Context(), root)
	if err != nil {
		t.Fatal(err)
	}
	got := make(chan error, 1)
	go func() {
		f, err := LockWrites(t.Context(), root)
		if err == nil {
			_ = f.Close()
		}
		got <- err
	}()
	time.Sleep(100 * time.Millisecond)
	_ = held.Close()
	select {
	case err := <-got:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiter never acquired the lock")
	}
}
