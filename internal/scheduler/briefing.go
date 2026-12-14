package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	briefingAuditStage = "briefing"
	briefingSentKey    = "briefing:sent_day"
	briefingSkipKey    = "briefing:skip_day"
)

// BriefingConfig configures the KindBriefing scheduler handler for one tenant.
type BriefingConfig struct {
	DB     *sql.DB
	Tenant core.TenantID
	Policy config.Briefing
	// Location is the agent time zone; the briefing is once per local day.
	Location *time.Location
	// Summarize builds the briefing text (counts and ids, no customer text).
	Summarize func(ctx context.Context, now time.Time) (string, error)
	// Outbox is used to enqueue the briefing when Send is nil.
	Outbox outbox.Outbox
	// Send optionally routes the briefing through the engine's StagePreOutbound + outbox path.
	Send  func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
	Audit audit.Logger
	// Plan optionally enforces tenant request quotas before sending.
	Plan *plan.Enforcer
	Log  *slog.Logger
	Now  func() time.Time
}

type ownerChat struct {
	conversation, channel, account, chatID, profile, principal string
	resetSeq                                                   int64
}

// BriefingHandler returns a scheduler Handler for KindBriefing. It sends the
// owner one short summary a day, only to the direct chat of a contact with owner
// trust, and records the day so a retry or a second run the same day sends
// nothing. With no known owner chat it audits one skip per day.
func BriefingHandler(cfg BriefingConfig) (Handler, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: briefing requires database and valid tenant")
	}
	if cfg.Summarize == nil {
		return nil, errors.New("scheduler: briefing requires a summary builder")
	}
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if cfg.Send == nil && cfg.Outbox == nil {
		return nil, errors.New("scheduler: briefing requires Send or Outbox")
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("scheduler: briefing invalid policy: %w", err)
	}
	if cfg.Location == nil {
		cfg.Location = time.UTC
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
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
		now := cfg.Now()
		day := now.In(cfg.Location).Format("2006-01-02")
		if briefingState(ctx, cfg.DB, briefingSentKey) == day {
			return nil
		}
		auditID := core.Identity{Tenant: cfg.Tenant, Principal: jobID.Principal, Trust: core.TrustUntrusted, Origin: core.OriginJob, Turn: jobID.Turn}
		record := func(d core.Decision, reason string) error {
			return cfg.Audit.Record(ctx, audit.Event{At: now, Identity: auditID, Stage: briefingAuditStage, Decision: d, Reason: reason})
		}
		skip := func(reason string) error {
			if briefingState(ctx, cfg.DB, briefingSkipKey) == day+" "+reason {
				return nil
			}
			if err := record(core.Deny, "skipped: "+reason); err != nil {
				return fmt.Errorf("scheduler: briefing audit: %w", err)
			}
			return setBriefingState(ctx, cfg.DB, briefingSkipKey, day+" "+reason)
		}

		chat, found, err := findOwnerChat(ctx, cfg.DB)
		if err != nil {
			return fmt.Errorf("scheduler: briefing owner chat: %w", err)
		}
		if !found {
			return skip("no_owner_chat")
		}
		auditID.Profile, auditID.Principal, auditID.Conversation = core.ProfileID(chat.profile), core.PrincipalID(chat.principal), core.ConversationID(chat.conversation)
		if chat.channel == cloudapi.Kind {
			last, err := lastCustomerInbound(ctx, cfg.DB, followUpCandidate{id: chat.conversation, channel: chat.channel, account: chat.account, chatID: chat.chatID, resetSeq: chat.resetSeq})
			if err != nil {
				return fmt.Errorf("scheduler: briefing window check: %w", err)
			}
			if last.IsZero() || now.Sub(last) < 0 || now.Sub(last) >= followUpServiceWindow {
				return skip("outside_window")
			}
		}
		text, err := cfg.Summarize(ctx, now)
		if err != nil {
			return fmt.Errorf("scheduler: briefing summary: %w", err)
		}
		msg := core.OutboundMessage{TenantID: cfg.Tenant, IdempotencyKey: "briefing:" + day, Channel: chat.channel, Account: chat.account, ChatID: chat.chatID, Text: text}

		charged := briefingState(ctx, cfg.DB, "briefing:charged_day") == day
		if cfg.Plan != nil && !charged {
			if err := setBriefingState(ctx, cfg.DB, "briefing:charged_day", day); err != nil {
				return fmt.Errorf("scheduler: briefing persist intent: %w", err)
			}
			if err := cfg.Plan.ConsumeAI(ctx, auditID); err != nil {
				_, derr := cfg.DB.ExecContext(ctx, "DELETE FROM agent_state WHERE key = 'briefing:charged_day'")
				if errors.Is(err, plan.ErrLimit) && derr == nil {
					return skip("plan_limit")
				}
				return errors.Join(fmt.Errorf("scheduler: briefing plan quota: %w", err), derr)
			}
		}
		if err := sendFn(ctx, auditID, msg); err != nil {
			errs := []error{fmt.Errorf("scheduler: briefing send: %w", err)}
			if cfg.Plan != nil {
				if rerr := cfg.Plan.RefundAI(ctx, auditID); rerr != nil {
					errs = append(errs, fmt.Errorf("scheduler: briefing refund: %w", rerr))
				} else if _, derr := cfg.DB.ExecContext(ctx, "DELETE FROM agent_state WHERE key = 'briefing:charged_day'"); derr != nil {
					errs = append(errs, derr)
				}
			}
			return errors.Join(errs...)
		}
		if err := setBriefingState(ctx, cfg.DB, briefingSentKey, day); err != nil {
			return fmt.Errorf("scheduler: briefing persist: %w", err)
		}
		return record(core.Allow, "sent")
	}, nil
}

// findOwnerChat returns the most recently active direct conversation of a
// contact with owner trust. Groups are never used.
func findOwnerChat(ctx context.Context, db *sql.DB) (ownerChat, bool, error) {
	var c ownerChat
	err := db.QueryRowContext(ctx, `SELECT cv.id, cv.channel, cv.account, cv.chat_id, cv.profile_id, cv.principal_id, cv.reset_seq
		FROM conversations cv JOIN contacts c ON c.id = cv.principal_id
		WHERE c.trust = 'owner' AND c.opt_out_at IS NULL AND cv.group_id = '' AND cv.chat_id NOT LIKE '%@g.us'
		ORDER BY cv.last_activity_at DESC, cv.id LIMIT 1`).
		Scan(&c.conversation, &c.channel, &c.account, &c.chatID, &c.profile, &c.principal, &c.resetSeq)
	if errors.Is(err, sql.ErrNoRows) {
		return ownerChat{}, false, nil
	}
	return c, err == nil, err
}

func briefingState(ctx context.Context, db *sql.DB, key string) string {
	var v string
	if err := db.QueryRowContext(ctx, "SELECT value FROM agent_state WHERE key = ?", key).Scan(&v); err != nil {
		return ""
	}
	return v
}

func setBriefingState(ctx context.Context, db *sql.DB, key, value string) error {
	_, err := db.ExecContext(ctx, `INSERT INTO agent_state (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, value)
	return err
}
