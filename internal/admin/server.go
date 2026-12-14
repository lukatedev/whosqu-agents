package admin

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/engine"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/internal/handoff"
	"github.com/lukatedev/whosqu-agents/internal/orders"
	"github.com/lukatedev/whosqu-agents/internal/payments"
	"github.com/lukatedev/whosqu-agents/internal/rag"
	"github.com/lukatedev/whosqu-agents/internal/secrets"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const maxBodyBytes = 1 << 20 // 1 MiB

// EngineAPI is the subset of *engine.Engine consumed by the Admin server.
type EngineAPI interface {
	Store() *store.LRU
	KnowledgeBase(context.Context, core.TenantID) (*rag.DB, []core.Profile, func(), error)
	Home() config.Home
	Subjects() *assemble.SubjectRegistry
	Health(ctx context.Context) engine.HealthReport
	ListTenants() []core.TenantID
	TenantSnapshot(id core.TenantID) (config.TenantConfig, engine.RuntimeConfig, bool)
	Reload(ctx context.Context, id core.TenantID) error
	RemoveAgent(ctx context.Context, id core.TenantID, cleanup ...func() error) error
	SetGlobalPause(ctx context.Context, paused bool) error
	GlobalPaused(ctx context.Context) (bool, error)
	TenantPauseState(ctx context.Context, id core.TenantID) (engine.PauseState, error)
	SetTenantPause(ctx context.Context, id core.TenantID, actorRole string, paused bool) error
	NotifyTenantWork(id core.TenantID)
	Ask(ctx context.Context, tenant core.TenantID, profile core.ProfileID, sender, text string) (engine.AskResult, error)
	EnqueueTemplate(ctx context.Context, tenant core.TenantID, account, chatID, key string, tpl core.Template) (string, error)
	StartCampaign(ctx context.Context, tenant core.TenantID, req engine.CampaignRequest) (engine.CampaignResult, error)
	ListSupportRequests(ctx context.Context, status string) ([]engine.SupportRequest, error)
	CompleteSupportRequest(ctx context.Context, requestID string) error
}

// KeyVerifier verifies a customer API key against a provider endpoint without
// holding any server lock and using an ephemeral redactor.
type KeyVerifier func(ctx context.Context, provider, key string) error

// Options configures the Admin API Server.
type Options struct {
	Home        config.Home
	EngineDB    *sql.DB // optional if Engine != nil
	Engine      EngineAPI
	Vaults      *secrets.Vaults
	Plans       ext.PlanCatalog
	KeyVerifier KeyVerifier
	Redact      func(string) string
	// ToolDef resolves a compiled tool definition for policy simulation. Optional: an
	// unknown tool simulates with the fail-closed zero definition.
	ToolDef func(tenant core.TenantID, name string) (core.ToolDef, bool)
	Log     *slog.Logger
	// Events feeds GET /v1/events. Optional: when nil the server builds a hub on
	// the engine's event bus if the engine has one, else the route answers 503.
	Events *events.Hub
	// Devices is the paired-device registry. Optional: New builds one on the
	// engine database when nil.
	Devices *devices.Store
	// PairLimiter bounds POST /v1/devices/pair (per source and globally, against
	// code guessing). Optional: a default is used when nil.
	PairLimiter *devices.AttemptLimiter
	// TokenLimiter bounds POST /v1/devices/token per source only: no global cap,
	// so a flood cannot block token refresh. Optional: a default is used when nil.
	TokenLimiter *devices.AttemptLimiter
	// PushMaster returns the 32-byte master key that derives webhook push
	// secrets. Optional: without it webhook registration answers 503.
	PushMaster func(context.Context) ([]byte, error)
	// Branding feeds GET /v1/branding. Optional: the neutral open-core
	// branding is used when nil.
	Branding ext.BrandingProvider
}

// Server serves the loopback Admin JSON API.
type Server struct {
	opts       Options
	engineDB   *sql.DB
	adminAudit *audit.AdminLog
	mux        *http.ServeMux
	routeRoles map[string]string // pattern -> declared roles ("studio-unscoped", "studio,client", "public")
	// routeScopes maps every authenticated route to the one device capability
	// scope it needs; public routes have none.
	routeScopes map[string]string

	devices      *devices.Store
	limiter      *devices.AttemptLimiter // pair
	tokenLimiter *devices.AttemptLimiter

	pubMu   sync.Mutex
	lastPub time.Time

	pairs *pairings

	hub             *events.Hub
	eventsHeartbeat time.Duration // zero means defaultHeartbeat

	locksMu   sync.Mutex
	agentLock map[core.TenantID]*sync.Mutex

	failMu        sync.Mutex
	lastFailAudit time.Time
}

type apiError struct {
	status int
	msg    string
}

func (e apiError) Error() string { return e.msg }

func errStatus(code int, msg string) error { return apiError{status: code, msg: msg} }

type principalKey struct{}

func principalFrom(r *http.Request) Principal {
	p, _ := r.Context().Value(principalKey{}).(Principal)
	return p
}

// New constructs the Admin API server with all routes registered and audited.
func New(o Options) (*Server, error) {
	if o.Home == "" && o.Engine != nil {
		o.Home = o.Engine.Home()
	}
	if o.Home == "" {
		return nil, errors.New("admin: home is required")
	}
	db := o.EngineDB
	if db == nil && o.Engine != nil && o.Engine.Store() != nil {
		db = o.Engine.Store().Engine()
	}
	if db == nil {
		return nil, errors.New("admin: engine.db is required")
	}
	redact := o.Redact
	if redact == nil {
		redact = audit.Redact
	}
	o.Redact = redact
	if o.Branding == nil {
		o.Branding = assemble.DefaultBranding{}
	}
	if o.Log == nil {
		o.Log = slog.Default()
	}
	al, err := audit.NewAdmin(db, redact)
	if err != nil {
		return nil, fmt.Errorf("admin: audit log: %w", err)
	}
	s := &Server{
		opts:        o,
		engineDB:    db,
		adminAudit:  al,
		mux:         http.NewServeMux(),
		routeRoles:  map[string]string{},
		routeScopes: map[string]string{},
		agentLock:   map[core.TenantID]*sync.Mutex{},
	}
	s.hub = o.Events
	if s.hub == nil {
		if src, ok := o.Engine.(interface{ Events() *bus.Events }); ok && src.Events() != nil {
			s.hub = events.NewHub(src.Events(), events.Options{})
		}
	}
	s.devices = o.Devices
	if s.devices == nil {
		if s.devices, err = devices.New(db, devices.Options{}); err != nil {
			return nil, fmt.Errorf("admin: devices: %w", err)
		}
	}
	s.limiter = o.PairLimiter
	if s.limiter == nil {
		s.limiter = devices.NewAttemptLimiter(30, 300, time.Minute, 4096, nil)
	}
	s.tokenLimiter = o.TokenLimiter
	if s.tokenLimiter == nil {
		s.tokenLimiter = devices.NewAttemptLimiter(60, 0, time.Minute, 4096, nil)
	}
	s.pairs = newPairings(pairMaxSessions, pairTTL, s.auditPairing)
	s.registerRoutes()
	return s, nil
}

// RouteRoles returns a copy of the registered route -> declared roles map.
func (s *Server) RouteRoles() map[string]string {
	out := make(map[string]string, len(s.routeRoles))
	for k, v := range s.routeRoles {
		out[k] = v
	}
	return out
}

// ListenLoopback listens strictly on a loopback address (127.0.0.1 / ::1 / localhost).
func ListenLoopback(addr string) (net.Listener, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return nil, fmt.Errorf("admin: invalid listen address %q: %w", addr, err)
	}
	if host != "localhost" {
		ip := net.ParseIP(host)
		if ip == nil || !ip.IsLoopback() {
			return nil, fmt.Errorf("admin: refusing non-loopback listen address %q", addr)
		}
	}
	return net.Listen("tcp", addr)
}

func validLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	h := host
	if strings.Contains(host, ":") {
		parsed, _, err := net.SplitHostPort(host)
		if err != nil {
			return false
		}
		h = parsed
	}
	if strings.EqualFold(h, "localhost") {
		return true
	}
	ip := net.ParseIP(h)
	return ip != nil && ip.IsLoopback()
}

// lockTenant acquires a per-tenant mutex ONLY after validating the tenant ID so
// invalid IDs never pollute the lock map.
func (s *Server) lockTenant(id core.TenantID) (func(), error) {
	if !core.ValidTenantID(id) {
		return nil, errStatus(http.StatusBadRequest, "invalid agent id")
	}
	s.locksMu.Lock()
	m := s.agentLock[id]
	if m == nil {
		m = &sync.Mutex{}
		s.agentLock[id] = m
	}
	s.locksMu.Unlock()
	m.Lock()
	return m.Unlock, nil
}

// ServeHTTP enforces loopback Host header validation before dispatching.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if !validLoopbackHost(r.Host) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden host"})
		return
	}
	s.serveRoutes(w, r)
}

// Preserve ServeMux matching, path values, redirects, and Allow. Only format
// the router's own errors, outside the registered routes' authorization.
func (s *Server) serveRoutes(w http.ResponseWriter, r *http.Request) {
	handler, pattern := s.mux.Handler(r)
	if pattern == "" && r.RequestURI != "*" {
		handler.ServeHTTP(&routerErrorWriter{ResponseWriter: w}, r)
		return
	}
	s.mux.ServeHTTP(w, r)
}

type routerErrorWriter struct {
	http.ResponseWriter
	replaced bool
}

func (w *routerErrorWriter) WriteHeader(code int) {
	var message string
	switch code {
	case http.StatusNotFound:
		message = "not found"
	case http.StatusMethodNotAllowed:
		message = "method not allowed"
	default:
		w.ResponseWriter.WriteHeader(code)
		return
	}
	w.replaced = true
	writeJSON(w.ResponseWriter, code, map[string]string{"error": message})
}

func (w *routerErrorWriter) Write(body []byte) (int, error) {
	if w.replaced {
		return len(body), nil
	}
	return w.ResponseWriter.Write(body)
}

// handle registers an admin route with its declared role policy.
// Role strings:
//   - "studio-unscoped": requires RoleStudio with ScopeUnscoped (scoped studio gets 403!)
//   - comma-separated list from {"studio","lead","client"}
//
// Scope isolation rules:
//   - Any route containing "{agent}" enforces that a tenant-scoped token
//     (client OR scoped studio) requesting any foreign tenant receives 404
//     with the exact same body as a missing agent.
//   - Any engine-wide route (no "{agent}", except "GET /v1/status" and
//     "GET /v1/events", which filter by the token's tenant) denies
//     tenant-scoped tokens with 403.
func (s *Server) handle(pattern, roles string, fn func(*http.Request) (any, error)) {
	s.routeRoles[pattern] = roles
	s.routeScopes[pattern] = requiredScope(pattern)
	hasAgentParam := strings.Contains(pattern, "{agent}")
	auditReads := strings.HasSuffix(pattern, "/contacts") ||
		strings.HasSuffix(pattern, "/conversations") ||
		strings.HasSuffix(pattern, "/logs")

	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		limit := int64(maxBodyBytes)
		switch pattern {
		case deviceCodesPattern:
			w.Header().Set("Cache-Control", "no-store")
			limit = maxPublicBody
		case "POST /v1/agents/{agent}/kb/upload":
			limit = maxKBUploadBody
		}
		p, ok := s.authorize(w, r, pattern, roles, hasAgentParam)
		if !ok {
			return
		}
		var res any
		herr := readRequestBody(w, r, limit)
		if herr == nil {
			r = r.WithContext(context.WithValue(r.Context(), principalKey{}, p))
			res, herr = fn(r)
		}
		if herr != nil {
			code, msg := classifyError(herr)
			if code >= http.StatusInternalServerError {
				s.logFailure(pattern, p, herr)
			}
			if code >= http.StatusInternalServerError || r.Method != http.MethodGet || auditReads {
				s.auditDecision(r.Context(), p, pattern, r.URL.Path, code)
			}
			writeJSON(w, code, map[string]string{"error": msg})
			return
		}
		if r.Method != http.MethodGet || auditReads {
			target := r.URL.Path
			if issued, ok := res.(deviceCodeJSON); ok {
				target += " role=" + string(issued.Role) + " tenant_id=" + issued.TenantID + " scopes=" + strings.Join(issued.Scopes, ",")
			}
			s.auditDecision(r.Context(), p, pattern, target, http.StatusOK)
		}
		if res == nil {
			res = map[string]bool{"ok": true}
		}
		if sr, ok := res.(statusResult); ok {
			writeJSON(w, sr.code, sr.body)
			return
		}
		writeJSON(w, http.StatusOK, res)
	})
}

// authorize is the single authentication, scope and role path shared by JSON and
// stream routes. On failure it has already written the response.
func (s *Server) authorize(w http.ResponseWriter, r *http.Request, pattern, roles string, hasAgentParam bool) (Principal, bool) {
	var (
		p   Principal
		ok  bool
		err error
	)
	rc, remote := remoteFrom(r)
	raw := bearerToken(r)
	tokID, trusted := sessionTokenID(r)
	switch {
	case trusted && !remote:
		p, ok, err = AuthenticateByID(r.Context(), s.engineDB, tokID)
	case strings.HasPrefix(raw, devices.TokenPrefix):
		p, ok, err = s.authenticateDevice(r.Context(), raw)
	case remote && !rc.allowStatic:
		// Same 401 as any bad token, and no lookup, so a remote caller cannot
		// learn whether a static token is valid.
	default:
		p, ok, err = Authenticate(r.Context(), s.engineDB, raw)
	}
	if err != nil {
		s.logFailure(pattern, Principal{}, err)
		s.auditDecision(r.Context(), Principal{}, pattern, "auth", http.StatusInternalServerError)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "auth failure"})
		return Principal{}, false
	}
	if !ok {
		s.auditAuthFailure(r.Context(), pattern)
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
		return Principal{}, false
	}

	// Device scopes only narrow: the capability check comes first and is
	// independent of tenants, so it reveals nothing about foreign ids.
	if p.IsDevice() && !slices.Contains(p.Scopes, requiredScope(pattern)) {
		s.auditDecision(r.Context(), p, pattern, r.URL.Path, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return Principal{}, false
	}

	// Tenant scope check for {agent} routes runs BEFORE studio-unscoped 403 so
	// scoped tokens always receive indistinguishable 404 for foreign tenants!
	if hasAgentParam {
		agentID := r.PathValue("agent")
		if p.Scope == ScopeTenant && string(p.TenantID) != agentID {
			s.auditDecision(r.Context(), p, pattern, r.URL.Path, http.StatusNotFound)
			writeJSON(w, http.StatusNotFound, map[string]string{"error": "not found"})
			return Principal{}, false
		}
	}

	if !rolePermitted(roles, p, hasAgentParam, pattern) {
		s.auditDecision(r.Context(), p, pattern, r.URL.Path, http.StatusForbidden)
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden"})
		return Principal{}, false
	}

	if hasAgentParam {
		if err := s.checkAgent(r.PathValue("agent")); err != nil && !(pattern == deleteAgentPattern && errors.Is(err, core.ErrNotFound) && s.stagedDeleteExists(r.PathValue("agent"))) {
			code, msg := classifyError(err)
			if code >= http.StatusInternalServerError {
				s.logFailure(pattern, p, err)
			}
			s.auditDecision(r.Context(), p, pattern, r.URL.Path, code)
			writeJSON(w, code, map[string]string{"error": msg})
			return Principal{}, false
		}
	}
	return p, true
}

// Agent creation routes have no {agent} parameter. For every other tenant
// route, use the same real directory that holds its config and data.
const deleteAgentPattern = "DELETE /v1/agents/{agent}"

// stagedDeleteExists reports whether a failed deletion left agents/.deleting-<id>
// behind, so the delete retry can still reach its handler and erase it.
func (s *Server) stagedDeleteExists(id string) bool {
	if s.opts.Home == "" || !config.ValidID(id) {
		return false
	}
	dir, err := s.opts.Home.TenantDir(core.TenantID(id))
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(filepath.Dir(dir), ".deleting-"+id))
	return err == nil
}

func (s *Server) checkAgent(id string) error {
	if s.opts.Home == "" || !config.ValidID(id) {
		return core.ErrNotFound
	}
	root, err := s.opts.Home.OpenTenantRoot(core.TenantID(id))
	switch {
	case errors.Is(err, fs.ErrNotExist), errors.Is(err, config.ErrPathEscape):
		return core.ErrNotFound
	case err != nil:
		return err
	}
	return root.Close()
}

// tenantFilteredRoutes are the engine-wide routes that tenant-scoped callers may
// use because the handler filters by the caller's tenant.
var tenantFilteredRoutes = map[string]bool{
	"GET /v1/status":               true,
	"GET /v1/branding":             true,
	eventsPattern:                  true,
	"GET /v1/devices":              true,
	"DELETE /v1/devices/{id}":      true,
	"POST /v1/devices/{id}/push":   true,
	"DELETE /v1/devices/{id}/push": true,
}

func rolePermitted(roles string, p Principal, hasAgentParam bool, pattern string) bool {
	if roles == "studio-unscoped" {
		return p.IsUnscopedStudio()
	}
	allowed := strings.Contains(","+roles+",", ","+p.Role+",")
	if !allowed {
		return false
	}
	// Engine-wide routes (without {agent}) are forbidden to tenant-scoped tokens,
	// except GET /v1/status which returns a tenant-filtered summary.
	if !hasAgentParam && p.Scope == ScopeTenant && !tenantFilteredRoutes[pattern] {
		return false
	}
	return true
}

func (s *Server) auditAuthFailure(ctx context.Context, action string) {
	s.failMu.Lock()
	now := time.Now()
	if now.Sub(s.lastFailAudit) < time.Second {
		s.failMu.Unlock()
		return
	}
	s.lastFailAudit = now
	s.failMu.Unlock()
	s.auditDecision(ctx, Principal{}, action, "auth", http.StatusUnauthorized)
}

func (s *Server) logFailure(action string, p Principal, err error) {
	s.opts.Log.Error("admin request failed", "route", action, "token_id", p.TokenID,
		"role", p.Role, "error", s.opts.Redact(err.Error()))
}

func (s *Server) auditDecision(ctx context.Context, p Principal, action, target string, code int) {
	dec, result := core.Deny.String(), "denied"
	switch {
	case code < http.StatusBadRequest:
		dec, result = core.Allow.String(), "ok"
	case code >= http.StatusInternalServerError:
		result = "error"
	}
	// Keep the decision schema stable while recording request outcomes in the
	// hash-chained target field.
	target += " result=" + result + " status=" + strconv.Itoa(code)
	if err := s.adminAudit.Record(context.WithoutCancel(ctx), audit.AdminEvent{
		TokenID:  p.TokenID,
		Role:     p.Role,
		Action:   action,
		Target:   target,
		Decision: dec,
	}); err != nil {
		s.opts.Log.Error("admin audit record failed", "route", action, "token_id", p.TokenID,
			"status", code, "error", s.opts.Redact(err.Error()))
	}
}

func bearerToken(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if len(h) < 8 || !strings.EqualFold(h[:7], "Bearer ") {
		return ""
	}
	return strings.TrimSpace(h[7:])
}

// Read through the limit before calling the handler so trailing whitespace,
// unread bodies, and chunked bodies all enforce the same bound.
func readRequestBody(w http.ResponseWriter, r *http.Request, limit int64) error {
	tooLarge := errStatus(http.StatusRequestEntityTooLarge, "request body too large")
	if r.ContentLength > limit {
		return tooLarge
	}
	if r.Body == nil || r.Body == http.NoBody {
		return nil
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	var sizeErr *http.MaxBytesError
	if errors.As(err, &sizeErr) {
		return tooLarge
	}
	if err != nil {
		return errStatus(http.StatusBadRequest, "could not read body")
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return nil
}

func decodeJSON(r *http.Request, dst any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		var sizeErr *http.MaxBytesError
		if errors.As(err, &sizeErr) {
			return errStatus(http.StatusRequestEntityTooLarge, "request body too large")
		}
		return errStatus(http.StatusBadRequest, "invalid JSON: "+err.Error())
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errStatus(http.StatusBadRequest, "body must contain a single JSON object")
	}
	return nil
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func classifyError(err error) (int, string) {
	var ae apiError
	if errors.As(err, &ae) {
		return ae.status, ae.msg
	}
	switch {
	case errors.Is(err, engine.ErrKBUnavailable), errors.Is(err, brainclient.ErrUnavailable):
		return http.StatusServiceUnavailable, "knowledge base backend unavailable"
	case errors.Is(err, core.ErrNotFound), errors.Is(err, handoff.ErrUnknownConversation), errors.Is(err, assemble.ErrSubjectNotFound), errors.Is(err, rag.ErrNotFound):
		return http.StatusNotFound, "not found"
	case errors.Is(err, core.ErrPermissionDenied), errors.Is(err, engine.ErrPausedByStudio), errors.Is(err, rag.ErrForbidden):
		return http.StatusForbidden, err.Error()
	case errors.Is(err, core.ErrInvalidArgs), errors.Is(err, core.ErrInvalidIdentity), errors.Is(err, config.ErrInvalidID), errors.Is(err, rag.ErrInvalid), errors.Is(err, brainclient.ErrBadRequest), errors.Is(err, payments.ErrInvalid), errors.Is(err, orders.ErrInvalid):
		return http.StatusBadRequest, err.Error()
	case errors.Is(err, core.ErrConflict), errors.Is(err, engine.ErrLifecycleBusy), errors.Is(err, store.ErrTenantBusy):
		return http.StatusConflict, err.Error()
	}
	// A model provider that stays down after the gateway's retries is a
	// temporary condition for the caller, not an engine fault.
	var pe *ext.ProviderError
	if errors.As(err, &pe) {
		if pe.Status == http.StatusTooManyRequests {
			return http.StatusTooManyRequests, "model provider rate limited; retry later"
		}
		if pe.Retryable || pe.NeverSent {
			return http.StatusServiceUnavailable, "model provider unavailable; retry later"
		}
	}
	return http.StatusInternalServerError, "internal error"
}

func (s *Server) registerRoutes() {
	// Engine status & global controls
	s.handle("GET /v1/status", "studio,lead,client", s.handleStatus)
	s.handle("GET /v1/branding", "studio,lead,client", s.handleBranding)
	s.handleStream(eventsPattern, "studio,lead,client", s.handleEvents)
	s.registerDeviceRoutes()
	s.handle("POST /v1/pause", "studio-unscoped", s.handleGlobalPause)
	s.handle("POST /v1/resume", "studio-unscoped", s.handleGlobalResume)

	// Agent lifecycle & config (strict D6 studio-unscoped enforcement!)
	s.handle("GET /v1/agents", "studio,lead", s.handleListAgents)
	s.handle("POST /v1/agents", "studio-unscoped", s.handleCreateAgent)
	s.handle("GET /v1/agents/{agent}", "studio", s.handleGetAgent) // safe masked summary only
	s.handle(deleteAgentPattern, "studio-unscoped", s.handleDeleteAgent)
	s.handle("POST /v1/agents/{agent}/reload", "studio", s.handleReloadAgent)
	s.handle("GET /v1/agents/{agent}/config-view", "studio-unscoped", s.handleConfigView)
	s.handle("GET /v1/agents/{agent}/config", "studio-unscoped", s.handleGetConfig)
	s.handle("PUT /v1/agents/{agent}/config", "studio-unscoped", s.handlePutConfig)

	// Profiles, routes, channels (structural writes = studio-unscoped)
	s.handle("GET /v1/agents/{agent}/profiles", "studio,client", s.handleListProfiles)
	s.handle("PUT /v1/agents/{agent}/profiles/{profile}", "studio-unscoped", s.handlePutProfile)
	s.handle("DELETE /v1/agents/{agent}/profiles/{profile}", "studio-unscoped", s.handleDeleteProfile)
	s.handle("GET /v1/agents/{agent}/profiles/{profile}/policy", "studio-unscoped", s.handleGetPolicy)
	s.handle("PUT /v1/agents/{agent}/profiles/{profile}/policy", "studio-unscoped", s.handlePutPolicy)
	s.handle("POST /v1/agents/{agent}/profiles/{profile}/policy/simulate", "studio-unscoped", s.handleSimulatePolicy)
	s.handle("GET /v1/agents/{agent}/routes", "studio", s.handleListRoutes)
	s.handle("POST /v1/agents/{agent}/routes", "studio-unscoped", s.handleAddRoute)
	s.handle("DELETE /v1/agents/{agent}/routes/{number}", "studio-unscoped", s.handleDeleteRoute)
	s.handle("GET /v1/agents/{agent}/channels", "studio", s.handleListChannels)
	s.handle("GET /v1/agents/{agent}/whatsapp", "studio-unscoped", s.handleGetWhatsApp)
	s.handle("PUT /v1/agents/{agent}/whatsapp", "studio-unscoped", s.handlePutWhatsApp)
	s.handle("PUT /v1/agents/{agent}/channels/{type}/{account}", "studio-unscoped", s.handlePutChannel)
	s.handle("DELETE /v1/agents/{agent}/channels/{type}/{account}", "studio-unscoped", s.handleDeleteChannel)
	s.handle("POST /v1/agents/{agent}/channels/wa-bridge/{account}/pair", "studio-unscoped", s.handleStartPairing)
	s.handle("GET /v1/agents/{agent}/channels/wa-bridge/{account}/pair", "studio-unscoped", s.handleGetPairing)

	// Operational controls & business profile
	s.handle("POST /v1/agents/{agent}/pause", "studio,client", s.handlePauseAgent)
	s.handle("POST /v1/agents/{agent}/resume", "studio,client", s.handleResumeAgent)
	s.handle("GET /v1/agents/{agent}/business", "studio,client", s.handleGetBusiness)
	s.handle("PUT /v1/agents/{agent}/business", "studio,client", s.handlePutBusiness)
	s.handle("GET /v1/agents/{agent}/client-settings", "studio,client", s.handleGetClientSettings)
	s.handle("PUT /v1/agents/{agent}/client-settings", "studio,client", s.handlePutClientSettings)

	// Logs, usage, reports, budget (PUT /budget = studio-unscoped per D6!)
	s.handle("GET /v1/agents/{agent}/logs", "studio", s.handleLogs)
	s.handle("GET /v1/agents/{agent}/usage", "studio,lead,client", s.handleUsage)
	s.handle("GET /v1/agents/{agent}/usage/cloudapi", "studio,lead,client", s.handleCloudAPIUsage)
	s.handle("GET /v1/agents/{agent}/report", "studio,lead,client", s.handleReport)
	s.handle("GET /v1/agents/{agent}/budget", "studio", s.handleGetBudget)
	s.handle("PUT /v1/agents/{agent}/budget", "studio-unscoped", s.handlePutBudget)

	// Support requests
	s.handle("GET /v1/support-requests", "studio-unscoped", s.handleListSupport)
	s.handle("POST /v1/support-requests/{request}/done", "studio-unscoped", s.handleDoneSupport)

	// Cloud API templates (strict template: prefix enforcement!)
	s.handle("POST /v1/agents/{agent}/cloudapi/templates", "studio", s.handleSendTemplate)
	s.handle("GET /v1/agents/{agent}/cloudapi/templates/{key}", "studio", s.handleTemplateStatus)

	// Approvals
	s.handle("GET /v1/agents/{agent}/approvals", "studio,client", s.handleListApprovals)
	s.handle("POST /v1/agents/{agent}/approvals/{approval}", "studio-unscoped", s.handleDecideApproval)

	// Payment reconciliation: the engine never confirms a payment; only a person does.
	s.registerPaymentRoutes()
	s.registerOrderRoutes()
	s.registerCampaignRoutes()
	s.registerReportRoutes()

	// Knowledge base (AI-assisted upload keeps failed-eval docs as draft)
	s.handle("GET /v1/agents/{agent}/kb", "studio", s.handleListKB)
	s.handle("POST /v1/agents/{agent}/kb/ingest", "studio", s.handleIngestKB)
	s.handle("POST /v1/agents/{agent}/kb/upload", "studio", s.handleUploadKB)
	s.handle("DELETE /v1/agents/{agent}/kb/{document}", "studio", s.handleDeleteKB)

	// Ley 1581 Data Subject Rights (platform-qualified, unified SubjectRegistry)
	s.handle("GET /v1/agents/{agent}/contacts", "studio", s.handleListContacts)
	s.handle("GET /v1/agents/{agent}/contacts/{contact}/export", "studio", s.handleExportContact)
	s.handle("PATCH /v1/agents/{agent}/contacts/{contact}", "studio", s.handlePatchContact)
	s.handle("DELETE /v1/agents/{agent}/contacts/{contact}", "studio", s.handleDeleteContact)
	s.handle("PUT /v1/agents/{agent}/contacts/{contact}/vip", "studio,client", s.handleSetContactVIP)

	// Conversations & Handoffs
	s.handle("GET /v1/agents/{agent}/conversations", "studio", s.handleListConversations)
	s.handle("GET /v1/agents/{agent}/conversations/{conversation}/messages", "studio", s.handleConversationMessages)
	s.handle("GET /v1/agents/{agent}/handoffs", "studio", s.handleListHandoffs)
	s.handle("POST /v1/agents/{agent}/handoffs/{conversation}", "studio", s.handleStartHandoff)
	s.handle("POST /v1/agents/{agent}/handoffs/{conversation}/messages", "studio", s.handleReplyHandoff)
	s.handle("DELETE /v1/agents/{agent}/handoffs/{conversation}", "studio", s.handleReleaseHandoff)
	s.handle("PUT /v1/agents/{agent}/handoffs/{conversation}/assign", "studio", s.handleAssignHandoff)

	// Per-tenant BYOK keys (lock released before HTTP verification)
	// A client reaches them only on a byok plan (checked first in each handler).
	s.handle("GET /v1/agents/{agent}/keys", "studio,client", s.handleListKeys)
	s.handle("GET /v1/agents/{agent}/keys/{provider}", "studio,client", s.handleGetKey)
	s.handle("PUT /v1/agents/{agent}/keys/{provider}", "studio,client", s.handlePutKey)
	s.handle("POST /v1/agents/{agent}/keys/{provider}/verify", "studio,client", s.handleVerifyKey)
	s.handle("DELETE /v1/agents/{agent}/keys/{provider}", "studio,client", s.handleDeleteKey)

	// Onboarding (client-token minting = studio-unscoped per D6!)
	s.handle("POST /v1/agents/onboard", "studio-unscoped", s.handleCreateAgent)
	s.handle("POST /v1/agents/{agent}/onboarding/client-token", "studio-unscoped", s.handleMintClientToken)
	s.handle("POST /v1/agents/{agent}/ask", "studio-unscoped", s.handleAsk)

	// Sandboxed "try your agent" conversation (no sends, no writes to real data).
	s.handle("POST /v1/agents/{agent}/simulate", "studio,client", s.handleSimulate)
}
