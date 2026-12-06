package engine

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// Retain deletes expired conversation data and received files older than cutoff.
// Turns still open, queued work, and semantic/episodic memory are kept.
func Retain(ctx context.Context, db *sql.DB, dir string, cutoff time.Time) error {
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("engine: retention: %w", err)
	}
	defer tx.Rollback()
	cut := cutoff.UnixMilli()
	for _, q := range []string{
		`DELETE FROM messages WHERE created_at < ? AND IFNULL(turn_id, '') NOT IN
			(SELECT id FROM turns WHERE state IN ('running', 'waiting_approval'))`,
		"DELETE FROM turns WHERE started_at < ? AND state IN ('done', 'failed')",
		"DELETE FROM compactions WHERE created_at < ?",
		"DELETE FROM inbox WHERE received_at < ? AND state IN ('done', 'dead')",
		"DELETE FROM outbox WHERE created_at < ? AND state IN ('sent', 'dead')",
	} {
		if _, err := tx.ExecContext(ctx, q, cut); err != nil {
			return fmt.Errorf("engine: retention: %w", err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("engine: retention: %w", err)
	}
	if dir == "" {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return fmt.Errorf("engine: retention: %w", err)
	}
	defer root.Close()
	err = fs.WalkDir(root.FS(), "files/in", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if !info.ModTime().Before(cutoff) {
			return nil
		}
		if err := root.Remove(filepath.FromSlash(path)); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("engine: retention: %w", err)
	}
	return nil
}
