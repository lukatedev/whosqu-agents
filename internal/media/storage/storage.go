// Package storage provides confined file access for tenant media and skills.
package storage

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// LockTimeout bounds the wait for the media write lock.
const (
	LockTimeout = 30 * time.Second
	lockPoll    = 20 * time.Millisecond
)

// ErrLockTimeout means the media write lock stayed busy.
var ErrLockTimeout = errors.New("storage: the media write lock is busy")

// Home is implemented by config.Home.
type Home interface {
	TenantSubRoot(core.TenantID, string) (*os.Root, error)
}

// Quota is implemented by the plan enforcer.
type Quota interface {
	CheckFiles(id core.Identity, existingBytes, actualBytes int64) error
}

// QuotaError distinguishes a plan refusal from a filesystem error.
type QuotaError struct{ Err error }

func (e *QuotaError) Error() string { return e.Err.Error() }
func (e *QuotaError) Unwrap() error { return e.Err }

// OpenDir opens a real descendant directory, optionally creating it.
func OpenDir(tenant *os.Root, rel string, create bool) (*os.Root, error) {
	if !filepath.IsLocal(rel) || rel == "." {
		return nil, fmt.Errorf("media storage: invalid directory %q", rel)
	}
	parent := tenant
	for _, name := range strings.Split(filepath.ToSlash(rel), "/") {
		if name == ".." || name == "." || name == "" {
			if parent != tenant {
				_ = parent.Close()
			}
			return nil, fmt.Errorf("media storage: invalid directory %q", rel)
		}
		child, err := openDir(parent, name, create)
		if parent != tenant {
			_ = parent.Close()
		}
		if err != nil {
			return nil, err
		}
		parent = child
	}
	return parent, nil
}

func openDir(parent *os.Root, name string, create bool) (*os.Root, error) {
	if create {
		if err := parent.Mkdir(name, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return nil, err
		}
	}
	info, err := parent.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("media storage: %s is not a real directory", name)
	}
	root, err := parent.OpenRoot(name)
	if err != nil {
		return nil, err
	}
	actual, err := root.Stat(".")
	if err != nil || !os.SameFile(info, actual) {
		_ = root.Close()
		return nil, fmt.Errorf("media storage: directory changed during open: %s", name)
	}
	return root, nil
}

// OpenRegular opens a regular file without following a final symlink or waiting
// on a special file.
func OpenRegular(root *os.Root, name string, flag int) (*os.File, error) {
	f, err := root.OpenFile(name, flag|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, fmt.Errorf("media storage: %s is not a regular file", name)
	}
	return f, nil
}

// WriteAtomic replaces a file with complete, owner-only contents.
func WriteAtomic(root *os.Root, name string, data []byte) error {
	tmp := ".write-" + rand.Text()
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return err
	}
	defer root.Remove(tmp)
	_, err = f.Write(data)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	return root.Rename(tmp, name)
}

// LockWrites serializes tenant media quota checks, their writes and catalog
// index updates. Closing the returned file releases the lock.
// It gives up with ErrLockTimeout when ctx ends first (or after LockTimeout when
// ctx has no earlier deadline), so a stalled writer cannot block everyone.
func LockWrites(ctx context.Context, tenant *os.Root) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, LockTimeout)
	defer cancel()
	f, err := OpenRegular(tenant, ".media-lock", os.O_RDWR|os.O_CREATE)
	if err != nil {
		return nil, err
	}
	for {
		err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return f, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) && !errors.Is(err, syscall.EINTR) {
			_ = f.Close()
			return nil, err
		}
		select {
		case <-ctx.Done():
			_ = f.Close()
			return nil, fmt.Errorf("%w: %w", ErrLockTimeout, ctx.Err())
		case <-time.After(lockPoll):
		}
	}
}

// CheckQuota counts existing tenant media before reserving the observed size
// of a new file. The caller holds LockWrites through the following write.
func CheckQuota(tenant *os.Root, quota Quota, id core.Identity, actual int64) error {
	if quota == nil {
		return nil
	}
	var used int64
	for _, dir := range []string{"files", "media", "inbox"} {
		err := fs.WalkDir(tenant.FS(), dir, func(path string, entry fs.DirEntry, err error) error {
			if path == dir && errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || !entry.Type().IsRegular() {
				return err
			}
			info, err := entry.Info()
			if err != nil {
				return err
			}
			used += info.Size()
			return nil
		})
		if err != nil {
			return err
		}
	}
	if err := quota.CheckFiles(id, used, actual); err != nil {
		return &QuotaError{Err: err}
	}
	return nil
}
