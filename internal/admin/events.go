package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	eventsPattern    = "GET /v1/events"
	defaultHeartbeat = 15 * time.Second
	streamWriteLimit = 10 * time.Second
)

func kindSet(kinds ...string) map[string]struct{} {
	m := make(map[string]struct{}, len(kinds))
	for _, k := range kinds {
		m[k] = struct{}{}
	}
	return m
}

// Kind allow-lists per role. Studio sees every kind; the others are explicit
// lists so a kind added later is invisible to them until someone opts it in.
var (
	leadEventKinds = kindSet(bus.AgentStatus, bus.ChannelDegraded, bus.BudgetWarning)
	// A client never sees policy.denied, turn_done or turn_failed.
	clientEventKinds = kindSet(bus.MessageInbound, bus.MessageOutbound, bus.ApprovalPending, bus.ApprovalResolved,
		bus.AgentStatus, bus.BudgetWarning, bus.ChannelDegraded, bus.HandoffStarted, bus.HandoffMessage,
		bus.HandoffAssigned, bus.HandoffReleased, bus.MessageEcho, bus.PaymentReview, bus.PaymentPriority, bus.CustomerPriority,
		bus.OrderCreated, bus.OrderStatus, bus.AppointmentRequested)
)

// handleStream registers a streaming route behind the same authorize path as
// the JSON routes.
func (s *Server) handleStream(pattern, roles string, fn func(http.ResponseWriter, *http.Request, Principal)) {
	s.routeRoles[pattern] = roles
	s.routeScopes[pattern] = requiredScope(pattern)
	hasAgentParam := strings.Contains(pattern, "{agent}")
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		p, ok := s.authorize(w, r, pattern, roles, hasAgentParam)
		if !ok {
			return
		}
		if err := readRequestBody(w, r, maxBodyBytes); err != nil {
			code, msg := classifyError(err)
			s.auditDecision(r.Context(), p, pattern, r.URL.Path, code)
			writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		fn(w, r.WithContext(context.WithValue(r.Context(), principalKey{}, p)), p)
	})
}

// CloseStreams ends every open event stream and refuses new ones. Call it
// before http.Server.Shutdown, which would otherwise wait for them.
func (s *Server) CloseStreams() {
	if s.hub != nil {
		s.hub.Close()
	}
}

// EventHiddenFor reports whether an event of kind must not reach a principal of
// role for agent even though the role may see the kind in general: budget
// thresholds reveal cost, so a client on a studio_hosted plan never gets them.
func (s *Server) EventHiddenFor(agent, role, kind string) bool {
	return role == RoleClient && kind == bus.BudgetWarning && !s.tenantPlan(core.TenantID(agent)).ClientManagesKeys()
}

func without(kinds map[string]struct{}, drop string) map[string]struct{} {
	out := make(map[string]struct{}, len(kinds))
	for k := range kinds {
		if k != drop {
			out[k] = struct{}{}
		}
	}
	return out
}

func kindsForRole(role string) map[string]struct{} {
	switch role {
	case RoleLead:
		return leadEventKinds
	case RoleClient:
		return clientEventKinds
	}
	return nil // studio sees every kind
}

// EventKindVisible reports whether a principal of role may see kind on the
// event stream. Push uses it so a notification never reveals an event the
// stream would hide.
func EventKindVisible(role, kind string) bool {
	kinds := kindsForRole(role)
	if kinds == nil {
		return role == RoleStudio
	}
	_, ok := kinds[kind]
	return ok
}

// eventFilter derives the stream filter from the principal. The tenant of a
// tenant-scoped token always comes from the token, never from the query.
func eventFilter(p Principal, agent string) (events.Filter, int) {
	// A device is capped by its id, so refreshing its token cannot add streams.
	f := events.Filter{Owner: p.TokenID, Kinds: kindsForRole(p.Role)}
	if p.Scope == ScopeTenant {
		if p.TenantID == "" {
			return f, http.StatusForbidden // fail closed: an empty tenant would mean "all"
		}
		if agent != "" && agent != string(p.TenantID) {
			return f, http.StatusNotFound
		}
		f.Tenant = p.TenantID
		return f, 0
	}
	if agent != "" {
		if !config.ValidID(agent) {
			return f, http.StatusNotFound
		}
		f.Tenant = core.TenantID(agent)
	}
	return f, 0
}

type eventJSON struct {
	ID           string `json:"id,omitempty"`
	Kind         string `json:"kind"`
	Agent        string `json:"agent,omitempty"`
	Profile      string `json:"profile,omitempty"`
	Channel      string `json:"channel,omitempty"`
	Account      string `json:"account,omitempty"`
	Conversation string `json:"conversation,omitempty"`
	Reason       string `json:"reason,omitempty"`
	Ref          string `json:"ref,omitempty"`
	At           string `json:"at"`
}

// encodeEvent renders one SSE frame for p's role. Leads get no conversation or
// ref. Synthetic stream kinds carry no id so they never move Last-Event-ID.
func encodeEvent(p Principal, e events.Event) []byte {
	j := eventJSON{
		ID: e.ID, Kind: e.Kind, Agent: string(e.Tenant), Profile: string(e.Profile),
		Channel: e.Channel, Account: e.Account, Conversation: e.Conversation,
		Reason: e.Reason, Ref: e.Ref, At: e.At.UTC().Format(time.RFC3339),
	}
	if p.Role == RoleLead {
		j.Conversation = ""
		if e.Kind != events.StreamGap || e.ID != "" {
			j.Ref = ""
		}
	}
	data, _ := json.Marshal(j) // fixed struct of strings cannot fail
	var b strings.Builder
	if e.ID != "" {
		b.WriteString("id: " + e.ID + "\n")
	}
	b.WriteString("event: " + e.Kind + "\n")
	b.WriteString("data: ")
	b.Write(data)
	b.WriteString("\n\n")
	return []byte(b.String())
}

func (s *Server) handleEvents(w http.ResponseWriter, r *http.Request, p Principal) {
	if s.hub == nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event stream unavailable"})
		return
	}
	filter, code := eventFilter(p, r.URL.Query().Get("agent"))
	if code == 0 && s.EventHiddenFor(string(p.TenantID), p.Role, bus.BudgetWarning) {
		filter.Kinds = without(filter.Kinds, bus.BudgetWarning)
	}
	switch code {
	case http.StatusNotFound:
		s.auditDecision(r.Context(), p, eventsPattern, r.URL.Path, code)
		writeJSON(w, code, map[string]string{"error": "not found"})
		return
	case http.StatusForbidden:
		s.auditDecision(r.Context(), p, eventsPattern, r.URL.Path, code)
		writeJSON(w, code, map[string]string{"error": "forbidden"})
		return
	}
	sub, err := s.hub.Subscribe(filter, r.Header.Get("Last-Event-ID"))
	switch {
	case errors.Is(err, events.ErrTooManyStreams), errors.Is(err, events.ErrTooManyOwnerStreams):
		s.auditDecision(r.Context(), p, eventsPattern, r.URL.Path, http.StatusTooManyRequests)
		w.Header().Set("Retry-After", "5")
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many event streams"})
		return
	case err != nil:
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "event stream unavailable"})
		return
	}
	defer sub.Close()

	// The server's ReadTimeout would kill a long-lived stream and a write
	// deadline per frame bounds a client that stops reading. Unsupported
	// writers (test recorders) simply have no deadlines.
	rc := http.NewResponseController(w)
	_ = rc.SetReadDeadline(time.Time{})
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-store")
	h.Set("X-Accel-Buffering", "no")
	h.Set("X-Content-Type-Options", "nosniff")
	write := func(b []byte) error {
		_ = rc.SetWriteDeadline(time.Now().Add(streamWriteLimit))
		if _, err := w.Write(b); err != nil {
			return err
		}
		return rc.Flush()
	}
	w.WriteHeader(http.StatusOK)
	if write([]byte("retry: 3000\n: connected\n\n")) != nil {
		return
	}
	s.auditDecision(r.Context(), p, eventsPattern, "/v1/events open", http.StatusOK)
	reason := "client"
	defer func() { s.auditDecision(r.Context(), p, eventsPattern, "/v1/events close:"+reason, http.StatusOK) }()

	beat := s.eventsHeartbeat
	if beat <= 0 {
		beat = defaultHeartbeat
	}
	nextBeat := time.Now().Add(beat)
	for {
		ctx, cancel := context.WithDeadline(r.Context(), nextBeat)
		e, err := sub.Next(ctx)
		cancel()
		switch {
		case err == nil:
			// A plan can change while the stream is open: re-check the one kind that
			// depends on it for every frame, replayed ones included.
			if e.Kind == bus.BudgetWarning && s.EventHiddenFor(string(p.TenantID), p.Role, e.Kind) {
				continue
			}
			if write(encodeEvent(p, e)) != nil {
				reason = "write_error"
				return
			}
			// A busy stream never idles into the heartbeat branch, so check the
			// credential on the same cadence here.
			if !time.Now().Before(nextBeat) {
				if !s.tokenStillValid(r.Context(), p) {
					reason = "revoked"
					return
				}
				nextBeat = time.Now().Add(beat)
			}
		case r.Context().Err() != nil:
			return
		case errors.Is(err, events.ErrClosed):
			reason = "shutdown"
			return
		case errors.Is(err, context.DeadlineExceeded):
			if !s.tokenStillValid(r.Context(), p) {
				reason = "revoked"
				return
			}
			if write([]byte(": hb\n\n")) != nil {
				reason = "write_error"
				return
			}
			nextBeat = time.Now().Add(beat)
		default:
			reason = "error"
			return
		}
	}
}

// tokenStillValid re-reads the token by id. Revocation, a lookup failure or a
// changed role or scope all end the stream (fail closed).
func (s *Server) tokenStillValid(ctx context.Context, p Principal) bool {
	if p.IsDevice() {
		cur, ok, err := s.devices.AuthenticateByID(ctx, p.DeviceTokenID)
		return err == nil && ok && cur.DeviceID == p.DeviceID && string(cur.Role) == p.Role && string(cur.Scope) == p.Scope &&
			cur.TenantID == string(p.TenantID) && slices.Contains(cur.Scopes, devices.ScopeEvents)
	}
	cur, ok, err := AuthenticateByID(ctx, s.engineDB, p.TokenID)
	return err == nil && ok && cur.Role == p.Role && cur.Scope == p.Scope && cur.TenantID == p.TenantID
}

// publishApprovalResolved announces an approval decision taken through the
// admin API. It carries no content.
func (s *Server) publishApprovalResolved(tid core.TenantID, approvalID string, approved bool) {
	src, ok := s.opts.Engine.(interface{ Events() *bus.Events })
	if !ok || src.Events() == nil {
		return
	}
	reason := "denied"
	if approved {
		reason = "approved"
	}
	src.Events().Publish(bus.Event{Kind: bus.ApprovalResolved, Identity: core.Identity{Tenant: tid}, Reason: reason, Ref: approvalID})
}
