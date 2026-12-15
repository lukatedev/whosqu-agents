package engine

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/ownermedia"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// trustedOutreachChannels lists the enabled channel kinds that may receive
// business-initiated messages (follow-ups, review requests, campaigns).
func trustedOutreachChannels(rtCfg RuntimeConfig) map[string]bool {
	out := map[string]bool{}
	for _, ch := range rtCfg.Channels {
		if !ch.Disabled && scheduler.DefaultTrustedFollowUpChannels[ch.Type] {
			out[ch.Type] = true
		}
	}
	return out
}

// consentVersion is the privacy notice version contacts must have accepted for
// proactive messages; empty when consent is not configured.
func consentVersion(rtCfg RuntimeConfig) string {
	if rtCfg.Consent.Enabled {
		return rtCfg.Consent.Version
	}
	return ""
}

// templateOptIn is the opt-in check for Cloud API template sends: it is false
// unless the contact accepted the current privacy notice and did not opt out.
func (rt *runtime) templateOptIn(rtCfg RuntimeConfig) func(ctx context.Context, account, chatID string) (bool, error) {
	optIn := assemble.ConsentOptIn{Tenant: rt.tenant, Version: consentVersion(rtCfg)}
	return func(ctx context.Context, account, chatID string) (bool, error) {
		return optIn.TemplateOptIn(ctx, rt.db, cloudapi.OptInQuery{Tenant: rt.tenant, Account: account, ChatID: chatID})
	}
}

// registerBusinessJobs wires the opt-in daily owner briefing, the daily sales
// analyst and the post-sale review requests. All are off unless agent.yaml enables them; a disabled
// kind gets a no-op handler so stale jobs of that kind do not fail.
func (rt *runtime) registerBusinessJobs(ctx context.Context, sched *scheduler.DB, tCfg config.TenantConfig, rtCfg RuntimeConfig,
	rtDB *router.DB, planEnf *plan.Enforcer, auditLog audit.Logger) {
	noop := func(context.Context, core.Identity, scheduler.Job) error { return nil }
	rt.registerCampaignJob(sched)

	if tCfg.Briefing.Enabled {
		loc, err := time.LoadLocation(tCfg.Tenant.Timezone)
		if err != nil {
			loc = time.UTC
		}
		h, err := scheduler.BriefingHandler(scheduler.BriefingConfig{
			DB:       rt.db,
			Tenant:   rt.tenant,
			Policy:   tCfg.Briefing,
			Location: loc,
			Summarize: func(ctx context.Context, now time.Time) (string, error) {
				return builtin.OwnerBriefing(ctx, rt.db, now)
			},
			Send:  rt.send,
			Audit: auditLog,
			Plan:  planEnf,
			Log:   rt.log,
			Now:   rt.now,
		})
		if err != nil {
			rt.log.Warn("briefing handler unavailable", "error", rt.e.redact(err))
			sched.Register(scheduler.KindBriefing, scheduler.PermanentFailureHandler(err))
		} else {
			sched.Register(scheduler.KindBriefing, h)
			hh, mm, cerr := tCfg.Briefing.Clock()
			if cerr == nil {
				cerr = sched.EnsureNamed(ctx, rt.systemIdentity(), scheduler.KindBriefing, "daily", fmt.Sprintf("%d %d * * *", mm, hh), tCfg.Tenant.Timezone, json.RawMessage(`{}`))
			}
			if cerr != nil {
				rt.log.Warn("briefing job schedule failed", "error", rt.e.redact(cerr))
			}
		}
	} else {
		sched.Register(scheduler.KindBriefing, noop)
	}

	if tCfg.Analyst.Enabled {
		loc, err := time.LoadLocation(tCfg.Tenant.Timezone)
		if err != nil {
			loc = time.UTC
		}
		h, err := scheduler.AnalystHandler(scheduler.AnalystConfig{
			DB:       rt.db,
			Tenant:   rt.tenant,
			Policy:   tCfg.Analyst,
			Location: loc,
			Audit:    auditLog,
			Now:      rt.now,
		})
		if err != nil {
			rt.log.Warn("sales analyst handler unavailable", "error", rt.e.redact(err))
			sched.Register(scheduler.KindSalesAnalyst, scheduler.PermanentFailureHandler(err))
		} else {
			sched.Register(scheduler.KindSalesAnalyst, h)
			hh, mm, cerr := tCfg.Analyst.Clock()
			if cerr == nil {
				cerr = sched.EnsureNamed(ctx, rt.systemIdentity(), scheduler.KindSalesAnalyst, "daily", fmt.Sprintf("%d %d * * *", mm, hh), tCfg.Tenant.Timezone, json.RawMessage(`{}`))
			}
			if cerr != nil {
				rt.log.Warn("sales analyst job schedule failed", "error", rt.e.redact(cerr))
			}
		}
	} else {
		sched.Register(scheduler.KindSalesAnalyst, noop)
	}

	if tCfg.CatalogAutotag.Enabled {
		prices := rtCfg.MergedPrices()
		h, err := scheduler.CatalogTagHandler(scheduler.CatalogTagConfig{
			Tenant: rt.tenant,
			Policy: tCfg.CatalogAutotag,
			Run: func(ctx context.Context, id core.Identity) (catmedia.TagReport, error) {
				var models []string
				if pc, ok := tCfg.Profiles[id.Profile]; ok {
					models = pc.Profile.Models
				}
				return catmedia.Tagger{
					Home: rt.e.opts.Home, Tenant: rt.tenant, Gateway: rt.gateway, Identity: id, Models: models,
					Priced: func(m string) bool { _, ok := prices[m]; return ok },
					Log:    rt.log,
					Quota:  planEnf,
					Poster: func(ctx context.Context, video io.Reader) ([]byte, error) {
						spool, err := OwnerSendSpool(rt.e.opts.Home, rt.tenant)
						if err != nil {
							return nil, err
						}
						if err := os.MkdirAll(spool, 0o700); err != nil {
							return nil, err
						}
						return ownermedia.PosterFrame(ctx, video, spool)
					},
				}.Run(ctx)
			},
			Audit: auditLog,
			Now:   rt.now,
		})
		if err != nil {
			rt.log.Warn("catalog tagging handler unavailable", "error", rt.e.redact(err))
			sched.Register(scheduler.KindCatalogTag, scheduler.PermanentFailureHandler(err))
		} else {
			sched.Register(scheduler.KindCatalogTag, h)
			if cerr := sched.EnsureNamed(ctx, rt.systemIdentity(), scheduler.KindCatalogTag, "hourly", "17 * * * *", tCfg.Tenant.Timezone, json.RawMessage(`{}`)); cerr != nil {
				rt.log.Warn("catalog tagging job schedule failed", "error", rt.e.redact(cerr))
			}
		}
	} else {
		sched.Register(scheduler.KindCatalogTag, noop)
	}

	if tCfg.Reviews.Enabled {
		h, err := scheduler.ReviewsHandler(scheduler.ReviewsConfig{
			DB:              rt.db,
			Tenant:          rt.tenant,
			Policy:          tCfg.Reviews,
			Router:          rtDB,
			Send:            rt.send,
			Audit:           auditLog,
			Plan:            planEnf,
			TrustedChannels: trustedOutreachChannels(rtCfg),
			CanSendTemplate: rt.templateOptIn(rtCfg),
			Log:             rt.log,
			Now:             rt.now,
		})
		if err != nil {
			rt.log.Warn("review request handler unavailable", "error", rt.e.redact(err))
			sched.Register(scheduler.KindReviewRequest, scheduler.PermanentFailureHandler(err))
		} else {
			sched.Register(scheduler.KindReviewRequest, h)
			if err := sched.Ensure(ctx, rt.systemIdentity(), scheduler.KindReviewRequest, "*/30 * * * *"); err != nil {
				rt.log.Warn("review request job schedule failed", "error", rt.e.redact(err))
			}
		}
	} else {
		sched.Register(scheduler.KindReviewRequest, noop)
	}
}
