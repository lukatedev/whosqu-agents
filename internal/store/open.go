// Package store opens hardened SQLite databases, applies the embedded migrations and keeps a
// refcounted LRU of per-tenant handles. Database files are only ever opened with O_NOFOLLOW,
// verified to be regular files and restricted to mode 0600 (including -wal and -shm).
package store

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"

	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

// Errors returned by Open.
var (
	// ErrDowngrade means the database is newer than this binary understands.
	ErrDowngrade = errors.New("store: database version is newer than this binary")
	// ErrNotRegular means a database path is a symlink or another non-regular file.
	ErrNotRegular = errors.New("store: database path is not a regular file")
)

// Open opens (creating if needed) a database and migrates it to the latest embedded version.
// The parent directory must exist.
func Open(ctx context.Context, path string, kind migrations.Kind) (*sql.DB, error) {
	files, err := migrations.Files(kind)
	if err != nil {
		return nil, fmt.Errorf("store: %w", err)
	}
	return openFiles(ctx, path, files)
}

func openFiles(ctx context.Context, path string, files []migrations.File) (*sql.DB, error) {
	if err := preparePrivateFile(path); err != nil {
		return nil, err
	}
	q := url.Values{
		"_pragma": {"busy_timeout(5000)", "journal_mode(WAL)", "foreign_keys(1)", "synchronous(NORMAL)"},
		"_txlock": {"immediate"},
	}
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: path, RawQuery: q.Encode()}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	if err := migrate(ctx, db, path, files); err != nil {
		db.Close()
		return nil, fmt.Errorf("store: migrate %s: %w", path, err)
	}
	for _, suffix := range []string{"-wal", "-shm"} {
		if err := restrictSidecar(path + suffix); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

// preparePrivateFile creates path with mode 0600 or verifies that an existing path is a
// regular file (never a symlink), then forces mode 0600. It runs before sql.Open so SQLite
// never touches a file we have not vetted; the -wal and -shm files inherit this mode.
func preparePrivateFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		if errors.Is(err, syscall.ELOOP) {
			return fmt.Errorf("%w: %s", ErrNotRegular, path)
		}
		return fmt.Errorf("store: open file: %w", err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("store: stat: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("store: chmod: %w", err)
	}
	return nil
}

// restrictSidecar makes sure a -wal or -shm file is a regular file with mode 0600.
func restrictSidecar(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("store: stat %s: %w", path, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%w: %s", ErrNotRegular, path)
	}
	if info.Mode().Perm() != 0o600 {
		if err := os.Chmod(path, 0o600); err != nil {
			return fmt.Errorf("store: chmod %s: %w", path, err)
		}
	}
	return nil
}

// migrate applies files in order. File N (1-based) brings PRAGMA user_version to N. A
// database older than the latest version is backed up before it is changed; a newer
// database is refused.
func migrate(ctx context.Context, db *sql.DB, path string, files []migrations.File) error {
	var current int
	if err := db.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current > len(files) {
		return fmt.Errorf("%w (%d > %d)", ErrDowngrade, current, len(files))
	}
	if current > 0 && current < len(files) {
		if err := backup(ctx, db, path, current); err != nil {
			return fmt.Errorf("backup: %w", err)
		}
	}
	for _, f := range files[current:] {
		if err := apply(ctx, db, f); err != nil {
			return fmt.Errorf("%s: %w", f.Name, err)
		}
	}
	return nil
}

// backup writes a private copy of the database to <path>.v<N>.<timestamp>.bak. The copy is
// built in a uniquely named 0600 temp file and renamed atomically, so a failed attempt never
// blocks a retry and no world-readable intermediate exists.
func backup(ctx context.Context, db *sql.DB, path string, version int) error {
	var nonce [6]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf("%s.v%d.%s.tmp", path, version, hex.EncodeToString(nonce[:]))
	f, err := os.OpenFile(tmp, os.O_RDWR|os.O_CREATE|os.O_EXCL|syscall.O_NOFOLLOW, 0o600)
	if err != nil {
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	committed := false
	defer func() {
		if !committed {
			os.Remove(tmp)
		}
	}()
	// VACUUM INTO accepts an existing empty file, which keeps the 0600 mode set above.
	if _, err := db.ExecContext(ctx, "VACUUM INTO ?", tmp); err != nil {
		return err
	}
	if err := os.Chmod(tmp, 0o600); err != nil {
		return err
	}
	if err := fsyncFile(tmp); err != nil {
		return err
	}
	final := fmt.Sprintf("%s.v%d.%s-%s.bak", path, version, time.Now().UTC().Format("20060102T150405.000000000"), hex.EncodeToString(nonce[:3]))
	if err := os.Rename(tmp, final); err != nil {
		return err
	}
	committed = true
	pruneBackups(path, maxBackups)
	return nil
}

// maxBackups is the number of pre-migration backups kept per database.
const maxBackups = 5

// pruneBackups keeps the newest keep "<path>.v*.bak" files and removes the rest. Failures are
// logged, never fatal: the migration that triggered the backup must not fail because of old files.
func pruneBackups(path string, keep int) {
	matches, err := filepath.Glob(path + ".v*.bak")
	if err != nil {
		slog.Warn("store: list backups", "path", path, "err", err)
		return
	}
	type bk struct {
		name string
		mod  time.Time
	}
	var all []bk
	for _, m := range matches {
		info, err := os.Lstat(m)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		all = append(all, bk{m, info.ModTime()})
	}
	if len(all) <= keep {
		return
	}
	sort.Slice(all, func(i, j int) bool {
		if !all[i].mod.Equal(all[j].mod) {
			return all[i].mod.After(all[j].mod)
		}
		return all[i].name > all[j].name
	})
	for _, b := range all[keep:] {
		if err := os.Remove(b.name); err != nil {
			slog.Warn("store: remove old backup", "backup", b.name, "err", err)
		}
	}
}

func fsyncFile(path string) error {
	f, err := os.OpenFile(path, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}

func apply(ctx context.Context, db *sql.DB, f migrations.File) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	// Another process may have migrated while we waited for the write lock.
	var current int
	if err := tx.QueryRowContext(ctx, "PRAGMA user_version").Scan(&current); err != nil {
		return err
	}
	if current >= f.Version {
		return nil
	}
	if _, err := tx.ExecContext(ctx, f.SQL); err != nil {
		return err
	}
	// PRAGMA does not accept bound parameters; Version is an integer.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", f.Version)); err != nil {
		return err
	}
	return tx.Commit()
}
