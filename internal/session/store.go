package session

import (
	"context"
	"crypto/rand"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// State of a turn, as stored in the turns table.
type State string

// Turn states.
const (
	Running         State = "running"
	WaitingApproval State = "waiting_approval"
	Done            State = "done"
	Failed          State = "failed"
)

// ErrNotFound means there is no such turn.
var ErrNotFound = errors.New("session: unknown turn")

// Turn is one persisted turn.
type Turn struct {
	ID           core.TurnID
	Conversation core.ConversationID
	InboxID      string // empty for turns without an inbound message
	State        State
}

// Store manages the conversations and turns of one tenant.
type Store struct {
	db  *sql.DB
	now func() time.Time
}

// NewStore returns the store of the tenant that owns db.
func NewStore(db *sql.DB) *Store { return &Store{db: db, now: time.Now} }

// Conversation returns the conversation of a chat under a profile, creating it
// on first use, and records activity. For direct chats (msg.GroupID == ""),
// principal is stored in conversations.principal_id for SQL history isolation.
// A chat that moves to another profile gets another conversation so history
// never crosses profiles.
func (s *Store) Conversation(ctx context.Context, msg core.InboundMessage, profile core.ProfileID, principal core.PrincipalID) (core.ConversationID, error) {
	if msg.Channel == "" || msg.Account == "" || msg.ChatID == "" || profile == "" {
		return "", errors.New("session: channel, account, chat id, and profile are required")
	}
	directPrincipal := ""
	if msg.GroupID == "" {
		directPrincipal = string(principal)
	}
	now := s.now().UnixMilli()
	var id string
	err := s.db.QueryRowContext(ctx, `INSERT INTO conversations
		(id, channel, account, chat_id, group_id, profile_id, principal_id, created_at, last_activity_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT (channel, account, chat_id, profile_id) DO UPDATE SET
			group_id = excluded.group_id,
			principal_id = CASE WHEN conversations.principal_id = '' THEN excluded.principal_id ELSE conversations.principal_id END,
			last_activity_at = excluded.last_activity_at
		RETURNING id`,
		rand.Text(), msg.Channel, msg.Account, msg.ChatID, msg.GroupID, string(profile), directPrincipal, now, now).Scan(&id)
	if err != nil {
		return "", fmt.Errorf("session: conversation: %w", err)
	}
	return core.ConversationID(id), nil
}

// Open returns the turn of an inbox item, creating it in state running. The same
// item always yields the same turn, which makes crash recovery idempotent.
func (s *Store) Open(ctx context.Context, conv core.ConversationID, inboxID string) (Turn, error) {
	if conv == "" || inboxID == "" {
		return Turn{}, errors.New("session: conversation and inbox id are required")
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, inbox_id, state, started_at)
		VALUES (?, ?, ?, 'running', ?) ON CONFLICT (inbox_id) DO NOTHING`,
		rand.Text(), string(conv), inboxID, s.now().UnixMilli()); err != nil {
		return Turn{}, fmt.Errorf("session: open turn: %w", err)
	}
	turns, err := s.turns(ctx, "inbox_id = ?", inboxID)
	if err != nil {
		return Turn{}, err
	}
	if len(turns) != 1 {
		return Turn{}, ErrNotFound
	}
	return turns[0], nil
}

// OpenScheduled creates a new running turn not tied to an inbox item (e.g. a job turn).
func (s *Store) OpenScheduled(ctx context.Context, conv core.ConversationID) (Turn, error) {
	if conv == "" {
		return Turn{}, errors.New("session: conversation is required")
	}
	id := core.TurnID(rand.Text())
	if _, err := s.db.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, inbox_id, state, started_at)
		VALUES (?, ?, NULL, 'running', ?)`,
		string(id), string(conv), s.now().UnixMilli()); err != nil {
		return Turn{}, fmt.Errorf("session: open scheduled turn: %w", err)
	}
	return Turn{ID: id, Conversation: conv, State: Running}, nil
}

// Get returns a turn by id.
func (s *Store) Get(ctx context.Context, id core.TurnID) (Turn, error) {
	turns, err := s.turns(ctx, "id = ?", string(id))
	if err != nil {
		return Turn{}, err
	}
	if len(turns) != 1 {
		return Turn{}, ErrNotFound
	}
	return turns[0], nil
}

// SetState transitions a turn; Done and Failed also set finished_at. note must
// not contain raw payloads.
func (s *Store) SetState(ctx context.Context, id core.TurnID, state State, note string) error {
	var finished any
	if state == Done || state == Failed {
		finished = s.now().UnixMilli()
	}
	res, err := s.db.ExecContext(ctx, "UPDATE turns SET state = ?, error = NULLIF(?, ''), finished_at = ? WHERE id = ?",
		string(state), note, finished, string(id))
	if err != nil {
		return fmt.Errorf("session: set state: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return errors.Join(ErrNotFound, err)
	}
	return nil
}

// Waiting returns the turns suspended on an approval, oldest first.
func (s *Store) Waiting(ctx context.Context) ([]Turn, error) {
	return s.turns(ctx, "state = ?", string(WaitingApproval))
}

func (s *Store) turns(ctx context.Context, where string, args ...any) ([]Turn, error) {
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, conversation_id, COALESCE(inbox_id, ''), state FROM turns WHERE "+where+" ORDER BY started_at, rowid", args...)
	if err != nil {
		return nil, fmt.Errorf("session: turns: %w", err)
	}
	defer rows.Close()
	var out []Turn
	for rows.Next() {
		var t Turn
		if err := rows.Scan(&t.ID, &t.Conversation, &t.InboxID, &t.State); err != nil {
			return nil, fmt.Errorf("session: turns: %w", err)
		}
		out = append(out, t)
	}
	return out, rows.Err()
}
