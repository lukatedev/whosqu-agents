package admin

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/channels/cloudapi"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func (s *Server) openTenantDB(ctx context.Context, tid core.TenantID) (*sql.DB, func(), error) {
	if s.opts.Engine == nil || s.opts.Engine.Store() == nil {
		return nil, nil, errStatus(http.StatusServiceUnavailable, "store unavailable")
	}
	return s.opts.Engine.Store().Tenant(ctx, tid)
}

func (s *Server) handlePauseAgent(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	p := principalFrom(r)
	if err := s.opts.Engine.SetTenantPause(r.Context(), tid, p.Role, true); err != nil {
		return nil, err
	}
	return map[string]bool{"paused": true}, nil
}

func (s *Server) handleResumeAgent(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	p := principalFrom(r)
	if err := s.opts.Engine.SetTenantPause(r.Context(), tid, p.Role, false); err != nil {
		return nil, err
	}
	return map[string]bool{"paused": false}, nil
}

func (s *Server) handleGetBusiness(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	biz, err := s.opts.Home.Business(tid)
	if errors.Is(err, fs.ErrNotExist) {
		return config.DefaultBusiness(), nil
	}
	if err != nil {
		return nil, err
	}
	return biz, nil
}

func (s *Server) handlePutBusiness(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var biz config.Business
	if err := decodeJSON(r, &biz); err != nil {
		return nil, err
	}
	if err := biz.Validate(); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	// A client may only change the fields its plan allows.
	if isClient(r) {
		if err := s.checkClientBusinessWrite(tid, biz); err != nil {
			return nil, err
		}
	}
	if err := s.saveBusiness(tid, biz); err != nil {
		return nil, err
	}
	if message := s.reloadSaved(r, tid); message != "" {
		return struct {
			config.Business
			ReloadError string `json:"reload_error"`
		}{biz, message}, nil
	}
	return biz, nil
}

func (s *Server) handleLogs(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	limit := 50
	if raw := r.URL.Query().Get("n"); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 && n <= 500 {
			limit = n
		}
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rows, err := db.QueryContext(r.Context(), `SELECT id, at, profile_id, COALESCE(principal_hmac, ''), stage, COALESCE(model, ''), COALESCE(tool, ''), decision, COALESCE(reason, ''), COALESCE(error, '')
		FROM audit_log ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type logEntry struct {
		ID            int64  `json:"id"`
		At            int64  `json:"at"`
		Profile       string `json:"profile"`
		PrincipalHMAC string `json:"principal_hmac,omitempty"`
		Stage         string `json:"stage"`
		Model         string `json:"model,omitempty"`
		Tool          string `json:"tool,omitempty"`
		Decision      string `json:"decision"`
		Reason        string `json:"reason,omitempty"`
		Error         string `json:"error,omitempty"`
	}
	out := []logEntry{}
	for rows.Next() {
		var e logEntry
		if err := rows.Scan(&e.ID, &e.At, &e.Profile, &e.PrincipalHMAC, &e.Stage, &e.Model, &e.Tool, &e.Decision, &e.Reason, &e.Error); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return map[string]any{"logs": out}, rows.Err()
}

func (s *Server) handleUsage(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	spec := s.tenantPlan(tid)
	if isClient(r) && !spec.ClientManagesKeys() {
		return s.clientUsageSummary(r, tid, spec)
	}
	days := 30
	if raw := r.URL.Query().Get("days"); raw != "" {
		if d, err := strconv.Atoi(raw); err == nil && d > 0 && d <= 365 {
			days = d
		}
	}
	since := time.Now().UTC().AddDate(0, 0, -days).Format(time.DateOnly)
	rows, err := s.engineDB.QueryContext(r.Context(), `SELECT day, model, requests, input_tokens, output_tokens, cost_micro_usd
		FROM usage_rollup WHERE tenant_id = ? AND day >= ? ORDER BY day DESC`, string(tid), since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type row struct {
		Day          string `json:"day"`
		Model        string `json:"model"`
		Requests     int    `json:"requests"`
		InputTokens  int    `json:"input_tokens"`
		OutputTokens int    `json:"output_tokens"`
		CostMicroUSD int64  `json:"cost_micro_usd"`
	}
	out := []row{}
	for rows.Next() {
		var u row
		if err := rows.Scan(&u.Day, &u.Model, &u.Requests, &u.InputTokens, &u.OutputTokens, &u.CostMicroUSD); err != nil {
			return nil, err
		}
		out = append(out, u)
	}
	return map[string]any{"billing_mode": billingModeName(spec), "usage": out}, rows.Err()
}

func (s *Server) handleCloudAPIUsage(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	a, err := s.opts.Home.LoadAgent(tid)
	if err != nil {
		return nil, core.ErrNotFound
	}
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	var specs []cloudapi.UsageSpec
	for _, ch := range rc.Channels {
		if ch.Type == cloudapi.Kind {
			pid, _ := ch.Options["phone_number_id"].(string)
			strOpts := map[string]string{}
			for k, v := range ch.Options {
				if sv, ok := v.(string); ok {
					strOpts[k] = sv
				}
			}
			specs = append(specs, cloudapi.UsageSpec{Account: ch.Account, PhoneNumberID: pid, Options: strOpts})
		}
	}
	months := 2
	if raw := r.URL.Query().Get("months"); raw != "" {
		if m, err := strconv.Atoi(raw); err == nil && m > 0 && m <= 24 {
			months = m
		}
	}
	usage, err := cloudapi.Usage(r.Context(), specs, a.Tenant.Timezone, db, months, time.Now().UTC())
	if err != nil {
		return nil, err
	}
	if s.hideCosts(r, tid) {
		out := make([]clientCloudUsage, 0, len(usage))
		for _, u := range usage {
			out = append(out, clientCloudUsage{Account: u.Account, PhoneNumberID: u.PhoneNumberID, Month: u.Month,
				Timezone: u.Timezone, ServiceMessages: u.ServiceMessages, TemplateMessages: u.TemplateMessages})
		}
		return map[string]any{"cloudapi": out}, nil
	}
	return map[string]any{"cloudapi": usage}, nil
}

func (s *Server) handleReport(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	month := r.URL.Query().Get("month")
	if month == "" {
		month = time.Now().UTC().Format("2006-01")
	}
	var reqs int
	var cost int64
	err := s.engineDB.QueryRowContext(r.Context(), `SELECT COALESCE(SUM(requests),0), COALESCE(SUM(cost_micro_usd),0)
		FROM usage_rollup WHERE tenant_id = ? AND day LIKE ?`, string(tid), month+"-%").Scan(&reqs, &cost)
	if err != nil {
		return nil, err
	}
	if s.hideCosts(r, tid) {
		return map[string]any{"agent": string(tid), "month": month, "requests": reqs}, nil
	}
	return map[string]any{"agent": string(tid), "month": month, "requests": reqs, "cost_micro_usd": cost}, nil
}

func (s *Server) handleGetBudget(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	return rc.Budget, nil
}

// handlePutBudget is studio-unscoped ONLY (D6) and rejects negative/unlimited values.
func (s *Server) handlePutBudget(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	unlock, err := s.lockTenant(tid)
	if err != nil {
		return nil, err
	}
	defer unlock()
	var body engine.BudgetSpec
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.DailyUSD < 0 || body.MonthlyUSD < 0 || body.DailyTokens < 0 || body.MonthlyTokens < 0 {
		return nil, errStatus(http.StatusBadRequest, "budget values cannot be negative")
	}
	rc, err := engine.LoadRuntime(s.opts.Home, tid)
	if err != nil {
		return nil, err
	}
	rc.Budget = body
	if err := rc.Validate(); err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	if err := saveRuntimeYAML(s.opts.Home, tid, rc); err != nil {
		return nil, err
	}
	if message := s.reloadSaved(r, tid); message != "" {
		return struct {
			engine.BudgetSpec
			ReloadError string `json:"reload_error"`
		}{rc.Budget, message}, nil
	}
	return rc.Budget, nil
}

func (s *Server) handleListSupport(r *http.Request) (any, error) {
	if s.opts.Engine == nil {
		return map[string]any{"requests": []any{}}, nil
	}
	list, err := s.opts.Engine.ListSupportRequests(r.Context(), r.URL.Query().Get("status"))
	if err != nil {
		return nil, err
	}
	return map[string]any{"requests": list}, nil
}

func (s *Server) handleDoneSupport(r *http.Request) (any, error) {
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	if err := s.opts.Engine.CompleteSupportRequest(r.Context(), r.PathValue("request")); err != nil {
		return nil, err
	}
	return map[string]bool{"done": true}, nil
}

func (s *Server) handleSendTemplate(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	var body struct {
		Account    string   `json:"account"`
		ChatID     string   `json:"chat_id"`
		Key        string   `json:"key"`
		Name       string   `json:"name"`
		Language   string   `json:"language"`
		Parameters []string `json:"parameters"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	key, err := s.opts.Engine.EnqueueTemplate(r.Context(), tid, body.Account, body.ChatID, body.Key, core.Template{
		Name:       body.Name,
		Language:   body.Language,
		Parameters: body.Parameters,
	})
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	return map[string]string{"key": key}, nil
}

func (s *Server) handleTemplateStatus(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	key := r.PathValue("key")
	// Reject arbitrary outbox keys without the "template:" prefix!
	if !strings.HasPrefix(key, engine.TemplateKeyPrefix) {
		return nil, errStatus(http.StatusBadRequest, "template key must start with template:")
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	return engine.TemplateState(r.Context(), db, key)
}

func (s *Server) handleListApprovals(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	// Listing is read-only: the admin API holds no approver rights here.
	h, err := hitl.New(hitl.Config{
		DB:     db,
		Tenant: tid,
		IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) {
			return false, nil
		},
	})
	if err != nil {
		return nil, err
	}
	list, err := h.Pending(r.Context())
	if err != nil {
		return nil, err
	}
	out := make([]approvalJSON, 0, len(list))
	client := principalFrom(r).Role == RoleClient
	for _, a := range list {
		if client {
			a = redactApprovalForClient(a)
		}
		view, err := approvalView(r.Context(), db, a)
		if err != nil {
			return nil, err
		}
		out = append(out, view)
	}
	return map[string]any{"approvals": out}, nil
}

func (s *Server) handleDecideApproval(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	aid := r.PathValue("approval")
	p := principalFrom(r)
	// Admin tokens carry no bound chat principal, so there is no router approver
	// to check. Only operator-level (unscoped studio) tokens may decide; tenant
	// tokens are read-only here.
	if !p.IsUnscopedStudio() {
		return nil, errStatus(http.StatusForbidden, "only an unscoped studio token may decide approvals")
	}
	var body struct {
		Approve bool `json:"approve"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	h, err := hitl.New(hitl.Config{
		DB:     db,
		Tenant: tid,
		IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) {
			return true, nil // the unscoped-studio check above is the authorization
		},
		// No IsOwner: execution approvals are never decided through the admin API.
	})
	if err != nil {
		return nil, err
	}
	pending, err := h.Get(r.Context(), aid)
	if errors.Is(err, hitl.ErrNotFound) {
		return nil, errStatus(http.StatusNotFound, err.Error())
	}
	if err != nil {
		return nil, err
	}
	if pending.Request.Execution {
		return nil, errStatus(http.StatusForbidden, "execution approvals can only be decided by the owner in a direct chat")
	}
	app, err := h.Decide(r.Context(), aid, core.PrincipalID("admin:"+p.TokenID), core.OriginDirect, body.Approve)
	// A decision can commit before a readback error, and an expired approval
	// can be updated while Decide returns ErrExpired. Wake after either result.
	s.opts.Engine.NotifyTenantWork(tid)
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	s.publishApprovalResolved(tid, aid, app.State == "approved")
	return approvalView(r.Context(), db, app)
}

func (s *Server) handleListConversations(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rows, err := db.QueryContext(r.Context(), `SELECT id, channel, account, chat_id, group_id, profile_id, principal_id, last_activity_at
		FROM conversations ORDER BY last_activity_at DESC LIMIT 100`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type conv struct {
		ID           string `json:"id"`
		Channel      string `json:"channel"`
		Account      string `json:"account"`
		ChatID       string `json:"chat_id"`
		GroupID      string `json:"group_id,omitempty"`
		ProfileID    string `json:"profile_id"`
		PrincipalID  string `json:"principal_id,omitempty"`
		LastActivity int64  `json:"last_activity_at"`
	}
	out := []conv{}
	for rows.Next() {
		var c conv
		if err := rows.Scan(&c.ID, &c.Channel, &c.Account, &c.ChatID, &c.GroupID, &c.ProfileID, &c.PrincipalID, &c.LastActivity); err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return map[string]any{"conversations": out}, rows.Err()
}

func (s *Server) handleConversationMessages(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	convID := r.PathValue("conversation")
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	rows, err := db.QueryContext(r.Context(), `SELECT id, role, parts_json, created_at FROM messages
		WHERE conversation_id = ? ORDER BY seq ASC LIMIT 200`, convID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	type msg struct {
		ID        string          `json:"id"`
		Role      string          `json:"role"`
		Parts     json.RawMessage `json:"parts"`
		CreatedAt int64           `json:"created_at"`
	}
	out := []msg{}
	for rows.Next() {
		var m msg
		var raw string
		if err := rows.Scan(&m.ID, &m.Role, &raw, &m.CreatedAt); err != nil {
			return nil, err
		}
		parts, err := messagePartsJSON(json.RawMessage(raw))
		if err != nil {
			return nil, err
		}
		m.Parts = parts
		out = append(out, m)
	}
	return map[string]any{"messages": out}, rows.Err()
}

// handoffRouter is implemented by the engine: where human replies leave in the
// tenant's WhatsApp topology.
type handoffRouter interface {
	HandoffRoute(core.TenantID) handoff.Route
}

// publishHandoff announces a handoff transition on the engine's event bus when
// the engine has one. Events carry no content.
func (s *Server) publishHandoff(kind string, id core.Identity, conv core.ConversationID, reason string) {
	src, ok := s.opts.Engine.(interface{ Events() *bus.Events })
	if !ok || src.Events() == nil {
		return
	}
	src.Events().Publish(bus.Event{Kind: kind, Identity: id, Conversation: string(conv), Reason: reason})
}

func (s *Server) handleListHandoffs(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	al, err := audit.New(db, tid, audit.Redact)
	if err != nil {
		return nil, err
	}
	hd, err := handoff.New(db, tid, al)
	if err != nil {
		return nil, err
	}
	list, err := hd.List(r.Context())
	if err != nil {
		return nil, err
	}
	return map[string]any{"handoffs": list}, nil
}

func (s *Server) handleStartHandoff(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	convID := core.ConversationID(r.PathValue("conversation"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	al, err := audit.New(db, tid, audit.Redact)
	if err != nil {
		return nil, err
	}
	hd, err := handoff.New(db, tid, al)
	if err != nil {
		return nil, err
	}
	p := principalFrom(r)
	id := core.Identity{Tenant: tid, Profile: "admin", ProfileKind: core.ProfileOwner, Principal: core.PrincipalID("admin:" + p.TokenID), Trust: core.TrustOwner, Origin: core.OriginAdmin}
	started, err := hd.Start(r.Context(), id, convID, handoff.Operator, "admin takeover")
	if err != nil {
		return nil, err
	}
	if started {
		s.publishHandoff(bus.HandoffStarted, id, convID, "admin")
	}
	return map[string]bool{"started": started}, nil
}

func (s *Server) handleReplyHandoff(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	convID := core.ConversationID(r.PathValue("conversation"))
	var body struct {
		Text string `json:"text"`
		Key  string `json:"key"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	al, err := audit.New(db, tid, audit.Redact)
	if err != nil {
		return nil, err
	}
	hd, err := handoff.New(db, tid, al)
	if err != nil {
		return nil, err
	}
	if re, ok := s.opts.Engine.(handoffRouter); ok {
		hd.SetRoute(re.HandoffRoute(tid))
	}
	p := principalFrom(r)
	id := core.Identity{Tenant: tid, Profile: "admin", ProfileKind: core.ProfileOwner, Principal: core.PrincipalID("admin:" + p.TokenID), Trust: core.TrustOwner, Origin: core.OriginAdmin}
	if err := hd.Reply(r.Context(), id, convID, body.Text, body.Key, "admin reply"); err != nil {
		if errors.Is(err, handoff.ErrUnknownConversation) {
			return nil, err
		}
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	s.opts.Engine.NotifyTenantWork(tid)
	s.publishHandoff(bus.HandoffMessage, id, convID, "")
	return map[string]bool{"sent": true}, nil
}

func (s *Server) handleReleaseHandoff(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	convID := core.ConversationID(r.PathValue("conversation"))
	db, rel, err := s.openTenantDB(r.Context(), tid)
	if err != nil {
		return nil, err
	}
	defer rel()
	al, err := audit.New(db, tid, audit.Redact)
	if err != nil {
		return nil, err
	}
	hd, err := handoff.New(db, tid, al)
	if err != nil {
		return nil, err
	}
	p := principalFrom(r)
	id := core.Identity{Tenant: tid, Profile: "admin", ProfileKind: core.ProfileOwner, Principal: core.PrincipalID("admin:" + p.TokenID), Trust: core.TrustOwner, Origin: core.OriginAdmin}
	if err := hd.Release(r.Context(), id, convID, "admin release"); err != nil {
		return nil, err
	}
	s.publishHandoff(bus.HandoffReleased, id, convID, "admin")
	return map[string]bool{"released": true}, nil
}

// handleMintClientToken is studio-unscoped ONLY (D6).
func (s *Server) handleMintClientToken(r *http.Request) (any, error) {
	tid := r.PathValue("agent")
	var body struct {
		Name string `json:"name"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Name == "" {
		body.Name = "client-" + tid
	}
	rec, raw, err := CreateScopedToken(r.Context(), s.engineDB, body.Name, RoleClient, tid)
	if err != nil {
		return nil, errStatus(http.StatusBadRequest, err.Error())
	}
	return map[string]any{"record": rec, "token": raw}, nil
}

func (s *Server) handleAsk(r *http.Request) (any, error) {
	tid := core.TenantID(r.PathValue("agent"))
	if s.opts.Engine == nil {
		return nil, errStatus(http.StatusServiceUnavailable, "engine unavailable")
	}
	var body struct {
		Profile string `json:"profile"`
		Sender  string `json:"sender"`
		Message string `json:"message"`
	}
	if err := decodeJSON(r, &body); err != nil {
		return nil, err
	}
	if body.Profile == "" || strings.TrimSpace(body.Message) == "" {
		return nil, errStatus(http.StatusBadRequest, "profile and message are required")
	}
	return s.opts.Engine.Ask(r.Context(), tid, core.ProfileID(body.Profile), body.Sender, body.Message)
}

// Ensure router import is used for contact patches in subject.go.
var _ = router.ErrUnknownContact
