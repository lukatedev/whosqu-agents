package engine

import (
	"context"
	"encoding/json"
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

// kindCampaignSend is the one-shot scheduler job that sends a stored campaign.
const kindCampaignSend = "campaign_send"

// campaignSendAttempts caps the transient failures of one recipient. It is
// below the scheduler's cap of 5 runs of a one-shot job, so every recipient
// gets its last try before the job itself gives up; the scheduler's backoff
// spaces the retries.
const campaignSendAttempts = 4

// StartCampaign selects the contacts of the segment and, when confirmed, stores
// one pending row each and schedules the send; it returns without waiting for
// it. The send runs in the background (see sendCampaignJob) and its progress is
// read through campaigns.Store.StatusOf. A repeated key reports and resumes the
// same campaign and never sends twice to a contact. Counts are returned, never
// contact data.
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
	to, err := campaigns.Select(ctx, rt.db, req.Segment, consentVersion(rt.rtCfg), now, campaigns.MaxRecipients)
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
	st, err := store.StatusOf(ctx, id)
	if err != nil {
		return CampaignResult{}, err
	}
	var live int
	if err := rt.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM jobs WHERE kind = ? AND state IN ('active', 'paused')
		AND json_extract(payload_json, '$.data.campaign') = ?`, kindCampaignSend, id).Scan(&live); err != nil {
		return CampaignResult{}, err
	}
	if st.Pending > 0 && live == 0 {
		payload, err := json.Marshal(campaignJob{Campaign: id})
		if err != nil {
			return CampaignResult{}, err
		}
		if _, err := rt.scheduler.Add(ctx, rt.systemIdentity(), scheduler.Job{Kind: kindCampaignSend, Payload: payload, NextRun: rt.now().Add(time.Second)}); err != nil {
			return CampaignResult{}, err
		}
	}
	res.Recipients, res.Campaign = st.Total, &st
	return res, nil
}

type campaignJob struct {
	Campaign string `json:"campaign"`
}

// registerCampaignJob registers the background campaign sender on the
// runtime's scheduler. It must run at runtime setup, before the scheduler
// claims jobs, so a campaign left pending by a restart resumes.
func (rt *runtime) registerCampaignJob(sched *scheduler.DB) {
	sched.Register(kindCampaignSend, rt.sendCampaignJob)
}

// sendCampaignJob sends the pending rows of one campaign. While rows are left
// to retry it fails, so the scheduler runs it again with backoff; the job and
// the rows are in the agent database, so a restart resumes the campaign.
func (rt *runtime) sendCampaignJob(ctx context.Context, _ core.Identity, job scheduler.Job) error {
	var p campaignJob
	if err := json.Unmarshal(job.Payload, &p); err != nil || p.Campaign == "" {
		return fmt.Errorf("%w: campaign payload", scheduler.ErrPermanent)
	}
	store := campaigns.New(rt.db)
	camp, err := store.Get(ctx, p.Campaign)
	if errors.Is(err, core.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := rt.runCampaign(ctx, store, camp, rt.now(), consentVersion(rt.rtCfg)); err != nil {
		return err
	}
	st, err := store.StatusOf(ctx, camp.ID)
	if err != nil {
		return err
	}
	if st.Pending > 0 {
		return fmt.Errorf("engine: campaign %s: %d recipients left to retry", camp.ID, st.Pending)
	}
	return nil
}

// runCampaign sends each pending row once. Every row is checked at send time:
// opted-out contacts and contacts without the accepted privacy notice are
// skipped, and outside the Cloud API 24h window only an approved template goes,
// only to contacts who opted in. The plan quota is charged per message and the
// first refusal ends the batch. A transient send failure leaves the row pending
// until campaignSendAttempts.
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
			switch {
			case errors.Is(err, ErrOptedOut):
				err = mark("skipped", "opted_out")
			case errors.Is(err, core.ErrPermissionDenied):
				err = mark("skipped", "send_denied")
			default:
				rt.log.Warn("campaign send failed; will retry", "campaign", camp.ID, "error", rt.e.redact(err))
				_, err = store.Fail(ctx, camp.ID, contact, campaignSendAttempts)
			}
			if err != nil {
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
