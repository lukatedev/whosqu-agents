package rag

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// SourceTakeover marks knowledge draft proposals extracted from human handoffs.
const SourceTakeover = "takeover"

const (
	defaultTakeoverCollection = "takeover"
	maxTakeoverTitleRunes     = 120
)

// TakeoverDraft is a single question/answer knowledge draft extracted from a
// released human handoff window.
type TakeoverDraft struct {
	Question       string
	Answer         string
	ConversationID core.ConversationID
	ProfileID      core.ProfileID
	HandoffStarted int64
}

type takeoverMeta struct {
	Source         string `json:"source"`
	ConversationID string `json:"conversation_id,omitempty"`
	HandoffStarted int64  `json:"handoff_started_at,omitempty"`
	Question       string `json:"question"`
	Answer         string `json:"answer"`
}

// CreateTakeoverDraft stores a redacted, untrusted knowledge draft in
// kb_documents with status='draft', provenance='untrusted' and source='takeover',
// plus a single chunk in kb_chunks.
//
// Drafts are NEVER published automatically: status is always StatusDraft so
// Search and Read exclude them until a studio user publishes them.
//
// Idempotency: if a document with the same (collection_id, sha256) already
// exists, CreateTakeoverDraft returns (existingID, false, nil) without altering
// the existing row's status or content.
func CreateTakeoverDraft(ctx context.Context, db *sql.DB, nowFn func() time.Time, draft TakeoverDraft, ordinal int) (string, bool, error) {
	if db == nil {
		return "", false, fmt.Errorf("%w: database is required", ErrInvalid)
	}
	q := strings.TrimSpace(draft.Question)
	a := strings.TrimSpace(draft.Answer)
	if q == "" || a == "" {
		return "", false, fmt.Errorf("%w: question and answer are required", ErrInvalid)
	}
	if nowFn == nil {
		nowFn = time.Now
	}
	if ordinal <= 0 {
		ordinal = 1
	}

	chunkText := "## " + q + "\n\n" + a
	sum := sha256.Sum256([]byte(chunkText))
	hashHex := hex.EncodeToString(sum[:])

	metaBytes, err := json.Marshal(takeoverMeta{
		Source:         SourceTakeover,
		ConversationID: string(draft.ConversationID),
		HandoffStarted: draft.HandoffStarted,
		Question:       q,
		Answer:         a,
	})
	if err != nil {
		return "", false, fmt.Errorf("rag: takeover meta: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", false, fmt.Errorf("rag: takeover draft: %w", err)
	}
	defer tx.Rollback()

	now := nowFn().UnixMilli()
	colID, err := resolveTakeoverCollection(ctx, tx, draft.ProfileID, now)
	if err != nil {
		return "", false, err
	}

	var existingID string
	err = tx.QueryRowContext(ctx, `SELECT id FROM kb_documents WHERE collection_id = ? AND sha256 = ?`, colID, hashHex).Scan(&existingID)
	if err == nil {
		return existingID, false, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", false, fmt.Errorf("rag: takeover draft lookup: %w", err)
	}

	docID := newID("doc")
	title := truncateTitle(q, maxTakeoverTitleRunes)
	path := fmt.Sprintf("takeover/%s/%d/%d.md", draft.ConversationID, draft.HandoffStarted, ordinal)

	if _, err := tx.ExecContext(ctx, `INSERT INTO kb_documents
		(id, collection_id, title, path, mime, sha256, status, provenance, meta_json, created_at, updated_at)
		VALUES (?, ?, ?, ?, 'text/markdown', ?, ?, ?, ?, ?, ?)`,
		docID, colID, title, path, hashHex, string(StatusDraft), core.TrustUntrusted.String(), string(metaBytes), now, now); err != nil {
		return "", false, fmt.Errorf("rag: takeover draft insert: %w", err)
	}

	chunkID := newID("chk")
	chunkMeta := `{"source":"takeover"}`
	if _, err := tx.ExecContext(ctx, `INSERT INTO kb_chunks (id, document_id, ordinal, text, meta_json, tokens)
		VALUES (?, ?, 0, ?, ?, ?)`,
		chunkID, docID, chunkText, chunkMeta, (len(chunkText)+2)/3); err != nil {
		return "", false, fmt.Errorf("rag: takeover chunk insert: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return "", false, fmt.Errorf("rag: takeover draft commit: %w", err)
	}
	return docID, true, nil
}

func resolveTakeoverCollection(ctx context.Context, tx *sql.Tx, profile core.ProfileID, now int64) (string, error) {
	var colID string
	if profile != "" {
		err := tx.QueryRowContext(ctx, `SELECT c.id FROM kb_collections c
			JOIN kb_acl a ON a.collection_id = c.id
			WHERE a.profile_id = ? ORDER BY c.name ASC LIMIT 1`, string(profile)).Scan(&colID)
		if err == nil {
			return colID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return "", fmt.Errorf("rag: takeover collection acl: %w", err)
		}
	}
	err := tx.QueryRowContext(ctx, `SELECT id FROM kb_collections ORDER BY name ASC LIMIT 1`).Scan(&colID)
	if err == nil {
		return colID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return "", fmt.Errorf("rag: takeover collection: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO kb_collections (id, name, description, embed_model, created_at)
		VALUES (?, ?, 'Draft proposals from human handoffs', '', ?)`,
		newID("col"), defaultTakeoverCollection, now); err != nil {
		return "", fmt.Errorf("rag: create takeover collection: %w", err)
	}
	if err := tx.QueryRowContext(ctx, `SELECT id FROM kb_collections WHERE name = ?`, defaultTakeoverCollection).Scan(&colID); err != nil {
		return "", fmt.Errorf("rag: lookup takeover collection: %w", err)
	}
	return colID, nil
}

func truncateTitle(s string, maxRunes int) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes-3]) + "..."
}
