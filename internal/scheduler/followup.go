package scheduler

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/channels/wabridge"
	"github.com/lukatedev/whosqu-agents/internal/channels/webrelay"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	followUpStatePrefix   = "followup:"
	followUpAuditStage    = "follow_up"
	followUpServiceWindow = 24 * time.Hour
)

// DefaultTrustedFollowUpChannels is the default set of built-in channel kinds
// allowed to receive automated follow-ups when FollowUpConfig.TrustedChannels is nil.
var DefaultTrustedFollowUpChannels = map[string]bool{
	cloudapi.Kind: true,
	wabridge.Kind: true,
	webrelay.Kind: true,
}

// FollowUpConfig configures the KindFollowUp scheduler handler for one tenant.
type FollowUpConfig struct {
	DB     *sql.DB
	Tenant core.TenantID
	Policy config.FollowUp
	Router *router.DB
	// Outbox is used to enqueue follow-ups when Send is nil.
	Outbox outbox.Outbox
	// Send optionally routes follow-ups through the engine's StagePreOutbound + outbox path.
	Send  func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
	Audit audit.Logger
	// Plan optionally enforces tenant request/storage quotas before sending.
	Plan *plan.Enforcer
	// TrustedChannels restricts follow-ups to the listed channel kinds.
	// Nil defaults to DefaultTrustedFollowUpChannels; an empty non-nil map denies all channels.
	TrustedChannels map[string]bool
	// CanSendTemplate optionally checks whether a Cloud API template can be sent
	// to (account, chatID) outside the 24h customer service window (for example opt-in).
	// A nil CanSendTemplate denies template sends (fail closed).
	CanSendTemplate func(ctx context.Context, account, chatID string) (bool, error)
	// Log receives per-candidate failures; nil uses slog.Default().
	Log *slog.Logger
	Now func() time.Time
}

type followUpState struct {
	Count   int   `json:"count"`
	LastSeq int64 `json:"last_seq"`
	LastAt  int64 `json:"last_at"`
	// SkipSeq and SkipReason remember the last audited skip so a repeated run
	// does not write the same audit row again.
	SkipSeq    int64  `json:"skip_seq,omitempty"`
	SkipReason string `json:"skip_reason,omitempty"`
	// PendingKey is the idempotency key whose plan quota was already charged
	// (written before ConsumeAI) so a retry never charges twice.
	PendingKey string `json:"pending_key,omitempty"`
}

type followUpCandidate struct {
	id          string
	channel     string
	account     string
	chatID      string
	groupID     string
	profileID   string
	principalID string
	resetSeq    int64
	lastMsgSeq  int64
	lastMsgAt   int64
}

// FollowUpHandler returns a scheduler Handler for KindFollowUp.
// Invalid configuration fails closed and returns an error.
func FollowUpHandler(cfg FollowUpConfig) (Handler, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: follow_up requires database and valid tenant")
	}
	if cfg.Router == nil {
		return nil, errors.New("scheduler: follow_up requires router for opt-out checks")
	}
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if cfg.Send == nil && cfg.Outbox == nil {
		return nil, errors.New("scheduler: follow_up requires Send or Outbox")
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("scheduler: follow_up invalid policy: %w", err)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	trusted := DefaultTrustedFollowUpChannels
	if cfg.TrustedChannels != nil {
		trusted = maps.Clone(cfg.TrustedChannels)
	}
	sendFn := cfg.Send
	if sendFn == nil {
		ob := cfg.Outbox
		sendFn = func(ctx context.Context, _ core.Identity, msg core.OutboundMessage) error {
			return ob.Enqueue(ctx, msg)
		}
	}

	return func(ctx context.Context, jobID core.Identity, _ Job) error {
		if !cfg.Policy.Enabled {
			return nil
		}
		if err := cfg.Policy.Validate(); err != nil {
			return fmt.Errorf("%w: invalid follow_up policy: %v", ErrPermanent, err)
		}
		now := cfg.Now()
		cutoff := now.Add(-cfg.Policy.After).UnixMilli()

		candidates, err := queryFollowUpCandidates(ctx, cfg.DB, cutoff, cfg.Policy.MaxPerConversation)
		if err != nil {
			return fmt.Errorf("scheduler: follow_up candidates: %w", err)
		}

		var errs []error
		for _, c := range candidates {
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			if err := processFollowUpCandidate(ctx, cfg, trusted, sendFn, jobID, now, c); err != nil {
				cfg.Log.Warn("follow-up candidate failed", "tenant", string(cfg.Tenant), "conversation", c.id, "error", err)
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}, nil
}

// PermanentFailureHandler returns a Handler that always fails with ErrPermanent
// wrapping cause, so jobs of a kind whose real handler could not be built are
// parked instead of retried forever.
func PermanentFailureHandler(cause error) Handler {
	return func(context.Context, core.Identity, Job) error {
		return fmt.Errorf("%w: handler unavailable: %v", ErrPermanent, cause)
	}
}

func queryFollowUpCandidates(ctx context.Context, db *sql.DB, cutoffMillis int64, maxPer int) ([]followUpCandidate, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.id, c.channel, c.account, c.chat_id, c.group_id, c.profile_id, c.principal_id, c.reset_seq,
		m.seq, m.created_at
		FROM conversations c
		JOIN messages m ON m.seq = (
			SELECT MAX(m2.seq) FROM messages m2
			WHERE m2.conversation_id = c.id AND m2.seq > c.reset_seq
		)
		LEFT JOIN agent_state s ON s.key = 'followup:' || c.id
		WHERE m.role = 'assistant' AND m.created_at <= ?
		AND COALESCE(CASE WHEN json_valid(s.value) THEN
			json_extract(s.value, '$.skip_reason') = 'skipped: max_reached'
			AND json_extract(s.value, '$.skip_seq') = m.seq
			AND json_extract(s.value, '$.count') >= ? END, 0) = 0
		ORDER BY m.created_at ASC, c.id ASC`, cutoffMillis, maxPer)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []followUpCandidate
	for rows.Next() {
		var c followUpCandidate
		if err := rows.Scan(&c.id, &c.channel, &c.account, &c.chatID, &c.groupID, &c.profileID, &c.principalID, &c.resetSeq, &c.lastMsgSeq, &c.lastMsgAt); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

func processFollowUpCandidate(
	ctx context.Context,
	cfg FollowUpConfig,
	trusted map[string]bool,
	sendFn func(context.Context, core.Identity, core.OutboundMessage) error,
	jobID core.Identity,
	now time.Time,
	c followUpCandidate,
) error {
	auditID := core.Identity{
		Tenant:       cfg.Tenant,
		Profile:      core.ProfileID(c.profileID),
		Principal:    core.PrincipalID(c.principalID),
		Trust:        core.TrustUntrusted,
		Origin:       core.OriginJob,
		Conversation: core.ConversationID(c.id),
		Turn:         jobID.Turn,
	}
	if auditID.Principal == "" {
		auditID.Principal = jobID.Principal
	}
	record := func(d core.Decision, reason string) error {
		return cfg.Audit.Record(ctx, audit.Event{
			At:       now,
			Identity: auditID,
			Stage:    followUpAuditStage,
			Decision: d,
			Reason:   reason,
		})
	}

	state, err := loadFollowUpState(ctx, cfg.DB, c.id)
	if err != nil {
		return fmt.Errorf("scheduler: follow_up state: %w", err)
	}
	// skip audits a denial at most once per (conversation, last message, reason).
	skip := func(reason string) error {
		if state.SkipSeq == c.lastMsgSeq && state.SkipReason == reason {
			return nil
		}
		if err := record(core.Deny, reason); err != nil {
			return fmt.Errorf("scheduler: follow_up audit: %w", err)
		}
		state.SkipSeq, state.SkipReason = c.lastMsgSeq, reason
		if err := saveFollowUpState(ctx, cfg.DB, c.id, state); err != nil {
			return fmt.Errorf("scheduler: follow_up persist skip: %w", err)
		}
		return nil
	}

	if state.Count >= cfg.Policy.MaxPerConversation {
		return skip("skipped: max_reached")
	}
	if state.LastAt > 0 && now.Sub(time.UnixMilli(state.LastAt)) < cfg.Policy.After {
		return skip("skipped: cooldown")
	}
	if c.groupID != "" || strings.HasSuffix(c.chatID, "@g.us") {
		return skip("skipped: group")
	}
	if !trusted[c.channel] {
		return skip("skipped: untrusted_channel")
	}
	inHandoff, err := conversationInHandoff(ctx, cfg.DB, c.id)
	if err != nil {
		return fmt.Errorf("scheduler: follow_up handoff check: %w", err)
	}
	if inHandoff {
		return skip("skipped: handoff")
	}

	// Ley 1581 opt-out check: never follow up contacts who opted out (or unknown contacts).
	if c.principalID == "" {
		return skip("skipped: unknown_contact")
	}
	consent, err := cfg.Router.Consent(ctx, core.PrincipalID(c.principalID))
	if errors.Is(err, router.ErrUnknownContact) {
		return skip("skipped: unknown_contact")
	}
	if err != nil {
		return fmt.Errorf("scheduler: follow_up opt_out check: %w", err)
	}
	if !consent.OptOutAt.IsZero() {
		return skip("skipped: opted_out")
	}

	lastInbound, err := lastCustomerInbound(ctx, cfg.DB, c)
	if err != nil {
		return fmt.Errorf("scheduler: follow_up window check: %w", err)
	}
	inWindow := !lastInbound.IsZero() && now.Sub(lastInbound) >= 0 && now.Sub(lastInbound) < followUpServiceWindow

	nextCount := state.Count + 1
	key := fmt.Sprintf("followup:%s:%d:%d", c.id, c.lastMsgSeq, nextCount)
	msg := core.OutboundMessage{
		TenantID:       cfg.Tenant,
		IdempotencyKey: key,
		Channel:        c.channel,
		Account:        c.account,
		ChatID:         c.chatID,
	}
	auditReason := "sent: in_window"
	if inWindow || c.channel == wabridge.Kind || c.channel == webrelay.Kind {
		msg.Text = cfg.Policy.EffectiveText()
	} else {
		if c.channel != cloudapi.Kind {
			return skip("skipped: outside_window_unsupported_channel")
		}
		if cfg.Policy.Template == "" {
			return skip("skipped: outside_window_no_template")
		}
		tpl := core.Template{
			Name:     cfg.Policy.Template,
			Language: cfg.Policy.EffectiveTemplateLanguage(),
		}
		if err := cloudapi.CheckTemplate(tpl); err != nil {
			return skip("skipped: invalid_template")
		}
		if cfg.CanSendTemplate == nil {
			return skip("skipped: outside_window_template_unavailable")
		}
		ok, err := cfg.CanSendTemplate(ctx, c.account, c.chatID)
		if err != nil {
			return fmt.Errorf("scheduler: follow_up template opt-in check: %w", err)
		}
		if !ok {
			return skip("skipped: outside_window_template_unavailable")
		}
		msg.Template = &tpl
		auditReason = "sent: outside_window_template"
	}

	// A customer (or any) message that arrived after the candidate query makes
	// this follow-up stale.
	latest, err := latestMessageSeq(ctx, cfg.DB, c.id)
	if err != nil {
		return fmt.Errorf("scheduler: follow_up recheck: %w", err)
	}
	if latest != c.lastMsgSeq {
		if state.PendingKey == key && cfg.Plan != nil {
			if err := cfg.Plan.RefundAI(ctx, auditID); err != nil {
				cfg.Log.Warn("follow-up refund failed", "tenant", string(cfg.Tenant), "conversation", c.id, "error", err)
				return fmt.Errorf("scheduler: follow_up refund: %w", err)
			}
			state.PendingKey = ""
		}
		return skip("skipped: newer_inbound")
	}

	if cfg.Plan != nil && state.PendingKey != key {
		// Persist the intent before charging: a retry after a later failure sees
		// the key and does not consume again.
		state.PendingKey = key
		if err := saveFollowUpState(ctx, cfg.DB, c.id, state); err != nil {
			return fmt.Errorf("scheduler: follow_up persist intent: %w", err)
		}
		if err := cfg.Plan.ConsumeAI(ctx, auditID); err != nil {
			state.PendingKey = ""
			clearErr := saveFollowUpState(ctx, cfg.DB, c.id, state)
			if errors.Is(err, plan.ErrLimit) {
				if clearErr != nil {
					return fmt.Errorf("scheduler: follow_up clear intent: %w", clearErr)
				}
				return skip("skipped: plan_limit")
			}
			return errors.Join(fmt.Errorf("scheduler: follow_up plan quota: %w", err), clearErr)
		}
	}

	if err := sendFn(ctx, auditID, msg); err != nil {
		sendErr := fmt.Errorf("scheduler: follow_up send: %w", err)
		var errs []error
		if cfg.Plan != nil {
			if rerr := cfg.Plan.RefundAI(ctx, auditID); rerr != nil {
				// The charge stays marked so a retry does not charge again.
				cfg.Log.Warn("follow-up refund failed", "tenant", string(cfg.Tenant), "conversation", c.id, "error", rerr)
				errs = append(errs, fmt.Errorf("scheduler: follow_up refund: %w", rerr))
			} else {
				state.PendingKey = ""
				if serr := saveFollowUpState(ctx, cfg.DB, c.id, state); serr != nil {
					errs = append(errs, fmt.Errorf("scheduler: follow_up clear intent: %w", serr))
				}
			}
		}
		if aerr := record(core.Deny, "skipped: send_failed"); aerr != nil {
			cfg.Log.Warn("follow-up audit failed", "tenant", string(cfg.Tenant), "conversation", c.id, "error", aerr)
			errs = append(errs, fmt.Errorf("scheduler: follow_up audit: %w", aerr))
		}
		return errors.Join(append([]error{sendErr}, errs...)...)
	}

	if err := saveFollowUpState(ctx, cfg.DB, c.id, followUpState{
		Count:   nextCount,
		LastSeq: c.lastMsgSeq,
		LastAt:  now.UnixMilli(),
	}); err != nil {
		return fmt.Errorf("scheduler: follow_up persist state: %w", err)
	}
	return record(core.Allow, auditReason)
}

func latestMessageSeq(ctx context.Context, db *sql.DB, convID string) (int64, error) {
	var seq sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT MAX(seq) FROM messages WHERE conversation_id = ?`, convID).Scan(&seq)
	return seq.Int64, err
}

func loadFollowUpState(ctx context.Context, db *sql.DB, convID string) (followUpState, error) {
	var raw string
	err := db.QueryRowContext(ctx, `SELECT value FROM agent_state WHERE key = ?`, followUpStatePrefix+convID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return followUpState{}, nil
	}
	if err != nil {
		return followUpState{}, err
	}
	var st followUpState
	if err := json.Unmarshal([]byte(raw), &st); err != nil {
		return followUpState{}, err
	}
	return st, nil
}

func saveFollowUpState(ctx context.Context, db *sql.DB, convID string, st followUpState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, followUpStatePrefix+convID, string(b))
	return err
}

func conversationInHandoff(ctx context.Context, db *sql.DB, convID string) (bool, error) {
	var exists bool
	err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM handoffs WHERE conversation_id = ?)`, convID).Scan(&exists)
	return exists, err
}

func lastCustomerInbound(ctx context.Context, db *sql.DB, c followUpCandidate) (time.Time, error) {
	if c.channel == cloudapi.Kind {
		var sec sql.NullInt64
		err := db.QueryRowContext(ctx, `SELECT MAX(last_inbound_at) FROM cloudapi_windows
			WHERE account = ? AND chat_id = ?`, c.account, c.chatID).Scan(&sec)
		if err != nil {
			return time.Time{}, err
		}
		if sec.Valid && sec.Int64 > 0 {
			return time.Unix(sec.Int64, 0), nil
		}
	}
	var ms sql.NullInt64
	err := db.QueryRowContext(ctx, `SELECT MAX(created_at) FROM messages
		WHERE conversation_id = ? AND seq > ? AND role = 'user'`, c.id, c.resetSeq).Scan(&ms)
	if err != nil {
		return time.Time{}, err
	}
	if !ms.Valid || ms.Int64 <= 0 {
		return time.Time{}, nil
	}
	return time.UnixMilli(ms.Int64), nil
}
