package hitl

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// MaxTTL is the default and maximum lifetime of a standard approval.
const MaxTTL = 5 * time.Minute

// OwnerTTL is the lifetime of an owner execution-tool approval.
const OwnerTTL = 10 * time.Minute

// maxSummaryBytes bounds the args shown to an approver.
const maxSummaryBytes = 2000

var (
	ErrNotFound    = errors.New("hitl: approval not found")
	ErrNotApprover = errors.New("hitl: not an allowed approver")
	ErrNotDirect   = errors.New("hitl: approvals are only accepted in direct chats")
	ErrExpired     = errors.New("hitl: approval expired")
	ErrNotPending  = errors.New("hitl: approval already decided")
	ErrNotApproved = errors.New("hitl: not approved or already used")
	ErrMismatch    = errors.New("hitl: origin or call differs from the approved one")
	ErrArgsTooLong = errors.New("hitl: arguments exceed the approval display limit")
)

// IsExecutionTool reports whether name is a host-execution tool requiring live
// owner verification.
func IsExecutionTool(name string) bool {
	switch name {
	case "pc_exec", "claude_code_task", "claude_message":
		return true
	default:
		return false
	}
}

// ArgsHash identifies a tool name and its arguments canonically, independent of
// JSON key order and whitespace.
func ArgsHash(call core.ToolCall) (string, error) {
	if call.Name == "" {
		return "", fmt.Errorf("hitl: tool name is required: %w", core.ErrInvalidArgs)
	}
	var args any
	if len(call.Args) > 0 {
		dec := json.NewDecoder(bytes.NewReader(call.Args))
		dec.UseNumber() // preserve precision of large integers
		if err := dec.Decode(&args); err != nil {
			return "", fmt.Errorf("hitl: arguments: %w", err)
		}
		if _, err := dec.Token(); !errors.Is(err, io.EOF) {
			return "", errors.New("hitl: arguments: trailing data")
		}
	}
	canonical, err := json.Marshal([]any{call.Name, args})
	if err != nil {
		return "", fmt.Errorf("hitl: arguments: %w", err)
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}

// Config configures the HITL approvals store for a single tenant.
type Config struct {
	DB         *sql.DB
	Tenant     core.TenantID
	IsApprover func(ctx context.Context, profile core.ProfileID, p core.PrincipalID) (bool, error)
	IsOwner    func(ctx context.Context, p core.PrincipalID) (bool, error)
	Redact     func(string) string // optional tenant literal-secret redactor
	Now        func() time.Time
}

// DB is the origin-bound Approvals store and ext.ApprovalGate of one tenant.
type DB struct {
	db         *sql.DB
	tenant     core.TenantID
	isApprover func(ctx context.Context, profile core.ProfileID, p core.PrincipalID) (bool, error)
	isOwner    func(ctx context.Context, p core.PrincipalID) (bool, error)
	redact     func(string) string
	now        func() time.Time
}

var (
	_ Approvals        = (*DB)(nil)
	_ ext.ApprovalGate = (*DB)(nil)
)

// New returns the approvals store of a tenant.
func New(cfg Config) (*DB, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) || cfg.IsApprover == nil {
		return nil, errors.New("hitl: database, valid tenant, and isApprover callback are required")
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	return &DB{
		db:         cfg.DB,
		tenant:     cfg.Tenant,
		isApprover: cfg.IsApprover,
		isOwner:    cfg.IsOwner,
		redact:     cfg.Redact,
		now:        nowFn,
	}, nil
}

func (d *DB) redactSummary(raw, argsHash string, requireFull bool) (string, error) {
	s := raw
	if d.redact != nil {
		s = d.redact(s)
	}
	s = audit.Redact(s)
	s = strings.ToValidUTF8(s, "?")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > maxSummaryBytes {
		if requireFull {
			return "", ErrArgsTooLong
		}
		cut := maxSummaryBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		total := len(s)
		s = fmt.Sprintf("%s... [TRUNCATED: showing %d of %d bytes; args sha256:%.12s]", s[:cut], cut, total, argsHash)
	}
	return s, nil
}

// FormatPrompt renders the human-facing approval request message.
// It always includes Tenant, Profile, Principal, Tool, redacted Args, and Code
// so approvers cannot be confused across profiles or principals.
func FormatPrompt(a Approval) string {
	args := a.ArgsSummaryRedacted
	if args == "" {
		args = "{}"
	}
	return fmt.Sprintf(
		"Approval required [%s]\nTenant: %s\nProfile: %s\nPrincipal: %s\nTool: %s\nArgs: %s\nReply in direct chat: aprobar %s | denegar %s",
		a.ID,
		a.Request.Identity.Tenant,
		a.Request.Identity.Profile,
		a.Request.Identity.Principal,
		a.Request.Call.Name,
		args,
		a.ID,
		a.ID,
	)
}

// ParseCommand parses an approval/denial command ("aprobar <CODE>", "approve <CODE>",
// "denegar <CODE>", "deny <CODE>", "rechazar <CODE>").
func ParseCommand(text string) (approvalID string, approve bool, ok bool) {
	fields := strings.Fields(strings.TrimSpace(text))
	if len(fields) != 2 {
		return "", false, false
	}
	cmd := strings.ToLower(fields[0])
	code := strings.TrimSpace(fields[1])
	if code == "" {
		return "", false, false
	}
	switch cmd {
	case "aprobar", "approve":
		return code, true, true
	case "denegar", "deny", "rechazar":
		return code, false, true
	default:
		return "", false, false
	}
}

// Create opens an origin-bound approval. Asking again for the same (turn_id, call_id)
// returns the existing approval after verifying full origin and args_hash match.
func (d *DB) Create(ctx context.Context, r Request) (Approval, error) {
	if !r.Identity.Valid() || r.Identity.Tenant != d.tenant || r.Identity.Turn == "" || r.Call.ID == "" || r.Call.Name == "" {
		return Approval{}, core.ErrInvalidIdentity
	}
	requireFull := r.Effect.RequiresApprovalWhenTainted()
	if requireFull && len(r.Call.Args) > maxSummaryBytes {
		return Approval{}, ErrArgsTooLong
	}
	hash, err := ArgsHash(r.Call)
	if err != nil {
		return Approval{}, err
	}
	ttl := r.TTL
	if ttl <= 0 || ttl > MaxTTL {
		ttl = MaxTTL
	}
	if IsExecutionTool(r.Call.Name) {
		ttl = OwnerTTL
	}
	args := string(r.Call.Args)
	if args == "" {
		args = "null"
	}
	summarySource := r.SummaryRedacted
	if summarySource == "" {
		summarySource = args
	}
	summary, err := d.redactSummary(summarySource, hash, requireFull)
	if err != nil {
		return Approval{}, err
	}

	now := d.now()
	if _, err := d.db.ExecContext(ctx, `INSERT INTO approvals
		(id, turn_id, call_id, profile_id, principal_id, tool, args_json, args_hash, args_summary_redacted, requested_by, expires_at, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (turn_id, call_id) DO NOTHING`,
		rand.Text(), string(r.Identity.Turn), r.Call.ID, string(r.Identity.Profile), string(r.Identity.Principal),
		r.Call.Name, args, hash, summary, string(r.Identity.Principal),
		now.Add(ttl).UnixMilli(), now.UnixMilli()); err != nil {
		return Approval{}, fmt.Errorf("hitl: create: %w", err)
	}
	var id string
	if err := d.db.QueryRowContext(ctx, "SELECT id FROM approvals WHERE turn_id = ? AND call_id = ?",
		string(r.Identity.Turn), r.Call.ID).Scan(&id); err != nil {
		return Approval{}, fmt.Errorf("hitl: create: %w", err)
	}
	a, err := d.get(ctx, id)
	if err != nil {
		return Approval{}, err
	}
	if a.ArgsHash != hash ||
		a.Request.Identity.Profile != r.Identity.Profile ||
		a.Request.Identity.Principal != r.Identity.Principal ||
		a.Request.Call.Name != r.Call.Name {
		return Approval{}, ErrMismatch
	}
	return a, nil
}

func (d *DB) get(ctx context.Context, id string) (Approval, error) {
	a := Approval{ID: id, Request: Request{Identity: core.Identity{Tenant: d.tenant}}}
	var args string
	var expires, created int64
	var decidedBy sql.NullString
	var decidedAt sql.NullInt64
	r := &a.Request
	err := d.db.QueryRowContext(ctx, `SELECT a.turn_id, a.call_id, a.profile_id, a.principal_id, a.tool,
		a.args_json, a.args_hash, a.args_summary_redacted, a.state, a.decided_by, a.decided_at,
		a.expires_at, a.created_at, t.conversation_id
		FROM approvals a JOIN turns t ON t.id = a.turn_id
		WHERE a.id = ?`, id).Scan(
		&r.Identity.Turn, &r.Call.ID, &r.Identity.Profile, &r.Identity.Principal, &r.Call.Name,
		&args, &a.ArgsHash, &a.ArgsSummaryRedacted, &a.State, &decidedBy, &decidedAt,
		&expires, &created, &r.Identity.Conversation,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return Approval{}, ErrNotFound
	}
	if err != nil {
		return Approval{}, fmt.Errorf("hitl: read: %w", err)
	}
	r.Call.Args = json.RawMessage(args)
	r.SummaryRedacted = a.ArgsSummaryRedacted
	r.TTL = time.Duration(expires-created) * time.Millisecond
	a.ExpiresAt = time.UnixMilli(expires).UTC()
	if decidedBy.Valid {
		a.DecidedBy = core.PrincipalID(decidedBy.String)
	}
	if decidedAt.Valid {
		a.DecidedAt = time.UnixMilli(decidedAt.Int64).UTC()
	}
	return a, nil
}

// Decide implements Approvals. Only direct-chat decisions (origin == core.OriginDirect)
// from an allowlisted approver for the approval's profile are accepted.
func (d *DB) Decide(ctx context.Context, id string, approver core.PrincipalID, origin core.TurnOrigin, approve bool) (Approval, error) {
	if origin != core.OriginDirect {
		return Approval{}, ErrNotDirect
	}
	if approver == "" {
		return Approval{}, ErrNotApprover
	}
	a, err := d.get(ctx, id)
	if err != nil {
		return Approval{}, err
	}
	if IsExecutionTool(a.Request.Call.Name) {
		return Approval{}, ErrNotApprover
	}
	ok, err := d.isApprover(ctx, a.Request.Identity.Profile, approver)
	if err != nil {
		return Approval{}, fmt.Errorf("hitl: approver: %w", err)
	}
	if !ok {
		return Approval{}, ErrNotApprover
	}
	return d.decide(ctx, id, approver, approve)
}

// DecideOwner accepts a decision on an execution tool only in a direct chat from
// a principal that passes a live IsOwner check AND owns the pending request.
func (d *DB) DecideOwner(ctx context.Context, id string, owner core.PrincipalID, origin core.TurnOrigin, approve bool) (Approval, error) {
	if origin != core.OriginDirect {
		return Approval{}, ErrNotDirect
	}
	if owner == "" || d.isOwner == nil {
		return Approval{}, ErrNotApprover
	}
	ok, err := d.isOwner(ctx, owner)
	if err != nil {
		return Approval{}, fmt.Errorf("hitl: owner: %w", err)
	}
	if !ok {
		return Approval{}, ErrNotApprover
	}
	a, err := d.get(ctx, id)
	if err != nil {
		return Approval{}, err
	}
	if owner != a.Request.Identity.Principal || !IsExecutionTool(a.Request.Call.Name) {
		return Approval{}, ErrNotApprover
	}
	return d.decide(ctx, id, owner, approve)
}

// DecideFromMessage parses an approval command from msg.Text and enforces that
// group messages (msg.GroupID != "") are always rejected with ErrNotDirect.
func (d *DB) DecideFromMessage(ctx context.Context, msg core.InboundMessage, approver core.PrincipalID) (Approval, bool, error) {
	code, approve, ok := ParseCommand(msg.Text)
	if !ok {
		return Approval{}, false, nil
	}
	origin := core.OriginDirect
	if msg.GroupID != "" {
		origin = core.OriginGroup
	}
	a, err := d.Decide(ctx, code, approver, origin, approve)
	return a, true, err
}

func (d *DB) decide(ctx context.Context, id string, approver core.PrincipalID, approve bool) (Approval, error) {
	state := "denied"
	if approve {
		state = "approved"
	}
	now := d.now().UnixMilli()
	n, err := d.update(ctx, `UPDATE approvals SET state = ?, decided_by = ?, decided_at = ?
		WHERE id = ? AND state = 'pending' AND expires_at > ?`, state, string(approver), now, id, now)
	if err != nil {
		return Approval{}, err
	}
	a, err := d.get(ctx, id)
	if err != nil {
		return Approval{}, err
	}
	if n == 1 {
		return a, nil
	}
	if a.State == "pending" || a.State == "expired" {
		if _, err := d.update(ctx, "UPDATE approvals SET state = 'expired' WHERE id = ? AND state = 'pending'", id); err != nil {
			return Approval{}, err
		}
		return Approval{}, ErrExpired
	}
	return Approval{}, ErrNotPending
}

// Consume implements Approvals. It verifies full origin binding
// (Tenant, Profile, Principal, Turn, CallID, Tool, ArgsHash) atomically and
// returns a sealed core.ApprovalReceipt on its single successful consumption.
func (d *DB) Consume(ctx context.Context, id string, ident core.Identity, call core.ToolCall) (core.ApprovalReceipt, error) {
	if !ident.Valid() || ident.Tenant != d.tenant || ident.Turn == "" {
		return core.ApprovalReceipt{}, ErrMismatch
	}
	hash, err := ArgsHash(call)
	if err != nil {
		return core.ApprovalReceipt{}, err
	}
	now := d.now().UnixMilli()
	n, err := d.update(ctx, `UPDATE approvals SET state = 'consumed', consumed_at = ?
		WHERE id = ? AND state = 'approved'
		  AND profile_id = ? AND principal_id = ? AND turn_id = ?
		  AND call_id = ? AND tool = ? AND args_hash = ? AND expires_at > ?`,
		now, id,
		string(ident.Profile), string(ident.Principal), string(ident.Turn),
		call.ID, call.Name, hash, now)
	if err != nil {
		return core.ApprovalReceipt{}, err
	}
	a, err := d.get(ctx, id)
	if err != nil {
		return core.ApprovalReceipt{}, err
	}
	if n == 1 {
		approvedAt := a.DecidedAt
		if approvedAt.IsZero() {
			approvedAt = d.now().UTC()
		}
		return core.NewApprovalReceipt(id, ident, call.ID, hash, a.DecidedBy, approvedAt)
	}
	if a.Request.Identity.Profile != ident.Profile ||
		a.Request.Identity.Principal != ident.Principal ||
		a.Request.Identity.Turn != ident.Turn ||
		a.Request.Call.ID != call.ID ||
		a.Request.Call.Name != call.Name ||
		a.ArgsHash != hash {
		return core.ApprovalReceipt{}, ErrMismatch
	}
	if a.State != "approved" {
		return core.ApprovalReceipt{}, ErrNotApproved
	}
	return core.ApprovalReceipt{}, ErrExpired
}

func (d *DB) update(ctx context.Context, q string, args ...any) (int64, error) {
	res, err := d.db.ExecContext(ctx, q, args...)
	if err != nil {
		return 0, fmt.Errorf("hitl: update: %w", err)
	}
	return res.RowsAffected()
}
