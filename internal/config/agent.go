package config

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"time"
	_ "time/tzdata" // zone data for hosts that lack it

	"go.yaml.in/yaml/v3"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// DefaultOwnerReservePercent protects owner and staff headroom when a profile does not set it.
const DefaultOwnerReservePercent = 25

const (
	maxProfiles = 32
	maxList     = 256
)

var (
	modelRef = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$`)
	toolName = regexp.MustCompile(`^([a-z][a-z0-9_]{0,63}|mcp:[a-z0-9][a-z0-9_-]{0,63}:[A-Za-z0-9][A-Za-z0-9_.-]{0,127})$`)
	// languageTag is a conservative BCP-47 shape: language, script, region and variants.
	languageTag = regexp.MustCompile(`^[A-Za-z]{2,3}(-[A-Za-z]{4})?(-([A-Za-z]{2}|[0-9]{3}))?(-([A-Za-z0-9]{5,8}|[0-9][A-Za-z0-9]{3}))*$`)
	listName    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:@+/-]{0,127}$`)
)

// agentFile is the strict shape of agents/<tenant>/agent.yaml.
type agentFile struct {
	Name     string `yaml:"name"`
	Timezone string `yaml:"timezone"`
	Plan     string `yaml:"plan"`
	Lead     bool   `yaml:"lead"`
	// Language is a BCP-47 tag for replies; empty keeps the default (Spanish).
	Language                string                 `yaml:"language"`
	ReplyInCustomerLanguage bool                   `yaml:"reply_in_customer_language"`
	Profiles                map[string]profileFile `yaml:"profiles"`
	Payments                *paymentsFile          `yaml:"payments"`
	Urgency                 *urgencyFile           `yaml:"urgency"`
	FollowUp                *followUpFile          `yaml:"followup"`
	Briefing                *briefingFile          `yaml:"briefing"`
	Reviews                 *reviewsFile           `yaml:"reviews"`
	Analyst                 *analystFile           `yaml:"analyst"`
	CatalogAutotag          *catalogAutotagFile    `yaml:"catalog_autotag"`
	VoiceReplies            *voiceRepliesFile      `yaml:"voice_replies"`
}

type profileFile struct {
	Kind                string   `yaml:"kind"`
	Tools               []string `yaml:"tools"`
	Collections         []string `yaml:"collections"`
	Channels            []string `yaml:"channels"`
	Models              []string `yaml:"models"`
	Approvers           []string `yaml:"approvers"`
	OwnerReservePercent *int     `yaml:"owner_reserve_percent"`
	Grounding           bool     `yaml:"grounding"`
	Thinking            string   `yaml:"thinking"`
	UnattendedSearch    bool     `yaml:"unattended_search"`
}

// Agent is the validated configuration of one tenant.
type Agent struct {
	Tenant   core.Tenant
	Profiles []core.Profile // sorted by id
	// Language is the validated BCP-47 reply language; empty keeps the default.
	Language string
	// ReplyInCustomerLanguage makes the agent answer in the customer's language.
	ReplyInCustomerLanguage bool
	// Payments is nil when agent.yaml has no payments block.
	Payments *Payments
	// Urgency detects urgent inbound messages; the zero value uses the default list.
	Urgency Urgency
	// FollowUp configures automatic silent-conversation follow-ups; disabled by default.
	FollowUp FollowUp
	// Briefing is the daily owner briefing; disabled by default.
	Briefing Briefing
	// Reviews is the post-sale review request; disabled by default.
	Reviews Reviews
	// Analyst is the daily background sales report; disabled by default.
	Analyst Analyst
	// CatalogAutotag is the model tagging of catalog images; disabled by default.
	CatalogAutotag CatalogAutotag
	// VoiceReplies answers voice notes with voice notes; disabled by default.
	VoiceReplies VoiceReplies
}

// LoadAgent reads and validates agents/<tenant>/agent.yaml through the tenant root.
func (h Home) LoadAgent(id core.TenantID) (Agent, error) {
	b, err := h.ReadTenantFile(id, "agent.yaml")
	if err != nil {
		return Agent{}, err
	}
	return ParseAgent(id, b)
}

// ParseAgent strictly decodes and validates an agent.yaml payload for tenant id.
func ParseAgent(id core.TenantID, data []byte) (Agent, error) {
	if !core.ValidTenantID(id) {
		return Agent{}, fmt.Errorf("%w: tenant", ErrInvalidID)
	}
	if err := CheckText(string(data)); err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: %w", err)
	}
	var f agentFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&f); err != nil && !errors.Is(err, io.EOF) {
		return Agent{}, fmt.Errorf("agent.yaml: %w", err)
	}
	var extra any
	if err := dec.Decode(&extra); !errors.Is(err, io.EOF) {
		return Agent{}, errors.New("agent.yaml: must contain exactly one document")
	}
	if f.Name == "" || len(f.Name) > 120 {
		return Agent{}, errors.New("agent.yaml: name is required (at most 120 bytes)")
	}
	if f.Timezone == "" {
		f.Timezone = "UTC"
	}
	if _, err := time.LoadLocation(f.Timezone); err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: invalid timezone %q", f.Timezone)
	}
	if len(f.Profiles) == 0 || len(f.Profiles) > maxProfiles {
		return Agent{}, fmt.Errorf("agent.yaml: between 1 and %d profiles required", maxProfiles)
	}
	if f.Language != "" && !languageTag.MatchString(f.Language) {
		return Agent{}, fmt.Errorf("agent.yaml: language %q must be a BCP-47 tag such as es-CO or en", f.Language)
	}
	a := Agent{Tenant: core.Tenant{ID: id, Name: f.Name, Timezone: f.Timezone, Lead: f.Lead, Plan: f.Plan},
		Language: f.Language, ReplyInCustomerLanguage: f.ReplyInCustomerLanguage}
	for pid, pf := range f.Profiles {
		p, err := buildProfile(id, pid, pf)
		if err != nil {
			return Agent{}, fmt.Errorf("agent.yaml: profile %q: %w", pid, err)
		}
		a.Profiles = append(a.Profiles, p)
	}
	sort.Slice(a.Profiles, func(i, j int) bool { return a.Profiles[i].ID < a.Profiles[j].ID })
	pay, err := buildPayments(f.Payments)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: payments: %w", err)
	}
	a.Payments = pay
	urg, err := buildUrgency(f.Urgency)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: urgency: %w", err)
	}
	a.Urgency = urg
	fu, err := buildFollowUp(f.FollowUp)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: followup: %w", err)
	}
	a.FollowUp = fu
	br, err := buildBriefing(f.Briefing)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: briefing: %w", err)
	}
	a.Briefing = br
	rv, err := buildReviews(f.Reviews)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: reviews: %w", err)
	}
	a.Reviews = rv
	an, err := buildAnalyst(f.Analyst)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: analyst: %w", err)
	}
	a.Analyst = an
	a.CatalogAutotag = buildCatalogAutotag(f.CatalogAutotag)
	vr, err := buildVoiceReplies(f.VoiceReplies)
	if err != nil {
		return Agent{}, fmt.Errorf("agent.yaml: voice_replies: %w", err)
	}
	a.VoiceReplies = vr
	return a, nil
}

func buildProfile(t core.TenantID, pid string, f profileFile) (core.Profile, error) {
	if !ValidID(pid) {
		return core.Profile{}, ErrInvalidID
	}
	kind := core.ProfileKind(f.Kind)
	switch kind {
	case core.ProfilePublic, core.ProfileCustomer, core.ProfileStaff, core.ProfileOwner:
	default:
		return core.Profile{}, fmt.Errorf("kind must be public, customer, staff or owner, got %q", f.Kind)
	}
	thinking := f.Thinking
	if thinking == "" {
		thinking = "off"
	}
	if !slices.Contains([]string{"off", "low", "medium", "high"}, thinking) {
		return core.Profile{}, fmt.Errorf("thinking must be off, low, medium or high, got %q", f.Thinking)
	}
	reserve := DefaultOwnerReservePercent
	if f.OwnerReservePercent != nil {
		reserve = *f.OwnerReservePercent
	}
	if reserve < 0 || reserve > 90 {
		return core.Profile{}, errors.New("owner_reserve_percent must be between 0 and 90")
	}
	lists := []struct {
		name string
		in   []string
		re   *regexp.Regexp
	}{
		{"tools", f.Tools, toolName}, {"collections", f.Collections, listName},
		{"channels", f.Channels, listName}, {"models", f.Models, modelRef}, {"approvers", f.Approvers, listName},
	}
	for _, l := range lists {
		if len(l.in) > maxList {
			return core.Profile{}, fmt.Errorf("%s: more than %d entries", l.name, maxList)
		}
		for _, v := range l.in {
			if !l.re.MatchString(v) {
				return core.Profile{}, fmt.Errorf("%s: invalid entry %q", l.name, v)
			}
		}
	}
	approvers := make([]core.PrincipalID, len(f.Approvers))
	for i, a := range f.Approvers {
		approvers[i] = core.PrincipalID(a)
	}
	return core.Profile{
		ID: core.ProfileID(pid), TenantID: t, Kind: kind,
		Tools: slices.Clone(f.Tools), Collections: slices.Clone(f.Collections),
		Channels: slices.Clone(f.Channels), Models: slices.Clone(f.Models), Approvers: approvers,
		OwnerReservePercent: reserve, Grounding: f.Grounding, Thinking: thinking,
		UnattendedSearch: f.UnattendedSearch,
	}, nil
}
