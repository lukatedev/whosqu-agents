package main

// Erasure of a person from the session database. It builds with and without the
// adapter, since a home may hold a session either way.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	_ "modernc.org/sqlite" // the "sqlite" database driver
)

// accountName is the form of an account name; it becomes part of a file name.
var accountName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)

// sessionPath is the per-account session database: wa-session-<account>.db.
func sessionPath(dir, account string) string {
	return filepath.Join(dir, "wa-session-"+account+".db")
}

// forgettable are the columns of the session database that name a person. The
// signal sessions and identity keys are kept: they are the encryption state.
var forgettable = []struct{ table, column string }{
	{"whosqu_known_chats", "jid"},
	{"whatsmeow_contacts", "their_jid"},
	{"whatsmeow_chat_settings", "chat_jid"},
	{"whatsmeow_message_secrets", "chat_jid"},
	{"whatsmeow_message_secrets", "sender_jid"},
	{"whatsmeow_privacy_tokens", "their_jid"},
	{"whatsmeow_retry_buffer", "chat_jid"},
	// The map holds the user part of both addresses.
	{"whatsmeow_lid_map", "lid"},
	{"whatsmeow_lid_map", "pn"},
}

// forget deletes from the session database of an account what names
// any of the addresses (JIDs). Without a session database it does nothing.
func forget(ctx context.Context, dir, account string, jids []string) error {
	if !accountName.MatchString(account) {
		return permanent(errors.New("bridge: invalid account name"))
	}
	path := sessionPath(dir, account)
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) || len(jids) == 0 {
		return nil
	} else if err != nil {
		return fmt.Errorf("bridge: forget: %w", err)
	}
	dsn := (&url.URL{Scheme: "file", Path: path,
		RawQuery: "mode=rw&_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return fmt.Errorf("bridge: forget: %w", err)
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("bridge: forget: %w", err)
	}
	defer tx.Rollback()
	for _, f := range forgettable {
		var exists bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?)", f.table).Scan(&exists); err != nil {
			return fmt.Errorf("bridge: forget: %w", err)
		}
		if !exists {
			continue
		}
		for _, jid := range jids {
			value := jid
			if f.table == "whatsmeow_lid_map" {
				user, server, _ := strings.Cut(jid, "@")
				if (f.column == "lid") != (server == "lid") {
					continue
				}
				value = user
			}
			if _, err := tx.ExecContext(ctx, "DELETE FROM "+f.table+" WHERE "+f.column+" = ?", value); err != nil {
				return fmt.Errorf("bridge: forget %s: %w", f.table, err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("bridge: forget: %w", err)
	}
	return nil
}
