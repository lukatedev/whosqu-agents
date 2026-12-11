package admin

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/internal/svgsafe"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const errKeysManagedByProvider = "keys are managed by the provider"

// tenantPlan resolves the tenant's plan spec. Any failure (no catalog, no
// agent, unknown plan name) returns the zero spec, which fails closed: it
// behaves as studio_hosted and lets a client edit nothing.
func (s *Server) tenantPlan(tid core.TenantID) ext.PlanSpec {
	if s.opts.Plans == nil {
		return ext.PlanSpec{}
	}
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		return ext.PlanSpec{}
	}
	spec, ok := s.opts.Plans.Get(a.Tenant.Plan)
	if !ok {
		return ext.PlanSpec{}
	}
	return spec
}

// billingModeName is the effective mode: anything but exactly byok is studio_hosted.
func billingModeName(spec ext.PlanSpec) string {
	if spec.ClientManagesKeys() {
		return string(ext.BillingBYOK)
	}
	return string(ext.BillingStudioHosted)
}

func isClient(r *http.Request) bool { return principalFrom(r).Role == RoleClient }

// hideCosts reports whether this caller must not see costs, tokens, models or keys.
func (s *Server) hideCosts(r *http.Request, tid core.TenantID) bool {
	return isClient(r) && !s.tenantPlan(tid).ClientManagesKeys()
}

// requireKeyAccess is the first check of every key route: a client may touch
// keys only on a byok plan. It runs before any verifier, vault or lock work.
func (s *Server) requireKeyAccess(r *http.Request, tid core.TenantID) error {
	if s.hideCosts(r, tid) {
		return errStatus(http.StatusForbidden, errKeysManagedByProvider)
	}
	return nil
}

// ---- client settings ----

type clientSettingsView struct {
	BillingMode string                     `json:"billing_mode"`
	Editable    []string                   `json:"editable"`
	Settings    map[string]json.RawMessage `json:"settings"`
}

func (s *Server) storedBusiness(tid core.TenantID) (config.Business, error) {
	biz, err := s.opts.Home.Business(tid)
	if errors.Is(err, fs.ErrNotExist) {
		return config.DefaultBusiness(), nil
	}
	return biz, err
}

// businessKeys splits a Business into its JSON keys.
func businessKeys(b config.Business) (map[string]json.RawMessage, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return nil, err
	}
	var m map[string]json.RawMessage
	return m, json.Unmarshal(raw, &m)
}

// editableSettings is what the caller may edit: the plan list for a client
// (restricted to the whitelist), the whole whitelist for studio.
func editableSettings(r *http.Request, spec ext.PlanSpec) []string {
	out := []string{}
	for _, k := range config.ClientSettingKeys() {
		if !isClient(r) || spec.ClientMayEdit(k) {
			out = append(out, k)
		}
	}
	return out
}

func (s *Server) clientSettingsView(r *http.Request, tid core.TenantID, biz config.Business) (clientSettingsView, error) {
	all, err := businessKeys(biz)
	if err != nil {
		return clientSettingsView{}, err
	}
	spec := s.tenantPlan(tid)
	settings := make(map[string]json.RawMessage, len(config.ClientSettingKeys()))
	for _, k := range config.ClientSettingKeys() {
		settings[k] = all[k]
	}
	return clientSettingsView{BillingMode: billingModeName(spec), Editable: editableSettings(r, spec), Settings: settings}, nil
}

func (s *Server) handleGetClientSettings(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	biz, err := s.storedBusiness(tid)
	if err != nil {
		return nil, err
	}
	return s.clientSettingsView(r, tid, biz)
}

func (s *Server) handlePutClientSettings(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body struct {
		Settings map[string]json.RawMessage `json:"settings"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if len(body.Settings) == 0 {
		return nil, errStatus(http.StatusBadRequest, "settings is required")
	}
	for k := range body.Settings {
		if !config.IsClientSettingKey(k) {
			return nil, errStatus(http.StatusBadRequest, "unknown setting: "+k)
		}
	}
	if isClient(r) {
		spec := s.tenantPlan(tid)
		for _, k := range config.ClientSettingKeys() { // stable order
			if _, ok := body.Settings[k]; ok && !spec.ClientMayEdit(k) {
				return nil, errStatus(http.StatusForbidden, "setting not allowed by plan: "+k)
			}
		}
	}
	cur, err := s.storedBusiness(tid)
	if err != nil {
		return nil, err
	}
	merged, err := businessKeys(cur)
	if err != nil {
		return nil, err
	}
	for k, v := range body.Settings {
		merged[k] = v
	}
	raw, err := json.Marshal(merged)
	if err != nil {
		return nil, err
	}
	var next config.Business
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&next); err != nil {
		return nil, errStatus(http.StatusBadRequest, "invalid setting value: "+err.Error())
	}
	if err := next.Validate(); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := s.saveBusiness(tid, next); err != nil {
		return nil, err
	}
	view, err := s.clientSettingsView(r, tid, next)
	if err != nil {
		return nil, err
	}
	if message := s.reloadSaved(r, tid); message != "" {
		return struct {
			clientSettingsView
			ReloadError string `json:"reload_error"`
		}{view, message}, nil
	}
	return view, nil
}

func (s *Server) saveBusiness(tid core.TenantID, biz config.Business) error {
	data, err := json.MarshalIndent(biz, "", "  ")
	if err != nil {
		return err
	}
	return writeTenantFileAtomic(s.opts.Home, tid, "business.json", data)
}

// checkClientBusinessWrite returns 403 when next changes, against the stored
// business, any field the client's plan does not allow.
func (s *Server) checkClientBusinessWrite(tid core.TenantID, next config.Business) error {
	cur, err := s.storedBusiness(tid)
	if err != nil {
		return err
	}
	_ = cur.Validate() // normalise like next; an invalid stored file only widens the diff
	a, err := businessKeys(cur)
	if err != nil {
		return err
	}
	b, err := businessKeys(next)
	if err != nil {
		return err
	}
	spec := s.tenantPlan(tid)
	for _, k := range config.ClientSettingKeys() {
		if !bytes.Equal(a[k], b[k]) && !spec.ClientMayEdit(k) {
			return errStatus(http.StatusForbidden, "setting not allowed by plan: "+k)
		}
	}
	return nil
}

// ---- usage for clients on studio_hosted ----

// clientUsageSummary is the only usage a studio_hosted client sees: request
// counts against the plan limit, never costs, tokens or models.
func (s *Server) clientUsageSummary(r *http.Request, tid core.TenantID, spec ext.PlanSpec) (any, error) {
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	zone, err := time.LoadLocation(a.Tenant.Timezone)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	limit := spec.DailyAIRequests
	if limit < 0 {
		limit = 0
	}
	used := 0
	if limit > 0 {
		db, rel, err := s.openTenantDB(r.Context(), tid)
		if err != nil {
			return nil, err
		}
		defer rel()
		if used, err = plan.UsedAIRequests(r.Context(), db, zone, now); err != nil {
			return nil, err
		}
	} else if err := s.engineDB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(requests),0) FROM usage_rollup
		WHERE tenant_id = ? AND day = ?`, string(tid), plan.DayKey(zone, now)).Scan(&used); err != nil {
		return nil, err
	}
	percent := 0
	if limit > 0 {
		percent = min(100, max(0, used*100/limit))
	}
	return map[string]any{
		"billing_mode":   billingModeName(spec),
		"requests_used":  used,
		"requests_limit": limit,
		"usage_percent":  percent,
	}, nil
}

// clientCloudUsage is the cost-free view of Cloud API usage for a studio_hosted client.
type clientCloudUsage struct {
	Account          string `json:"account,omitempty"`
	PhoneNumberID    string `json:"phone_number_id,omitempty"`
	Month            string `json:"month"`
	Timezone         string `json:"timezone"`
	ServiceMessages  int    `json:"service_messages"`
	TemplateMessages int    `json:"template_messages"`
}

// ---- profiles ----

// ProfileView is the frozen studio JSON of one profile.
type ProfileView struct {
	ID                  string   `json:"id"`
	Kind                string   `json:"kind"`
	Tools               []string `json:"tools"`
	Collections         []string `json:"collections"`
	Channels            []string `json:"channels"`
	Models              []string `json:"models"`
	Approvers           []string `json:"approvers"`
	OwnerReservePercent int      `json:"owner_reserve_percent"`
	Grounding           bool     `json:"grounding"`
	Thinking            string   `json:"thinking"`
	UnattendedSearch    bool     `json:"unattended_search"`
}

// ClientProfileView is the frozen client JSON of one profile: no tool names,
// collections, models or approvers.
type ClientProfileView struct {
	ID               string   `json:"id"`
	Kind             string   `json:"kind"`
	Channels         []string `json:"channels"`
	ToolCount        int      `json:"tool_count"`
	Grounding        bool     `json:"grounding"`
	UnattendedSearch bool     `json:"unattended_search"`
}

func strs[T ~string](in []T) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		out = append(out, string(v))
	}
	return out
}

func (s *Server) handleListProfiles(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, core.ErrNotFound
		}
		return nil, err
	}
	if isClient(r) {
		out := make([]ClientProfileView, 0, len(a.Profiles))
		for _, p := range a.Profiles {
			out = append(out, ClientProfileView{ID: string(p.ID), Kind: string(p.Kind), Channels: strs(p.Channels),
				ToolCount: len(p.Tools), Grounding: p.Grounding, UnattendedSearch: p.UnattendedSearch})
		}
		return map[string]any{"profiles": out}, nil
	}
	out := make([]ProfileView, 0, len(a.Profiles))
	for _, p := range a.Profiles {
		out = append(out, ProfileView{ID: string(p.ID), Kind: string(p.Kind), Tools: strs(p.Tools),
			Collections: strs(p.Collections), Channels: strs(p.Channels), Models: strs(p.Models),
			Approvers: strs(p.Approvers), OwnerReservePercent: p.OwnerReservePercent, Grounding: p.Grounding,
			Thinking: p.Thinking, UnattendedSearch: p.UnattendedSearch})
	}
	return map[string]any{"profiles": out}, nil
}

// ---- branding ----

type brandingView struct {
	BrandName            string `json:"brand_name"`
	LogoText             string `json:"logo_text"`
	AccentColor          string `json:"accent_color"`
	SecondaryAccentColor string `json:"secondary_accent_color"`
	SupportURL           string `json:"support_url"`
	Notice               string `json:"notice"`
	LogoSVG              string `json:"logo_svg"`
}

func (s *Server) handleBranding(r *http.Request) (any, error) {
	br := s.opts.Branding
	theme := br.PanelTheme()
	v := brandingView{
		BrandName:   br.BrandName(),
		LogoText:    theme.LogoText,
		AccentColor: svgsafe.Color(theme.AccentColor),
		SupportURL:  svgsafe.HTTPSURL(theme.SupportURL),
		Notice:      br.DefaultNotice(r.URL.Query().Get("lang")),
		LogoSVG:     svgsafe.FallbackMark,
	}
	if rb, ok := br.(ext.RichBrandingProvider); ok {
		rt := rb.RichPanelTheme()
		if c := svgsafe.Color(rt.AccentColor); c != "" {
			v.AccentColor = c
		}
		v.SecondaryAccentColor = svgsafe.Color(rt.SecondaryAccentColor)
		v.LogoSVG = svgsafe.Or(rt.LogoSVG)
	}
	return v, nil
}
