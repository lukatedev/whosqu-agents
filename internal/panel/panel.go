// Package panel serves a minimal, accessible, responsive (390px–1440px) HTML
// control panel in front of the loopback Admin API. It enforces strict ID
// validation (config.ValidID), POST-only form parsing (never URL query tokens
// or CSRF), bounded session storage, trusted-proxy checks, strict CSP, and
// constant-time CSRF verification.
package panel

import (
	"bytes"
	"container/list"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	sessionCookieName  = "whosqu_session"
	defaultMaxSessions = 256
	idleTTL            = 30 * time.Minute
	maxSessionTTL      = 12 * time.Hour
	maxPostBytes       = 256 << 10
	maxLoginFailures   = 10
	loginWindow        = time.Minute
)

// Options configures the Web Panel HTTP server.
type Options struct {
	// AdminBaseURL is the loopback URL of the Admin API (e.g. "http://127.0.0.1:7878").
	AdminBaseURL string
	// AdminHandler optionally invokes an in-process Admin handler directly (tests).
	AdminHandler http.Handler
	// Branding supplies brand name and theme tokens.
	Branding ext.BrandingProvider
	// TrustedProxies is the allowlist of reverse-proxy IP prefixes permitted to
	// assert X-Forwarded-Proto: https. Empty means X-Forwarded-Proto is ignored.
	TrustedProxies []netip.Prefix
	// DB is engine.db. When set (it requires AdminHandler) sessions persist in
	// panel_sessions as hashes and the panel calls the Admin handler in-process
	// as the session's admin token ID; the raw token is never kept. Without it
	// sessions are memory-only and hold the bearer token (tests, remote admin).
	DB *sql.DB
	// MaxSessions bounds the number of concurrent in-memory sessions (default 256).
	MaxSessions int
	// HTTPClient optionally overrides the client used to call AdminBaseURL.
	HTTPClient *http.Client
	Now        func() time.Time
}

type sessionEntry struct {
	id        string
	token     string // memory-only mode
	tokenID   string // persistent mode
	tenant    string
	csrf      string
	role      string
	scope     string
	createdAt time.Time
	lastSeen  time.Time
	elem      *list.Element
}

type ipFailWindow struct {
	count int
	reset time.Time
}

// Server serves the hardened HTML panel.
type Server struct {
	opts     Options
	db       *sql.DB
	branding ext.BrandingProvider
	maxSess  int
	client   *http.Client
	now      func() time.Time
	mux      *http.ServeMux

	sessMu   sync.Mutex
	sessions map[string]*sessionEntry
	order    *list.List // front = most recently used

	failMu sync.Mutex
	fails  map[string]*ipFailWindow
}

// New constructs a hardened Panel server.
func New(o Options) (*Server, error) {
	if o.AdminBaseURL == "" && o.AdminHandler == nil {
		return nil, errors.New("panel: AdminBaseURL or AdminHandler is required")
	}
	if o.Branding == nil {
		o.Branding = assemble.DefaultBranding{}
	}
	if o.DB != nil && o.AdminHandler == nil {
		return nil, errors.New("panel: persistent sessions require an in-process AdminHandler")
	}
	if o.MaxSessions <= 0 {
		o.MaxSessions = defaultMaxSessions
	}
	if o.HTTPClient == nil {
		o.HTTPClient = &http.Client{
			Timeout: 10 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	s := &Server{
		opts:     o,
		db:       o.DB,
		branding: o.Branding,
		maxSess:  o.MaxSessions,
		client:   o.HTTPClient,
		now:      o.Now,
		mux:      http.NewServeMux(),
		sessions: map[string]*sessionEntry{},
		order:    list.New(),
		fails:    map[string]*ipFailWindow{},
	}
	s.routes()
	return s, nil
}

// ValidID strictly validates panel tenant/profile IDs using config.ValidID so
// ".", "..", slashes, and traversal strings are always rejected.
func ValidID(id string) bool {
	return config.ValidID(id)
}

// SessionCount reports the current active session count (for monitoring/tests).
func (s *Server) SessionCount() int {
	if s.db != nil {
		return s.countSessionsDB()
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	return len(s.sessions)
}

func (s *Server) routes() {
	s.mux.HandleFunc("GET /panel/styles.css", s.handleStyles)
	s.mux.HandleFunc("GET /panel/app.js", s.handleScript)
	s.mux.HandleFunc("GET /panel/login", s.handleLoginPage)
	s.mux.HandleFunc("POST /panel/login", s.handleLoginSubmit)
	s.mux.HandleFunc("POST /panel/logout", s.handleLogout)
	s.mux.HandleFunc("GET /panel", s.handleDashboard)
	s.mux.HandleFunc("GET /panel/", s.handleDashboard)
	s.mux.HandleFunc("GET /panel/agents", s.handleAgentsList)
	s.mux.HandleFunc("GET /panel/agents/{agent}", s.handleAgentView)
	s.mux.HandleFunc("GET /panel/agents/{agent}/policy", s.policyPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/policy", s.policySubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/whatsapp", s.whatsAppPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/whatsapp", s.whatsAppSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/keys", s.keysPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/keys", s.keysSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/keys/{provider}/remove", s.keyRemovePage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/keys/{provider}/remove", s.keyRemoveSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/approvals", s.approvalsPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/approvals", s.approvalsSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/payments", s.paymentsPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/payments", s.paymentsSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/simulate", s.simulatePage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/simulate", s.simulateSubmit)
	s.mux.HandleFunc("GET /panel/devices", s.devicesPage)
	s.mux.HandleFunc("POST /panel/devices", s.devicesSubmit)
	s.mux.HandleFunc("GET /panel/devices/{id}/revoke", s.deviceRevokePage)
	s.mux.HandleFunc("POST /panel/devices/{id}/revoke", s.deviceRevokeSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/{screen}", s.operationsPage)
	s.mux.HandleFunc("POST /panel/agents/{agent}/{screen}", s.operationsSubmit)
	s.mux.HandleFunc("GET /panel/agents/{agent}/contacts/{contact}/export", s.contactDownload)
	s.mux.HandleFunc("GET /panel/{screen}", s.operationsPage)
	s.mux.HandleFunc("POST /panel/{screen}", s.operationsSubmit)
	s.mux.HandleFunc("POST /panel/agents/{agent}/pause", s.handleAgentPause)
	s.mux.HandleFunc("POST /panel/agents/{agent}/resume", s.handleAgentResume)
	s.mux.HandleFunc("POST /panel/agents/{agent}/business", s.handleAgentBusiness)
}

// ServeHTTP applies strict security headers and dispatches to panel routes.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Cache-Control", "no-store")

	// Reject any request smuggling bearer tokens or CSRF tokens in the URL query string!
	q := r.URL.Query()
	if q.Has("token") || q.Has("csrf") || q.Has("api_key") {
		http.Error(w, "tokens must never be sent in query parameters", http.StatusBadRequest)
		return
	}
	// Reject dot-dot or invalid agent query parameter if supplied.
	if ag := q.Get("agent"); ag != "" && !ValidID(ag) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return
	}

	s.mux.ServeHTTP(w, r)
}

func (s *Server) isSecureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	if len(s.opts.TrustedProxies) == 0 {
		return false
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return s.trustedProxy(addr) && strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

func (s *Server) clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	peer, err := netip.ParseAddr(host)
	if err != nil || !s.trustedProxy(peer) {
		return host
	}
	// A trusted proxy appends to the chain. Walk from the socket peer and
	// stop at the first untrusted hop so an incoming header cannot pick the
	// address that is rate limited.
	hops := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
	for i := len(hops) - 1; i >= 0; i-- {
		addr, err := netip.ParseAddr(strings.TrimSpace(hops[i]))
		if err != nil {
			break
		}
		peer = addr
		if !s.trustedProxy(addr) {
			break
		}
	}
	return peer.String()
}

func (s *Server) trustedProxy(ip netip.Addr) bool {
	for _, prefix := range s.opts.TrustedProxies {
		if prefix.Contains(ip) || prefix.Contains(ip.Unmap()) {
			return true
		}
	}
	return false
}

func (s *Server) allowLoginAttempt(ip string) bool {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	now := s.now()
	w := s.fails[ip]
	if w == nil || now.After(w.reset) {
		return true
	}
	return w.count < maxLoginFailures
}

func (s *Server) recordLoginFailure(ip string) {
	s.failMu.Lock()
	defer s.failMu.Unlock()
	now := s.now()
	// Bound the failure map so attacker IPs cannot exhaust memory.
	if len(s.fails) > 4096 {
		for k, v := range s.fails {
			if now.After(v.reset) {
				delete(s.fails, k)
			}
		}
		if len(s.fails) > 4096 {
			s.fails = map[string]*ipFailWindow{}
		}
	}
	w := s.fails[ip]
	if w == nil || now.After(w.reset) {
		s.fails[ip] = &ipFailWindow{count: 1, reset: now.Add(loginWindow)}
		return
	}
	w.count++
}

func randomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return hex.EncodeToString(b), nil
}

// createSession inserts a new bounded session, evicting expired sessions first
// and the least-recently-used session when at MaxSessions capacity.
func (s *Server) createSession(token, role, scope string) (*sessionEntry, error) {
	sid, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	csrf, err := randomHex(32)
	if err != nil {
		return nil, err
	}
	now := s.now()
	se := &sessionEntry{
		id:        sid,
		token:     token,
		csrf:      csrf,
		role:      role,
		scope:     scope,
		createdAt: now,
		lastSeen:  now,
	}

	s.sessMu.Lock()
	defer s.sessMu.Unlock()

	// Evict expired sessions first.
	for el := s.order.Back(); el != nil; {
		prev := el.Prev()
		cur := el.Value.(*sessionEntry)
		if now.Sub(cur.lastSeen) > idleTTL || now.Sub(cur.createdAt) > maxSessionTTL {
			s.order.Remove(el)
			delete(s.sessions, cur.id)
		}
		el = prev
	}
	// Enforce hard capacity bound (MaxSessions).
	for len(s.sessions) >= s.maxSess && s.order.Len() > 0 {
		back := s.order.Back()
		old := back.Value.(*sessionEntry)
		s.order.Remove(back)
		delete(s.sessions, old.id)
	}
	se.elem = s.order.PushFront(se)
	s.sessions[sid] = se
	return se, nil
}

func (s *Server) getSession(r *http.Request) *sessionEntry {
	c, err := r.Cookie(sessionCookieName)
	if err != nil || c.Value == "" {
		return nil
	}
	if s.db != nil {
		return s.getSessionDB(r.Context(), c.Value)
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	se, ok := s.sessions[c.Value]
	if !ok {
		return nil
	}
	now := s.now()
	if now.Sub(se.lastSeen) > idleTTL || now.Sub(se.createdAt) > maxSessionTTL {
		if se.elem != nil {
			s.order.Remove(se.elem)
		}
		delete(s.sessions, se.id)
		return nil
	}
	se.lastSeen = now
	if se.elem != nil {
		s.order.MoveToFront(se.elem)
	}
	cp := *se
	return &cp
}

func (s *Server) deleteSession(sid string) {
	if s.db != nil {
		s.deleteSessionDB(context.Background(), sid)
		return
	}
	s.sessMu.Lock()
	defer s.sessMu.Unlock()
	if se, ok := s.sessions[sid]; ok {
		if se.elem != nil {
			s.order.Remove(se.elem)
		}
		delete(s.sessions, sid)
	}
}

func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) (*sessionEntry, bool) {
	se := s.getSession(r)
	if se == nil {
		http.Redirect(w, r, "/panel/login", http.StatusSeeOther)
		return nil, false
	}
	// Re-validate token against Admin API on every request.
	code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/status", nil)
	if err != nil || code != http.StatusOK {
		s.deleteSession(se.id)
		http.Redirect(w, r, "/panel/login", http.StatusSeeOther)
		return nil, false
	}
	if s.db != nil {
		// The Admin API's stored role and scope win over the session row.
		var st struct {
			Role  string `json:"role"`
			Scope string `json:"scope"`
		}
		if json.Unmarshal(data, &st) != nil || st.Role == "" || st.Scope == "" {
			s.deleteSession(se.id)
			http.Redirect(w, r, "/panel/login", http.StatusSeeOther)
			return nil, false
		}
		if st.Role != se.role || st.Scope != se.scope {
			se.role, se.scope = st.Role, st.Scope
			s.updateSessionRoleDB(r.Context(), se, st.Role, st.Scope)
		}
	}
	return se, true
}

// verifyPOST checks POST-only CSRF (strictly r.PostFormValue, NEVER r.FormValue)
// and same-origin headers.
func (s *Server) verifyPOST(w http.ResponseWriter, r *http.Request, se *sessionEntry) bool {
	if r.Method != http.MethodPost {
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return false
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || !strings.EqualFold(u.Host, r.Host) {
			http.Error(w, "cross-origin request refused", http.StatusForbidden)
			return false
		}
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return false
	}
	gotCSRF := r.PostFormValue("csrf")
	if gotCSRF == "" || subtle.ConstantTimeCompare([]byte(gotCSRF), []byte(se.csrf)) != 1 {
		http.Error(w, "invalid csrf token", http.StatusForbidden)
		return false
	}
	return true
}

func (s *Server) callAdmin(ctx context.Context, cred adminCred, method, path string, body any) (int, []byte, error) {
	var bodyReader io.Reader
	if raw, ok := body.(rawBody); ok {
		bodyReader = bytes.NewReader(raw)
	} else if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		bodyReader = bytes.NewReader(b)
	}
	if s.opts.AdminHandler != nil {
		req, err := http.NewRequestWithContext(ctx, method, "http://localhost"+path, bodyReader)
		if err != nil {
			return 0, nil, err
		}
		req.Host = "localhost"
		if cred.tokenID != "" {
			req = admin.InProcessSessionRequest(req, cred.tokenID)
		} else {
			req.Header.Set("Authorization", "Bearer "+cred.token)
		}
		if body != nil {
			req.Header.Set("Content-Type", bodyContentType(body))
		}
		rw := newBufferResponseWriter()
		s.opts.AdminHandler.ServeHTTP(rw, req)
		return rw.code, rw.buf.Bytes(), nil
	}
	base := strings.TrimRight(s.opts.AdminBaseURL, "/")
	req, err := http.NewRequestWithContext(ctx, method, base+path, bodyReader)
	if err != nil {
		return 0, nil, err
	}
	if cred.tokenID != "" {
		return 0, nil, errNoSessionStore
	}
	req.Header.Set("Authorization", "Bearer "+cred.token)
	if body != nil {
		req.Header.Set("Content-Type", bodyContentType(body))
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	return resp.StatusCode, data, err
}

func bodyContentType(body any) string {
	if _, ok := body.(rawBody); ok {
		return "text/plain; charset=utf-8"
	}
	return "application/json"
}

type bufferResponseWriter struct {
	hdr  http.Header
	code int
	buf  bytes.Buffer
}

func newBufferResponseWriter() *bufferResponseWriter {
	return &bufferResponseWriter{hdr: http.Header{}, code: http.StatusOK}
}

func (w *bufferResponseWriter) Header() http.Header         { return w.hdr }
func (w *bufferResponseWriter) WriteHeader(statusCode int)  { w.code = statusCode }
func (w *bufferResponseWriter) Write(p []byte) (int, error) { return w.buf.Write(p) }

func (s *Server) handleLoginPage(w http.ResponseWriter, r *http.Request) {
	s.renderLogin(w, "")
}

func (s *Server) handleLoginSubmit(w http.ResponseWriter, r *http.Request) {
	ip := s.clientIP(r)
	if !s.allowLoginAttempt(ip) {
		http.Error(w, "too many login attempts; try again in a minute", http.StatusTooManyRequests)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, maxPostBytes)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid form body", http.StatusBadRequest)
		return
	}
	// Strictly r.PostFormValue — never accepts tokens from query strings!
	tok := strings.TrimSpace(r.PostFormValue("token"))
	if tok == "" {
		s.recordLoginFailure(ip)
		w.WriteHeader(http.StatusBadRequest)
		s.renderLogin(w, "Token is required.")
		return
	}
	code, data, err := s.callAdmin(r.Context(), adminCred{token: tok}, http.MethodGet, "/v1/status", nil)
	if err != nil || code != http.StatusOK {
		s.recordLoginFailure(ip)
		w.WriteHeader(http.StatusUnauthorized)
		s.renderLogin(w, "Invalid or revoked token.")
		return
	}
	var st struct {
		Role  string `json:"role"`
		Scope string `json:"scope"`
	}
	_ = json.Unmarshal(data, &st)
	var se *sessionEntry
	if s.db != nil {
		p, ok, aerr := admin.Authenticate(r.Context(), s.db, tok)
		if aerr != nil || !ok {
			s.recordLoginFailure(ip)
			w.WriteHeader(http.StatusUnauthorized)
			s.renderLogin(w, "Invalid or revoked token.")
			return
		}
		se, err = s.createSessionDB(r.Context(), p.TokenID, p.Role, p.Scope, string(p.TenantID))
	} else {
		se, err = s.createSession(tok, st.Role, st.Scope)
	}
	if err != nil {
		http.Error(w, "session error", http.StatusInternalServerError)
		return
	}
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    se.id,
		Path:     "/panel",
		HttpOnly: true,
		Secure:   s.isSecureRequest(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   int(maxSessionTTL.Seconds()),
	})
	http.Redirect(w, r, "/panel", http.StatusSeeOther)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	se := s.getSession(r)
	if se == nil {
		http.Redirect(w, r, "/panel/login", http.StatusSeeOther)
		return
	}
	if !s.verifyPOST(w, r, se) {
		return
	}
	s.deleteSession(se.id)
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/panel",
		HttpOnly: true,
		Secure:   s.isSecureRequest(r),
		SameSite: http.SameSiteStrictMode,
		MaxAge:   -1,
	})
	http.Redirect(w, r, "/panel/login", http.StatusSeeOther)
}

type statusPayload struct {
	OK           bool   `json:"ok"`
	GlobalPaused bool   `json:"global_paused"`
	SandboxOK    bool   `json:"sandbox_ok"`
	BrainState   string `json:"brain_state"`
	Tenants      map[string]struct {
		Name     string            `json:"name"`
		Plan     string            `json:"plan"`
		Paused   bool              `json:"paused"`
		Channels map[string]string `json:"channels"`
	} `json:"tenants"`
}

func (s *Server) fetchStatus(ctx context.Context, cred adminCred) (statusPayload, []agentCard, error) {
	var st statusPayload
	code, data, err := s.callAdmin(ctx, cred, http.MethodGet, "/v1/status", nil)
	if err != nil || code != http.StatusOK {
		return st, nil, errors.New("failed to load status")
	}
	_ = json.Unmarshal(data, &st)
	rows := make([]agentCard, 0, len(st.Tenants))
	for id, t := range st.Tenants {
		name := t.Name
		if name == "" {
			name = id
		}
		rows = append(rows, agentCard{
			ID:       id,
			Name:     name,
			Initials: agentInitials(name),
			Plan:     t.Plan,
			Paused:   t.Paused,
			Channels: len(t.Channels),
		})
	}
	return st, rows, nil
}

func (s *Server) handleDashboard(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	st, rows, err := s.fetchStatus(r.Context(), se.cred())
	if err != nil {
		http.Error(w, "failed to load status", http.StatusBadGateway)
		return
	}
	d := dashboardData{
		CSRF:         se.csrf,
		Role:         se.role,
		Studio:       se.role == "studio",
		GlobalPaused: st.GlobalPaused,
		SandboxOK:    st.SandboxOK,
		BrainState:   st.BrainState,
		CanOnboard:   se.role == "studio" && se.scope == "unscoped",
		Agents:       rows,
	}
	s.populateDashboardMetrics(r.Context(), se, &d)
	s.renderDashboard(w, d)
}

func (s *Server) handleAgentsList(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	st, rows, err := s.fetchStatus(r.Context(), se.cred())
	if err != nil {
		http.Error(w, "failed to load status", http.StatusBadGateway)
		return
	}
	s.renderAgentsList(w, dashboardData{
		CSRF:         se.csrf,
		Role:         se.role,
		Studio:       se.role == "studio",
		GlobalPaused: st.GlobalPaused,
		SandboxOK:    st.SandboxOK,
		CanOnboard:   se.role == "studio" && se.scope == "unscoped",
		Agents:       rows,
	})
}

func (s *Server) handleAgentView(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agentID := r.PathValue("agent")
	if !ValidID(agentID) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return
	}
	code, bizData, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/business", nil)
	if err != nil {
		http.Error(w, "admin unreachable", http.StatusBadGateway)
		return
	}
	if code == http.StatusNotFound || code == http.StatusForbidden {
		http.Error(w, "agent not found", http.StatusNotFound)
		return
	}
	if !panelAPIOK(w, code, nil) {
		return
	}
	var biz config.Business
	if err := json.Unmarshal(bizData, &biz); err != nil {
		http.Error(w, "Invalid business profile response.", http.StatusBadGateway)
		return
	}
	editable := s.editableBusinessFields(r.Context(), se, agentID)
	view := agentViewData{
		CSRF:               se.csrf,
		AgentID:            agentID,
		Business:           biz,
		Editable:           editable,
		BusinessLocked:     len(editable) < len(businessFormFields),
		Role:               se.role,
		Studio:             se.role == "studio",
		CanOnboard:         se.role == "studio" && se.scope == "unscoped",
		Tones:              config.ValidTones(),
		Notice:             r.URL.Query().Get("notice"),
		CostTodayFormatted: "$0.00",
		BudgetSubtitle:     "No daily budget set",
	}
	if st, _, err := s.fetchStatus(r.Context(), se.cred()); err == nil {
		if t, ok := st.Tenants[agentID]; ok {
			view.Plan = t.Plan
			view.Paused = t.Paused
			for ch := range t.Channels {
				view.ChannelNames = append(view.ChannelNames, ch)
			}
			sort.Strings(view.ChannelNames)
		}
	}
	today := s.now().UTC().Format(time.DateOnly)
	if code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/usage?days=1", nil); err == nil && code == http.StatusOK {
		var u usageReply
		if json.Unmarshal(data, &u) == nil {
			if u.RequestsUsed != nil {
				view.HostedUsage = &hostedUsage{}
				view.HostedUsage.add(*u.RequestsUsed, u.RequestsLimit)
			}
			var costMicro int64
			for _, row := range u.Usage {
				if row.Day == today {
					view.MessagesToday += row.Requests
					costMicro += row.CostMicroUSD
				}
			}
			view.CostTodayFormatted = fmt.Sprintf("$%.2f", float64(costMicro)/1_000_000.0)
		}
	}
	if se.role == "studio" {
		if code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/budget", nil); err == nil && code == http.StatusOK {
			var b struct {
				DailyUSD float64 `json:"daily_usd"`
			}
			if json.Unmarshal(data, &b) == nil && b.DailyUSD > 0 {
				view.BudgetSubtitle = fmt.Sprintf("of $%.2f daily budget", b.DailyUSD)
			}
		}
		if code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/conversations", nil); err == nil && code == http.StatusOK {
			var cv struct {
				Conversations []convPreview `json:"conversations"`
			}
			if json.Unmarshal(data, &cv) == nil {
				for _, c := range cv.Conversations {
					if c.LastActivity > view.LastActivity {
						view.LastActivity = c.LastActivity
					}
				}
			}
		}
	}
	s.renderAgent(w, view)
}

func (s *Server) handleAgentPause(w http.ResponseWriter, r *http.Request) {
	s.handleAgentToggle(w, r, "pause")
}

func (s *Server) handleAgentResume(w http.ResponseWriter, r *http.Request) {
	s.handleAgentToggle(w, r, "resume")
}

func (s *Server) handleAgentToggle(w http.ResponseWriter, r *http.Request, action string) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agentID := r.PathValue("agent")
	if !ValidID(agentID) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return
	}
	if !s.verifyPOST(w, r, se) {
		return
	}
	code, _, err := s.callAdmin(r.Context(), se.cred(), http.MethodPost, fmt.Sprintf("/v1/agents/%s/%s", agentID, action), nil)
	if err != nil || code >= 400 {
		http.Error(w, "action failed", http.StatusBadRequest)
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agentID+"?notice="+action+"d", http.StatusSeeOther)
}

// businessFormFields are the business settings the profile form carries.
var businessFormFields = []string{"name", "description", "address", "phone", "payment_methods", "delivery_info", "tone"}

// editableBusinessFields is the set of form fields the session may change. A
// studio session may change all of them; a client only what its plan allows, as
// reported by GET client-settings. Any failure leaves the client with none.
func (s *Server) editableBusinessFields(ctx context.Context, se *sessionEntry, agentID string) map[string]bool {
	out := map[string]bool{}
	if se.role != "client" {
		for _, k := range businessFormFields {
			out[k] = true
		}
		return out
	}
	code, data, err := s.callAdmin(ctx, se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/client-settings", nil)
	if err != nil || code != http.StatusOK {
		return out
	}
	var v struct {
		Editable []string `json:"editable"`
	}
	if json.Unmarshal(data, &v) != nil {
		return out
	}
	for _, k := range v.Editable {
		if slices.Contains(businessFormFields, k) {
			out[k] = true
		}
	}
	return out
}

func (s *Server) handleAgentBusiness(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agentID := r.PathValue("agent")
	if !ValidID(agentID) {
		http.Error(w, "invalid agent id", http.StatusBadRequest)
		return
	}
	if !s.verifyPOST(w, r, se) {
		return
	}
	// Start from the stored profile so hours, FAQ and every field the form does
	// not carry (or the plan does not let a client edit) are kept as they are.
	biz := config.DefaultBusiness()
	gcode, cur, gerr := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agentID+"/business", nil)
	if gerr != nil || gcode >= 400 || json.Unmarshal(cur, &biz) != nil {
		http.Error(w, "failed to save business profile", http.StatusBadRequest)
		return
	}
	editable := s.editableBusinessFields(r.Context(), se, agentID)
	for key, dst := range map[string]*string{
		"name": &biz.Name, "description": &biz.Description, "address": &biz.Address, "phone": &biz.Phone,
		"payment_methods": &biz.PaymentMethods, "delivery_info": &biz.DeliveryInfo, "tone": &biz.Tone,
	} {
		if editable[key] {
			*dst = r.PostFormValue(key)
		}
	}
	if biz.Tone == "" {
		biz.Tone = "formal"
	}
	code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodPut, "/v1/agents/"+agentID+"/business", biz)
	if err != nil || code >= 400 {
		http.Error(w, "failed to save business profile", http.StatusBadRequest)
		return
	}
	var result struct {
		ReloadError string `json:"reload_error"`
	}
	notice := "saved"
	if json.Unmarshal(data, &result) == nil && result.ReloadError != "" {
		notice = "reload-required"
	}
	http.Redirect(w, r, "/panel/agents/"+agentID+"?notice="+notice, http.StatusSeeOther)
}
