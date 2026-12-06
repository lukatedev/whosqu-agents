package rag

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"

	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	defaultLines = 300
	maxLines     = 1000
)

// ChatPage is the next unimported part of a chat export.
type ChatPage struct {
	File         string
	SHA256       string
	NextLine     int // pass to MarkChat once the page was used
	ImportedLine int // lines marked before this page
	TotalLines   int
	Messages     []brainclient.ChatMessage
}

// chat resolves a file of inbox/chats/<profile>/. Each profile only reaches its
// own directory, and public profiles and strangers none.
func (s *DB) chat(id core.Identity, name string) (data []byte, sum, cursor string, err error) {
	p, err := s.check(id)
	if err != nil {
		return nil, "", "", err
	}
	if p.Kind == core.ProfilePublic || id.EffectiveTrust() < core.TrustOwner {
		return nil, "", "", fmt.Errorf("%w: chat import", ErrForbidden)
	}
	if filepath.Base(name) != name || !filepath.IsLocal(name) {
		return nil, "", "", fmt.Errorf("%w: give a file name without directories", ErrInvalid)
	}
	data, sum, err = file(s.cfg.Dir, filepath.Join("inbox", "chats", string(id.Profile), name))
	return data, sum, string(id.Profile) + "/" + name, err
}

// imported returns the lines already marked for this exact content. A changed
// file starts again.
func (s *DB) imported(ctx context.Context, source, sum string) (int, error) {
	var old string
	var line int
	err := s.cfg.DB.QueryRowContext(ctx, "SELECT sha256, next_line FROM import_cursors WHERE source = ?", source).Scan(&old, &line)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && old != sum) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("rag: cursor: %w", err)
	}
	return line - 1, nil // next_line is the first line not imported, from 1
}

func (s *DB) page(ctx context.Context, id core.Identity, data []byte, name string, cur brainclient.Cursor, lines int) (brainclient.ChatImportResponse, error) {
	res, err := s.cfg.Brain.ChatImport(ctx, brainclient.ChatImportRequest{
		Call: brainclient.Call{Identity: id}, Path: name, Data: data, Cursor: &cur, MaxLines: lines,
	})
	if err != nil {
		return res, fmt.Errorf("rag: chat import: %w", err)
	}
	if res.SHA256 != cur.SHA256 || res.Cursor.SHA256 != cur.SHA256 || res.Cursor.Line < cur.Line || res.Cursor.Line > res.TotalLines {
		return res, ErrInvalid
	}
	return res, nil
}

// ReadChat returns the next page of an export. The messages are untrusted data.
// It does not move the cursor.
func (s *DB) ReadChat(ctx context.Context, id core.Identity, name string, lines int) (ChatPage, error) {
	data, sum, source, err := s.chat(id, name)
	if err != nil {
		return ChatPage{}, err
	}
	if lines <= 0 {
		lines = defaultLines
	}
	done, err := s.imported(ctx, source, sum)
	if err != nil {
		return ChatPage{}, err
	}
	res, err := s.page(ctx, id, data, name, brainclient.Cursor{SHA256: sum, Line: done}, min(lines, maxLines))
	if err != nil {
		return ChatPage{}, err
	}
	return ChatPage{File: name, SHA256: res.SHA256, NextLine: res.Cursor.Line, ImportedLine: done,
		TotalLines: res.TotalLines, Messages: res.Messages}, nil
}

// MarkChat records that the lines up to line were imported from the content with
// this hash. The cursor never moves back.
func (s *DB) MarkChat(ctx context.Context, id core.Identity, name, sha string, line int) error {
	data, sum, source, err := s.chat(id, name)
	if err != nil {
		return err
	}
	if sha != sum {
		return fmt.Errorf("%w: the file changed; read it again", ErrInvalid)
	}
	res, err := s.page(ctx, id, data, name, brainclient.Cursor{SHA256: sum}, 1)
	if err != nil {
		return err
	}
	if line < 0 || line > res.TotalLines {
		return fmt.Errorf("%w: line out of range", ErrInvalid)
	}
	_, err = s.cfg.DB.ExecContext(ctx, `INSERT INTO import_cursors (source, sha256, next_line, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (source) DO UPDATE SET
			next_line = CASE WHEN sha256 = excluded.sha256 THEN MAX(next_line, excluded.next_line) ELSE excluded.next_line END,
			sha256 = excluded.sha256, updated_at = excluded.updated_at`, source, sum, line+1, s.cfg.Now().UnixMilli())
	if err != nil {
		return fmt.Errorf("rag: cursor: %w", err)
	}
	return nil
}
