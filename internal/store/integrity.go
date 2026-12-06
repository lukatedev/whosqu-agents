package store

import (
	"context"
	"database/sql"
	"errors"
	"net/url"
	"path/filepath"
)

// CheckIntegrity validates a snapshot image with the same extensions as the
// engine. It opens the image read-only and never runs migrations.
func CheckIntegrity(ctx context.Context, path string) error {
	abs, err := filepath.Abs(path)
	if err != nil {
		return err
	}
	dsn := (&url.URL{Scheme: "file", OmitHost: true, Path: abs, RawQuery: "mode=ro&immutable=1"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return err
	}
	defer db.Close()
	rows, err := db.QueryContext(ctx, "PRAGMA integrity_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	var checked bool
	for rows.Next() {
		checked = true
		var result string
		if err := rows.Scan(&result); err != nil {
			return err
		}
		if result != "ok" {
			return errors.New("SQLite snapshot failed integrity_check")
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if !checked {
		return errors.New("SQLite integrity_check returned no result")
	}
	return nil
}

// CheckIntegrityDB runs PRAGMA integrity_check and PRAGMA foreign_key_check on an open database.
func CheckIntegrityDB(ctx context.Context, db *sql.DB) error {
	var result string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&result); err != nil {
		return err
	}
	if result != "ok" {
		return errors.New("SQLite database failed integrity_check")
	}
	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return err
	}
	defer rows.Close()
	if rows.Next() {
		return errors.New("SQLite database has foreign key violations")
	}
	return rows.Err()
}
