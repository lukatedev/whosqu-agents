package engine

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

// ErrLocked means another engine process holds the home directory lock.
var ErrLocked = errors.New("engine: home is locked by another process")

// Lock takes an exclusive non-blocking advisory lock on <home>/.lock so two
// engine processes never serve the same home directory concurrently.
func Lock(home config.Home) (func(), error) {
	if home == "" {
		return nil, errors.New("engine: home is required")
	}
	if err := os.MkdirAll(string(home), 0o700); err != nil {
		return nil, fmt.Errorf("engine: lock dir: %w", err)
	}
	path := filepath.Join(string(home), ".lock")
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("engine: lock open: %w", err)
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, ErrLocked
		}
		return nil, fmt.Errorf("engine: lock: %w", err)
	}
	return func() {
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		_ = f.Close()
	}, nil
}
