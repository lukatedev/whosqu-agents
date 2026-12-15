// Package handoff manages conversations taken over by a human operator.
// Every transition is audited without message payloads, and human replies
// enforce opt-out checks across both direct chats and all group participants.
package handoff

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Cause records why a human took over the conversation.
type Cause string

const (
	Escalation Cause = "escalation" // model called escalate_human
	Request    Cause = "request"    // contact wrote a handoff keyword
	Operator   Cause = "operator"   // operator took over manually
)

var (
	// ErrNotActive means a person does not currently hold the conversation.
	ErrNotActive = errors.New("handoff: the conversation is not with a person")
	// ErrUnknownConversation means there is no such conversation.
	ErrUnknownConversation = errors.New("handoff: unknown conversation")
	// ErrNotStaff means the principal is not a staff contact of this agent.
	ErrNotStaff = errors.New("handoff: only a staff contact can be assigned a conversation")
	// ErrOptedOut means the contact (or a group participant) opted out of messages.
	ErrOptedOut = errors.New("handoff: the contact asked for no more messages")
)

// TurnNote marks turns that hold human handoff replies.
const TurnNote = "handoff"

// Handoff summarizes one conversation currently held by a human operator.
type Handoff struct {
	Conversation core.ConversationID `json:"conversation"`
	Channel      string              `json:"channel"`
	Account      string              `json:"account"`
	Chat         string              `json:"chat"`
	Profile      core.ProfileID      `json:"profile"`
	Cause        Cause               `json:"cause"`
	Started      time.Time           `json:"started"`
	Received     int                 `json:"received"`
	// Priority is "high" for a VIP contact or an urgent message, else "normal".
	Priority string `json:"priority"`
	// OutOfHours is true when the handoff started while the business was closed.
	OutOfHours bool `json:"out_of_hours"`
	// AssignedTo is the staff principal the handoff was given to, or empty.
	AssignedTo string `json:"assigned_to"`
}

// Priority values of a handoff.
const (
	PriorityNormal = "normal"
	PriorityHigh   = "high"
)

// Options carries routing metadata recorded when a handoff starts.
type Options struct {
	Priority   string // PriorityNormal (default) or PriorityHigh
	OutOfHours bool
	// AutoResume lets the engine return the chat to the bot without a release.
	AutoResume bool
}

// Querier is the read access a Route gets inside the reply transaction.
type Querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// Route rewrites where a human reply leaves, for example to the takeover
// channel of a hybrid WhatsApp topology. It runs inside the reply transaction
// after the opt-out checks. Returning an error refuses the reply.
type Route func(ctx context.Context, q Querier, msg core.OutboundMessage, principal core.PrincipalID) (core.OutboundMessage, error)

// DB is the handoff state of one tenant.
type DB struct {
	db        *sql.DB
	tenant    core.TenantID
	audit     audit.Logger
	now       func() time.Time
	route     Route
	onRelease func()
}

// SetRoute installs the reply route; nil keeps replies on the conversation's channel.
func (d *DB) SetRoute(r Route) { d.route = r }

// SetOnRelease installs a hook invoked after a handoff is returned to the bot
// (for example to wake the tenant scheduler so takeover learning runs promptly).
func (d *DB) SetOnRelease(fn func()) { d.onRelease = fn }

// New returns the handoffs store of tenant over db using a mandatory audit logger.
func New(db *sql.DB, tenant core.TenantID, logger audit.Logger) (*DB, error) {
	if db == nil || !core.ValidTenantID(tenant) {
		return nil, fmt.Errorf("handoff: database and valid tenant are required: %w", core.ErrInvalidIdentity)
	}
	if logger == nil {
		return nil, audit.ErrNoRedactor
	}
	return &DB{db: db, tenant: tenant, audit: logger, now: time.Now}, nil
}

func (d *DB) record(ctx context.Context, id core.Identity, reason string) error {
	if id.Tenant == "" {
		id.Tenant = d.tenant
	}
	if id.Tenant != d.tenant {
		return core.ErrInvalidIdentity
	}
	return d.audit.Record(ctx, audit.Event{
		Identity: id,
		Stage:    "handoff",
		Decision: core.Allow,
		Reason:   reason,
	})
}

// Start hands the conversation to a human operator. Starting an already active
// handoff changes nothing and reports false.
func (d *DB) Start(ctx context.Context, by core.Identity, conv core.ConversationID, cause Cause, note string) (bool, error) {
	return d.StartWith(ctx, by, conv, cause, note, Options{})
}

// StartWith is Start that also records the handoff priority and whether it
// started out of business hours. An unknown priority is stored as normal.
func (d *DB) StartWith(ctx context.Context, by core.Identity, conv core.ConversationID, cause Cause, note string, opts Options) (bool, error) {
	if by.Tenant != "" && by.Tenant != d.tenant {
		return false, core.ErrInvalidIdentity
	}
	prio := PriorityNormal
	if opts.Priority == PriorityHigh {
		prio = PriorityHigh
	}
	ooh := 0
	if opts.OutOfHours {
		ooh = 1
	}
	res, err := d.db.ExecContext(ctx, `INSERT INTO handoffs (conversation_id, cause, started_at, priority, out_of_hours, auto_resume)
		SELECT id, ?, ?, ?, ?, ? FROM conversations WHERE id = ? ON CONFLICT (conversation_id) DO NOTHING`,
		string(cause), d.now().UnixMilli(), prio, ooh, opts.AutoResume, string(conv))
	if err != nil {
		return false, fmt.Errorf("handoff: start: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil && !opts.AutoResume {
			err = d.keep(ctx, d.db, conv)
		}
		if err == nil {
			err = d.known(ctx, conv)
		}
		return false, err
	}
	reason := join("conversation "+string(conv)+": taken by a person, cause "+string(cause), note)
	if prio == PriorityHigh {
		reason += ", priority high"
	}
	if opts.OutOfHours {
		reason += ", out of hours"
	}
	return true, d.record(ctx, by, reason)
}

func join(reason, note string) string {
	if note == "" {
		return reason
	}
	return reason + ", " + note
}

func (d *DB) known(ctx context.Context, conv core.ConversationID) error {
	var ok bool
	if err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM conversations WHERE id = ?)", string(conv)).Scan(&ok); err != nil {
		return fmt.Errorf("handoff: %w", err)
	}
	if !ok {
		return ErrUnknownConversation
	}
	return nil
}

// keep makes an active handoff last until someone releases it.
func (d *DB) keep(ctx context.Context, db interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}, conv core.ConversationID) error {
	if _, err := db.ExecContext(ctx, "UPDATE handoffs SET auto_resume = 0 WHERE conversation_id = ?", string(conv)); err != nil {
		return fmt.Errorf("handoff: keep: %w", err)
	}
	return nil
}

// AutoResumes reports whether the active handoff ends by itself.
func (d *DB) AutoResumes(ctx context.Context, conv core.ConversationID) (bool, error) {
	var ok bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM handoffs WHERE conversation_id = ? AND auto_resume = 1)", string(conv)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("handoff: %w", err)
	}
	return ok, nil
}

// Active reports whether a person holds the conversation.
func (d *DB) Active(ctx context.Context, conv core.ConversationID) (bool, error) {
	var ok bool
	err := d.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM handoffs WHERE conversation_id = ?)", string(conv)).Scan(&ok)
	if err != nil {
		return false, fmt.Errorf("handoff: %w", err)
	}
	return ok, nil
}

// List returns the conversations held by a person, oldest first.
func (d *DB) List(ctx context.Context) ([]Handoff, error) {
	rows, err := d.db.QueryContext(ctx, `SELECT h.conversation_id, c.channel, c.account, c.chat_id, c.profile_id, h.cause, h.started_at, h.priority, h.out_of_hours, h.assigned_to,
		(SELECT COUNT(*) FROM messages m WHERE m.conversation_id = h.conversation_id AND m.role = 'user' AND m.created_at >= h.started_at)
		FROM handoffs h JOIN conversations c ON c.id = h.conversation_id ORDER BY h.started_at, h.rowid`)
	if err != nil {
		return nil, fmt.Errorf("handoff: list: %w", err)
	}
	defer rows.Close()
	out := []Handoff{}
	for rows.Next() {
		var h Handoff
		var at int64
		if err := rows.Scan(&h.Conversation, &h.Channel, &h.Account, &h.Chat, &h.Profile, &h.Cause, &at, &h.Priority, &h.OutOfHours, &h.AssignedTo, &h.Received); err != nil {
			return nil, fmt.Errorf("handoff: list: %w", err)
		}
		h.Started = time.UnixMilli(at).UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// Assign gives the active handoff of conv to a staff contact of this agent.
// Any other principal (customer, owner, unknown) is refused with ErrNotStaff and
// nothing changes. Reassigning is allowed; it is audited without message text.
func (d *DB) Assign(ctx context.Context, by core.Identity, conv core.ConversationID, principal core.PrincipalID) error {
	if by.Tenant != "" && by.Tenant != d.tenant {
		return core.ErrInvalidIdentity
	}
	var trust string
	err := d.db.QueryRowContext(ctx, "SELECT trust FROM contacts WHERE id = ?", string(principal)).Scan(&trust)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && trust != "staff") {
		return ErrNotStaff
	}
	if err != nil {
		return fmt.Errorf("handoff: assign: %w", err)
	}
	res, err := d.db.ExecContext(ctx, "UPDATE handoffs SET assigned_to = ?, auto_resume = 0 WHERE conversation_id = ?", string(principal), string(conv))
	if err != nil {
		return fmt.Errorf("handoff: assign: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		if err == nil {
			if err = d.known(ctx, conv); err == nil {
				err = ErrNotActive
			}
		}
		return err
	}
	return d.record(ctx, by, "conversation "+string(conv)+": assigned to an advisor")
}

// Reply queues a human operator's reply in the durable outbox and records it in
// the conversation transcript.
//
// Opt-out enforcement:
//   - Direct chats check BOTH conversations.principal_id AND all user-message authors.
//   - Group chats check ALL distinct user-message participants (not only the latest
//     message's author): if any participant has opted out, Reply refuses with ErrOptedOut.
func (d *DB) Reply(ctx context.Context, by core.Identity, conv core.ConversationID, text, key, note string) error {
	if by.Tenant != "" && by.Tenant != d.tenant {
		return core.ErrInvalidIdentity
	}
	if key == "" {
		key = rand.Text()
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("handoff: reply: %w", err)
	}
	if text == "" {
		return errors.New("handoff: empty reply")
	}
	defer tx.Rollback()

	var msg core.OutboundMessage
	var groupID, profile, principalID string
	var started int64
	err = tx.QueryRowContext(ctx, `SELECT c.channel, c.account, c.chat_id, c.group_id, c.profile_id, c.principal_id, h.started_at
		FROM handoffs h JOIN conversations c ON c.id = h.conversation_id WHERE h.conversation_id = ?`, string(conv)).
		Scan(&msg.Channel, &msg.Account, &msg.ChatID, &groupID, &profile, &principalID, &started)
	if errors.Is(err, sql.ErrNoRows) {
		if err := d.known(ctx, conv); err != nil {
			return err
		}
		return ErrNotActive
	}
	if err != nil {
		return fmt.Errorf("handoff: reply: %w", err)
	}

	if err := d.keep(ctx, tx, conv); err != nil {
		return err
	}

	var optedOut bool
	if groupID != "" {
		// Group conversation: refuse if ANY participant who spoke has opted out.
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM messages m JOIN contacts c ON c.id = m.contact_id
			WHERE m.conversation_id = ? AND m.role = 'user' AND c.opt_out_at IS NOT NULL
		)`, string(conv)).Scan(&optedOut)
	} else {
		// Direct conversation: check both conversation owner principal_id and any user message author.
		err = tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM contacts c WHERE c.id = ? AND c.opt_out_at IS NOT NULL
			UNION ALL
			SELECT 1 FROM messages m JOIN contacts c ON c.id = m.contact_id
			WHERE m.conversation_id = ? AND m.role = 'user' AND c.opt_out_at IS NOT NULL
		)`, principalID, string(conv)).Scan(&optedOut)
	}
	if err != nil {
		return fmt.Errorf("handoff: reply opt-out check: %w", err)
	}
	if optedOut {
		return ErrOptedOut
	}

	if d.route != nil {
		if msg, err = d.route(ctx, tx, msg, core.PrincipalID(principalID)); err != nil {
			return fmt.Errorf("handoff: reply: %w", err)
		}
	}

	now := d.now().UnixMilli()
	turn, err := handoffTurn(ctx, tx, conv, started, now)
	if err != nil {
		return fmt.Errorf("handoff: reply: %w", err)
	}

	answer := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: text, Trust: core.TrustOwner}}}
	parts, err := json.Marshal(answer.Parts)
	if err != nil {
		return err
	}
	msg.IdempotencyKey = "handoff:" + string(conv) + ":" + key
	msg.TenantID = d.tenant
	msg.Text = text

	res, err := tx.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, turn_id, role, parts_json, tokens, created_at)
		VALUES (?, ?, ?, 'assistant', ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		msg.IdempotencyKey, string(conv), turn, string(parts), contextmgr.EstimateTokens(answer), now)
	if err != nil {
		return fmt.Errorf("handoff: reply: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err // repeated idempotency key: already queued and recorded
	}
	if err := outbox.Enqueue(ctx, tx, d.tenant, msg, now); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("handoff: reply: %w", err)
	}
	// The reply is already committed and queued; an audit failure must not make
	// the caller think it failed (a resend under a new key would duplicate it).
	if err := d.record(ctx, by, join("conversation "+string(conv)+": a person replied", note)); err != nil {
		slog.Error("handoff: reply queued but audit record failed", "conversation", string(conv))
	}
	return nil
}

// handoffTurn returns the turn that holds the human messages of the current
// handoff, creating it on first use.
func handoffTurn(ctx context.Context, tx *sql.Tx, conv core.ConversationID, started, now int64) (string, error) {
	var turn string
	err := tx.QueryRowContext(ctx, `SELECT id FROM turns WHERE conversation_id = ? AND error = ? AND started_at >= ?
		ORDER BY started_at DESC, rowid DESC LIMIT 1`, string(conv), TurnNote, started).Scan(&turn)
	if errors.Is(err, sql.ErrNoRows) {
		turn = rand.Text()
		_, err = tx.ExecContext(ctx, `INSERT INTO turns (id, conversation_id, state, error, started_at, finished_at)
			VALUES (?, ?, 'done', ?, ?, ?)`, turn, string(conv), TurnNote, now, now)
	}
	return turn, err
}

// RecordHumanMessage writes a message a person typed outside the engine (an
// echo from the business phone) into the transcript as a human-operator
// message, without sending anything. key makes it idempotent (the platform
// message id). It reports false when the conversation has no active handoff or
// the message was already recorded.
func (d *DB) RecordHumanMessage(ctx context.Context, conv core.ConversationID, key, text string) (bool, error) {
	if key == "" || text == "" {
		return false, errors.New("handoff: key and text are required")
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return false, fmt.Errorf("handoff: record: %w", err)
	}
	defer tx.Rollback()
	var started int64
	err = tx.QueryRowContext(ctx, "SELECT started_at FROM handoffs WHERE conversation_id = ?", string(conv)).Scan(&started)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("handoff: record: %w", err)
	}
	now := d.now().UnixMilli()
	turn, err := handoffTurn(ctx, tx, conv, started, now)
	if err != nil {
		return false, fmt.Errorf("handoff: record: %w", err)
	}
	answer := core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: text, Trust: core.TrustOwner}}}
	parts, err := json.Marshal(answer.Parts)
	if err != nil {
		return false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO messages (id, conversation_id, turn_id, role, parts_json, tokens, created_at)
		VALUES (?, ?, ?, 'assistant', ?, ?, ?) ON CONFLICT (id) DO NOTHING`,
		"echo:"+string(conv)+":"+key, string(conv), turn, string(parts), contextmgr.EstimateTokens(answer), now)
	if err != nil {
		return false, fmt.Errorf("handoff: record: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return false, err
	}
	return true, tx.Commit()
}

// Release returns the conversation to the bot and enqueues a takeover learning
// job to extract untrusted knowledge draft proposals from the handoff window.
func (d *DB) Release(ctx context.Context, by core.Identity, conv core.ConversationID, note string) error {
	if by.Tenant != "" && by.Tenant != d.tenant {
		return core.ErrInvalidIdentity
	}
	tx, err := d.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("handoff: release: %w", err)
	}
	defer tx.Rollback()

	var startedAt int64
	var profileID string
	err = tx.QueryRowContext(ctx, `SELECT h.started_at, c.profile_id
		FROM handoffs h JOIN conversations c ON c.id = h.conversation_id
		WHERE h.conversation_id = ?`, string(conv)).Scan(&startedAt, &profileID)
	if errors.Is(err, sql.ErrNoRows) {
		if err = d.known(ctx, conv); err == nil {
			err = ErrNotActive
		}
		return err
	}
	if err != nil {
		return fmt.Errorf("handoff: release: %w", err)
	}

	if _, err := tx.ExecContext(ctx, "DELETE FROM handoffs WHERE conversation_id = ?", string(conv)); err != nil {
		return fmt.Errorf("handoff: release: %w", err)
	}
	releasedAt := d.now().UnixMilli()
	if releasedAt < startedAt {
		releasedAt = startedAt
	}
	if err := scheduler.EnqueueTakeoverLearningTx(ctx, tx, conv, core.ProfileID(profileID), startedAt, releasedAt); err != nil {
		return fmt.Errorf("handoff: release: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("handoff: release: %w", err)
	}
	if d.onRelease != nil {
		d.onRelease()
	}
	return d.record(ctx, by, join("conversation "+string(conv)+": returned to the bot", note))
}
