package engine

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

	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	pollStatePrefix         = "poll:"
	approvalPollPrefix      = "owner-exec-poll:"
	clarificationPollPrefix = "owner-question-poll:"
)

// pollRecord stores the metadata of a sent owner poll so incoming votes can be
// verified for owner binding, expiry, and SHA-256 hash->option mapping.
type pollRecord struct {
	Key       string           `json:"key"`
	Channel   string           `json:"channel"`
	Account   string           `json:"account"`
	ChatID    string           `json:"chat_id"`
	Owner     core.PrincipalID `json:"owner"`
	Options   []string         `json:"options"`
	ExpiresAt time.Time        `json:"expires_at"`
}

func pollChannel(channel string) bool {
	return channel == "wa-bridge" || channel == "whatsmeow" || channel == "fake"
}

// recordPoll stores poll metadata keyed by both idempotency key and (once sent)
// platform message ID in agent_state.
func recordPoll(ctx context.Context, db *sql.DB, ref string, rec pollRecord) error {
	if db == nil || ref == "" {
		return errors.New("engine: poll database and reference required")
	}
	b, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, pollStatePrefix+ref, string(b))
	return err
}

func loadPoll(ctx context.Context, db *sql.DB, ref string) (*pollRecord, error) {
	if db == nil || ref == "" {
		return nil, nil
	}
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, pollStatePrefix+ref).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var rec pollRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return nil, err
	}
	return &rec, nil
}

// ResolvePollOption maps a vote selection (which may be a lowercase/uppercase
// hex SHA-256 digest of the option text, or the option text itself) to the
// matching option from options.
func ResolvePollOption(options []string, selected string) (string, bool) {
	selected = strings.TrimSpace(selected)
	if selected == "" {
		return "", false
	}
	lower := strings.ToLower(selected)
	for _, opt := range options {
		if opt == selected {
			return opt, true
		}
		sum := sha256.Sum256([]byte(opt))
		if hex.EncodeToString(sum[:]) == lower {
			return opt, true
		}
	}
	return "", false
}

// askOwnerPoll sends a single-choice poll to the authenticated owner's direct
// chat, persists its expiry/owner metadata, and routes it through PreOutbound.
func (rt *runtime) askOwnerPoll(ctx context.Context, id core.Identity, channel, account, chatID, key, question string, options []string, expiry time.Time) error {
	rec := pollRecord{
		Key:       key,
		Channel:   channel,
		Account:   account,
		ChatID:    chatID,
		Owner:     id.Principal,
		Options:   options,
		ExpiresAt: expiry.UTC(),
	}
	if err := recordPoll(ctx, rt.db, key, rec); err != nil {
		return err
	}
	return rt.send(ctx, id, core.OutboundMessage{
		TenantID:       rt.tenant,
		IdempotencyKey: key,
		Channel:        channel,
		Account:        account,
		ChatID:         chatID,
		Text:           question,
		Poll: &core.Poll{
			Question:      question,
			Options:       options,
			SelectableMax: 1,
		},
	})
}

// askClarificationPoll implements builtin.Deps.AskPoll for direct owner chats.
func (rt *runtime) askClarificationPoll(ctx context.Context, id core.Identity, question string, options []string) (bool, error) {
	if id.Trust != core.TrustOwner || id.Origin != core.OriginDirect || id.ProfileKind == core.ProfilePublic {
		return false, nil
	}
	if utf8.RuneCountInString(question) > 255 || len(options) < 2 || len(options) > 12 {
		return false, nil
	}
	seen := map[string]bool{}
	for _, opt := range options {
		if strings.TrimSpace(opt) == "" || utf8.RuneCountInString(opt) > 100 || seen[opt] {
			return false, nil
		}
		seen[opt] = true
	}
	var ch, acct, chatID string
	err := rt.db.QueryRowContext(ctx, `SELECT channel, account, chat_id FROM conversations WHERE id = ? AND profile_id = ? AND group_id = ''`,
		string(id.Conversation), string(id.Profile)).Scan(&ch, &acct, &chatID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !pollChannel(ch)) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	data, err := json.Marshal(append([]string{question}, options...))
	if err != nil {
		return false, err
	}
	key := fmt.Sprintf("%s%s:%x", clarificationPollPrefix, id.Turn, sha256.Sum256(data))
	return true, rt.askOwnerPoll(ctx, id, ch, acct, chatID, key, question, options, rt.now().Add(hitl.OwnerTTL))
}

// bindPollPlatformID links the platform message ID returned by Channel.Send to
// the pollRecord originally stored under the outbox idempotency key.
func (rt *runtime) bindPollPlatformID(ctx context.Context, idempotencyKey, platformID string) error {
	if platformID == "" || idempotencyKey == "" {
		return errors.New("engine: missing poll platform ID or outbox key")
	}
	rt.pollMu.Lock()
	defer rt.pollMu.Unlock()
	rec, err := loadPoll(ctx, rt.db, idempotencyKey)
	if err != nil {
		return err
	}
	if rec == nil {
		return errors.New("engine: poll metadata missing")
	}
	return recordPoll(ctx, rt.db, platformID, *rec)
}

// readOwnerVote validates an incoming poll vote against the stored poll:
// - must be direct chat, TrustOwner, poll-capable channel
// - poll must exist and match channel/account/chat/owner
// - poll must NOT be expired (time.Now().Before(poll.ExpiresAt))
// - vote selection (SHA-256 hash or option text) must map to a valid poll option.
func (rt *runtime) readOwnerVote(ctx context.Context, id core.Identity, msg core.InboundMessage) (key, option string, err error) {
	if msg.Vote == nil || id.Trust != core.TrustOwner || msg.GroupID != "" || !pollChannel(msg.Channel) {
		return "", "", nil
	}
	rt.pollMu.Lock()
	rec, err := loadPoll(ctx, rt.db, msg.Vote.PollMessageID)
	rt.pollMu.Unlock()
	if err != nil || rec == nil {
		return "", "", err
	}
	if rec.Channel != msg.Channel || rec.Account != msg.Account || rec.ChatID != msg.ChatID {
		return "", "", nil
	}
	if rec.Owner != "" && rec.Owner != id.Principal {
		return "", "", nil
	}
	// Mandatory poll expiry check (ported from old engine/poll.go).
	if !rt.now().Before(rec.ExpiresAt) {
		return "", "", nil
	}
	for _, sel := range msg.Vote.Selected {
		if opt, ok := ResolvePollOption(rec.Options, sel); ok {
			return rec.Key, opt, nil
		}
	}
	return "", "", nil
}
