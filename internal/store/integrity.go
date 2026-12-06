package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
)

// CheckIntegrity validates a snapshot image with the same extensions as the engine. It opens
// the image read-only and never runs migrations. The image is opened immutable, which makes
// SQLite ignore any -wal file, so a snapshot that has a non-empty -wal next to it is rejected
// instead of being checked incompletely.
func CheckIntegrity(ctx context.Context, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	if info, err := os.Lstat(abs + "-wal"); err == nil && info.Size() > 0 {
		return fmt.Errorf("store: snapshot %s has a non-empty -wal file; checkpoint it first", abs)
	} else if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("store: stat %s-wal: %w", abs, err)
	}
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: abs, RawQuery: "mode=ro&immutable=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("store: integrity_check: %w", err)
	}
	defer rows.Close()
	var checked bool
	var problems []string
	for rows.Next() {
		checked = true
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			problems = append(problems, result)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("store: SQLite snapshot failed integrity_check: %s", joinLimited(problems, 5))
	}
	if !checked {
		return errors.New("SQLite integrity_check returned no result")
	}
	return nil
}

func joinLimited(rows []string, n int) string {
	if len(rows) > n {
		rows = append(rows[:n:n], fmt.Sprintf("(%d more)", len(rows)-n))
	}
	return strings.Join(rows, "; ")
}

// CheckIntegrityDB runs PRAGMA integrity_check and PRAGMA foreign_key_check on an open database.
func CheckIntegrityDB(ctx context.Context, db *sql.DB) error {
	ic, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return fmt.Errorf("store: integrity_check: %w", err)
	}
	var problems []string
	var seen bool
	for ic.Next() {
		var result string
		if err := ic.Scan(&result); err != nil {
			ic.Close()
			return err
		}
		seen = true
		if result != "ok" {
			problems = append(problems, result)
		}
	}
	err = ic.Err()
	ic.Close()
	if err != nil {
		return err
	}
	if len(problems) > 0 {
		return fmt.Errorf("store: SQLite database failed integrity_check: %s", joinLimited(problems, 5))
	}
	if !seen {
		return errors.New("SQLite integrity_check returned no result")
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("store: foreign_key_check: %w", err)
	}
	defer rows.Close()
	if rows.Next() {
		var table string
		var rowid sql.NullInt64
		var parent string
		var fkid int
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			return fmt.Errorf("store: SQLite database has foreign key violations (unreadable row: %v)", err)
		}
		return fmt.Errorf("store: SQLite database has foreign key violations (table %s, parent %s)", table, parent)
	}
	return rows.Err()
}
