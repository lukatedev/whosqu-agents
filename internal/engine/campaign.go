package engine

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/campaigns"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// CampaignRequest asks for a campaign to a segment. Without Confirm only the
// recipient count is computed (a dry run); nothing is stored or sent.
type CampaignRequest struct {
	// Key makes the request idempotent: the same key resumes or reports the
	// same campaign and never sends twice to a contact.
	Key      string
	Segment  campaigns.Segment
	Text     string
	Template string
	Language string
	Confirm  bool
	DryRun   bool
}

// CampaignResult is the outcome of StartCampaign. A dry run carries only the
// count; a send carries the counts of the stored campaign.
type CampaignResult struct {
	DryRun     bool              `json:"dry_run"`
	Recipients int               `json:"recipients"`
	Capped     bool              `json:"capped,omitempty"`
	Campaign   *campaigns.Status `json:"campaign,omitempty"`
}

// ErrCampaignInvalid wraps a refused campaign request.
var ErrCampaignInvalid = errors.New("engine: invalid campaign")

func (r CampaignRequest) validate() error {
	if err := r.Segment.Validate(); err != nil {
		return fmt.Errorf("%w: %v", ErrCampaignInvalid, err)
	}
	if strings.TrimSpace(r.Text) == "" || len(r.Text) > campaigns.MaxTextBytes || config.CheckText(r.Text) != nil {
		return fmt.Errorf("%w: text must be non-empty valid text of at most %d bytes", ErrCampaignInvalid, campaigns.MaxTextBytes)
	}
	if r.Key != "" && !campaigns.ValidKey(r.Key) {
		return fmt.Errorf("%w: key must be 1 to 48 lowercase letters, digits, hyphens or underscores", ErrCampaignInvalid)
	}
	if r.Template != "" {
		lang := r.Language
		if lang == "" {
			lang = config.DefaultFollowUpTemplateLanguage
		}
		if err := cloudapi.CheckTemplate(core.Template{Name: r.Template, Language: lang}); err != nil {
			return fmt.Errorf("%w: template: %v", ErrCampaignInvalid, err)
		}
	}
	if !r.DryRun && !r.Confirm {
		return fmt.Errorf("%w: confirm=true is required to send; use dry_run=true to count", ErrCampaignInvalid)
	}
	return nil
}

// StartCampaign selects the contacts of the segment and, when confirmed, queues
// one message each through the outbox. Opted-out contacts and contacts without
// the accepted privacy notice are never selected; outside the 24h window only an
// approved template is sent, and only to contacts who opted in; the plan quota
// is charged per message and the first refusal ends the batch. A repeated key
// sends nothing twice. Counts are returned, never contact data.
func (e *Engine) StartCampaign(ctx context.Context, tenant core.TenantID, req CampaignRequest) (CampaignResult, error) {
	if err := req.validate(); err != nil {
		return CampaignResult{}, err
	}
	rt, release, err := e.acquireRuntime(ctx, tenant)
	if err != nil {
		return CampaignResult{}, err
	}
	defer release()
	now := rt.now()
	version := consentVersion(rt.rtCfg)
	to, err := campaigns.Select(ctx, rt.db, req.Segment, version, now, campaigns.MaxRecipients)
	if err != nil {
		return CampaignResult{}, err
	}
	res := CampaignResult{DryRun: req.DryRun, Recipients: len(to), Capped: len(to) == campaigns.MaxRecipients}
	if req.DryRun {
		return res, nil
	}

	store := campaigns.New(rt.db)
	id := campaigns.NewID(req.Key)
	if _, err := store.Create(ctx, campaigns.Campaign{ID: id, Segment: req.Segment, Text: req.Text, Template: req.Template, Language: req.Language}, to); err != nil {
		return CampaignResult{}, err
	}
	// A repeated key finds its campaign and only finishes what is still pending.
	camp, err := store.Get(ctx, id)
	if err != nil {
		return CampaignResult{}, err
	}
	if err := rt.runCampaign(ctx, store, camp, now, version); err != nil {
		return CampaignResult{}, err
	}
	st, err := store.StatusOf(ctx, id)
	if err != nil {
		return CampaignResult{}, err
	}
	res.Recipients, res.Campaign = st.Total, &st
	return res, nil
}

func (rt *runtime) runCampaign(ctx context.Context, store *campaigns.Store, camp campaigns.Campaign, now time.Time, version string) error {
	pending, err := store.Pending(ctx, camp.ID)
	if err != nil {
		return err
	}
	out := scheduler.Outreach{
		DB:              rt.db,
		Router:          rt.router,
		Trusted:         trustedOutreachChannels(rt.rtCfg),
		CanSendTemplate: rt.templateOptIn(rt.rtCfg),
		ConsentVersion:  version,
	}
	var tpl *core.Template
	if camp.Template != "" {
		lang := camp.Language
		if lang == "" {
			lang = config.DefaultFollowUpTemplateLanguage
		}
		tpl = &core.Template{Name: camp.Template, Language: lang}
	}
	sys := rt.systemIdentity()
	for i, contact := range pending {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		conv, err := campaigns.Conversation(ctx, rt.db, contact)
		if err != nil {
			return err
		}
		mark := func(state, reason string) error { return store.Mark(ctx, camp.ID, contact, state, reason) }
		if conv == "" {
			if err := mark("skipped", "no_conversation"); err != nil {
				return err
			}
			continue
		}
		t, err := out.Target(ctx, conv, string(contact))
		if err != nil {
			return err
		}
		key := "campaign:" + camp.ID + ":" + string(contact)
		msg, reason, err := out.Compose(ctx, t, now, key, camp.Text, tpl)
		if err != nil {
			return err
		}
		if reason != "" {
			if err := mark("skipped", reason); err != nil {
				return err
			}
			continue
		}
		msg.TenantID = rt.tenant
		id := sys
		id.Origin, id.Principal, id.Profile, id.Conversation = core.OriginJob, contact, core.ProfileID(t.ProfileID), core.ConversationID(conv)
		if err := rt.plan.ConsumeAI(ctx, id); err != nil {
			if !errors.Is(err, plan.ErrLimit) {
				return err
			}
			// The quota is per agent: the rest of the batch would be refused too.
			for _, c := range pending[i:] {
				if err := store.Mark(ctx, camp.ID, c, "skipped", "plan_limit"); err != nil {
					return err
				}
			}
			break
		}
		if err := rt.send(ctx, id, msg); err != nil {
			if rerr := rt.plan.RefundAI(ctx, id); rerr != nil {
				rt.log.Warn("campaign refund failed", "tenant", string(rt.tenant), "error", rt.e.redact(rerr))
			}
			reason := "send_failed"
			if errors.Is(err, ErrOptedOut) {
				reason = "opted_out"
			}
			if err := mark("skipped", reason); err != nil {
				return err
			}
			continue
		}
		if err := mark("queued", ""); err != nil {
			return err
		}
	}
	return store.Finish(ctx, camp.ID)
}
