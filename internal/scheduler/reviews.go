package scheduler

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/outbox"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/reviews"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	reviewAuditStage   = "review_request"
	reviewChargePrefix = "review-charge:"
	reviewBatch        = 50
)

// ReviewsConfig configures the KindReviewRequest scheduler handler for one tenant.
type ReviewsConfig struct {
	DB     *sql.DB
	Tenant core.TenantID
	Policy config.Reviews
	Router *router.DB
	// Outbox is used to enqueue requests when Send is nil.
	Outbox outbox.Outbox
	// Send optionally routes requests through the engine's StagePreOutbound + outbox path.
	Send  func(ctx context.Context, id core.Identity, msg core.OutboundMessage) error
	Audit audit.Logger
	// Plan optionally enforces tenant request quotas before sending.
	Plan *plan.Enforcer
	// TrustedChannels restricts requests to the listed channel kinds (nil: defaults).
	TrustedChannels map[string]bool
	// CanSendTemplate checks template opt-in outside the 24h window; nil denies.
	CanSendTemplate func(ctx context.Context, account, chatID string) (bool, error)
	Log             *slog.Logger
	Now             func() time.Time
}

// ReviewsHandler returns a scheduler Handler for KindReviewRequest. For every
// order delivered (or appointment done) at least Policy.Delay ago it sends at
// most one request, to the customer's own direct conversation. Invalid
// configuration fails closed and returns an error.
func ReviewsHandler(cfg ReviewsConfig) (Handler, error) {
	if cfg.DB == nil || !core.ValidTenantID(cfg.Tenant) {
		return nil, errors.New("scheduler: review_request requires database and valid tenant")
	}
	if cfg.Router == nil {
		return nil, errors.New("scheduler: review_request requires router for opt-out checks")
	}
	if cfg.Audit == nil {
		return nil, audit.ErrNoRedactor
	}
	if cfg.Send == nil && cfg.Outbox == nil {
		return nil, errors.New("scheduler: review_request requires Send or Outbox")
	}
	if err := cfg.Policy.Validate(); err != nil {
		return nil, fmt.Errorf("scheduler: review_request invalid policy: %w", err)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Log == nil {
		cfg.Log = slog.Default()
	}
	var trusted map[string]bool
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
	out := Outreach{DB: cfg.DB, Router: cfg.Router, Trusted: trusted, CanSendTemplate: cfg.CanSendTemplate}

	return func(ctx context.Context, jobID core.Identity, _ Job) error {
		if !cfg.Policy.Enabled {
			return nil
		}
		if err := cfg.Policy.Validate(); err != nil {
			return fmt.Errorf("%w: invalid review policy: %v", ErrPermanent, err)
		}
		now := cfg.Now()
		store := reviews.New(cfg.DB)
		due, err := store.Due(ctx, now.Add(-cfg.Policy.Delay()), reviewBatch)
		if err != nil {
			return fmt.Errorf("scheduler: review_request candidates: %w", err)
		}
		var errs []error
		for _, d := range due {
			if ctx.Err() != nil {
				return errors.Join(append(errs, ctx.Err())...)
			}
			if err := processReview(ctx, cfg, out, sendFn, store, jobID, now, d); err != nil {
				cfg.Log.Warn("review request failed", "tenant", string(cfg.Tenant), "ref", d.Ref, "error", err)
				errs = append(errs, err)
			}
		}
		return errors.Join(errs...)
	}, nil
}

func processReview(ctx context.Context, cfg ReviewsConfig, out Outreach, sendFn func(context.Context, core.Identity, core.OutboundMessage) error,
	store *reviews.Store, jobID core.Identity, now time.Time, d reviews.Due) error {
	rv, err := store.Begin(ctx, d)
	if err != nil {
		return fmt.Errorf("scheduler: review_request begin: %w", err)
	}
	if rv.State != reviews.StatePending {
		return nil
	}
	auditID := core.Identity{Tenant: cfg.Tenant, Principal: core.PrincipalID(d.Contact), Trust: core.TrustUntrusted, Origin: core.OriginJob,
		Conversation: core.ConversationID(d.Conversation), Turn: jobID.Turn}
	record := func(dec core.Decision, reason string) error {
		return cfg.Audit.Record(ctx, audit.Event{At: now, Identity: auditID, Stage: reviewAuditStage, Decision: dec, Reason: reason})
	}
	skip := func(reason string) error {
		if err := record(core.Deny, "skipped: "+reason); err != nil {
			return fmt.Errorf("scheduler: review_request audit: %w", err)
		}
		return store.MarkSkipped(ctx, rv.ID, reason)
	}

	t, err := out.Target(ctx, d.Conversation, d.Contact)
	if errors.Is(err, ErrNoTarget) {
		return skip("no_conversation")
	}
	if err != nil {
		return fmt.Errorf("scheduler: review_request target: %w", err)
	}
	auditID.Profile = core.ProfileID(t.ProfileID)
	var tpl *core.Template
	if cfg.Policy.Template != "" {
		tpl = &core.Template{Name: cfg.Policy.Template, Language: cfg.Policy.EffectiveTemplateLanguage()}
	}
	msg, reason, err := out.Compose(ctx, t, now, "review:"+d.Ref, cfg.Policy.EffectiveText(), tpl)
	if err != nil {
		return fmt.Errorf("scheduler: review_request compose: %w", err)
	}
	if reason != "" {
		return skip(reason)
	}
	msg.TenantID = cfg.Tenant

	if cfg.Plan != nil {
		var charged string
		qerr := cfg.DB.QueryRowContext(ctx, "SELECT value FROM agent_state WHERE key = ?", reviewChargePrefix+rv.ID).Scan(&charged)
		if errors.Is(qerr, sql.ErrNoRows) {
			// Persist the intent before charging: a retry does not charge again.
			if _, err := cfg.DB.ExecContext(ctx, "INSERT INTO agent_state (key, value) VALUES (?, '1') ON CONFLICT (key) DO NOTHING", reviewChargePrefix+rv.ID); err != nil {
				return fmt.Errorf("scheduler: review_request persist intent: %w", err)
			}
			if err := cfg.Plan.ConsumeAI(ctx, auditID); err != nil {
				_, derr := cfg.DB.ExecContext(ctx, "DELETE FROM agent_state WHERE key = ?", reviewChargePrefix+rv.ID)
				if errors.Is(err, plan.ErrLimit) && derr == nil {
					return skip("plan_limit")
				}
				return errors.Join(fmt.Errorf("scheduler: review_request plan quota: %w", err), derr)
			}
		} else if qerr != nil {
			return fmt.Errorf("scheduler: review_request charge state: %w", qerr)
		}
	}
	if err := sendFn(ctx, auditID, msg); err != nil {
		errs := []error{fmt.Errorf("scheduler: review_request send: %w", err)}
		if cfg.Plan != nil {
			if rerr := cfg.Plan.RefundAI(ctx, auditID); rerr != nil {
				errs = append(errs, fmt.Errorf("scheduler: review_request refund: %w", rerr))
			} else if _, derr := cfg.DB.ExecContext(ctx, "DELETE FROM agent_state WHERE key = ?", reviewChargePrefix+rv.ID); derr != nil {
				errs = append(errs, derr)
			}
		}
		return errors.Join(errs...)
	}
	if err := store.MarkRequested(ctx, rv.ID, now); err != nil {
		return fmt.Errorf("scheduler: review_request persist: %w", err)
	}
	if msg.Template != nil {
		return record(core.Allow, "sent: outside_window_template")
	}
	return record(core.Allow, "sent: in_window")
}
