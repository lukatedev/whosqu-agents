package admin

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/lukatedev/whosqu-agents/internal/campaigns"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// registerCampaignRoutes registers segmented campaigns. They are studio-only:
// a client token is refused, because a campaign messages many customers.
func (s *Server) registerCampaignRoutes() {
	s.handle("POST /v1/agents/{agent}/campaigns", "studio", s.handleStartCampaign)
	s.handle("GET /v1/agents/{agent}/campaigns/{campaign}", "studio", s.handleCampaignStatus)
	s.handle("PUT /v1/agents/{agent}/contacts/{contact}/tags", "studio", s.handleSetContactTags)
}

type campaignBody struct {
	Key              string            `json:"key"`
	Segment          campaigns.Segment `json:"segment"`
	Text             string            `json:"text"`
	Template         string            `json:"template"`
	TemplateLanguage string            `json:"template_language"`
	DryRun           bool              `json:"dry_run"`
	Confirm          bool              `json:"confirm"`
}

func (s *Server) handleStartCampaign(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body campaignBody
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	res, err := s.opts.Engine.StartCampaign(r.Context(), tid, engine.CampaignRequest{
		Key: body.Key, Segment: body.Segment, Text: body.Text, Template: body.Template, Language: body.TemplateLanguage,
		DryRun: body.DryRun, Confirm: body.Confirm,
	})
	if errors.Is(err, engine.ErrCampaignInvalid) {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err != nil {
		return nil, err
	}
	// Counts only: no contact ids, names or message text reach the audit log.
	detail := fmt.Sprintf("dry_run recipients=%d", res.Recipients)
	if res.Campaign != nil {
		detail = fmt.Sprintf("%s recipients=%d queued=%d skipped=%d pending=%d", res.Campaign.ID, res.Recipients, res.Campaign.Queued, res.Campaign.Skipped, res.Campaign.Pending)
	}
	s.auditDecision(r.Context(), principalFrom(r), "campaigns.send", r.URL.Path+" "+detail, http.StatusOK)
	return res, nil
}

func (s *Server) handleCampaignStatus(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	return campaigns.New(db).StatusOf(r.Context(), r.PathValue("campaign"))
}

// handleSetContactTags replaces the segment tags of a contact.
func (s *Server) handleSetContactTags(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	var body struct {
		Tags *[]string `json:"tags"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Tags == nil {
		return nil, errStatus(http.StatusBadRequest, "tags (a list, possibly empty) is required")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	principal, err := resolveContact(r.Context(), db, r.PathValue("contact"), r.URL.Query().Get("platform"), r.URL.Query().Get("kind"))
	if err != nil {
		return nil, err
	}
	if err := campaigns.SetTags(r.Context(), db, principal, *body.Tags); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	return map[string]any{"contact": string(principal), "tags": *body.Tags}, nil
}
