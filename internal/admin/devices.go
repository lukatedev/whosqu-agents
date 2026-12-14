package admin

import (
	"context"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/push"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

const (
	deviceCodesPattern = "POST /v1/devices/codes"
	pairPattern        = "POST /v1/devices/pair"
	tokenPattern       = "POST /v1/devices/token"

	// maxPublicBody bounds the unauthenticated device routes.
	maxPublicBody = 8 << 10

	rolePublic = "public"
)

// readRoutes is the explicit allowlist of GET routes a "read" device (a default
// scope) may call: benign views the mobile app needs. Every other GET, such as
// the live pairing QR, config, policy, exports, logs or keys, needs write, and
// so does any route added later until it is classified here.
var readRoutes = map[string]bool{
	"GET /v1/status":                                               true,
	"GET /v1/branding":                                             true,
	"GET /v1/agents/{agent}/client-settings":                       true,
	"GET /v1/agents":                                               true,
	"GET /v1/agents/{agent}":                                       true,
	"GET /v1/agents/{agent}/profiles":                              true,
	"GET /v1/agents/{agent}/routes":                                true,
	"GET /v1/agents/{agent}/usage":                                 true,
	"GET /v1/agents/{agent}/report":                                true,
	"GET /v1/agents/{agent}/approvals":                             true,
	"GET /v1/agents/{agent}/payments":                              true,
	"GET /v1/agents/{agent}/payments/{payment}":                    true,
	"GET /v1/agents/{agent}/orders":                                true,
	"GET /v1/agents/{agent}/appointments":                          true,
	"GET /v1/agents/{agent}/conversations":                         true,
	"GET /v1/agents/{agent}/conversations/{conversation}/messages": true,
	"GET /v1/devices":                                              true,
	// Counts only (no contact ids or text); studio-only through the role table.
	"GET /v1/agents/{agent}/campaigns/{campaign}": true,
	// Counts, product codes and a rating average only.
	"GET /v1/agents/{agent}/reports/sales": true,
}

// requiredScope maps a route to the single device capability scope it needs.
// Anything not explicitly mapped needs write, the broadest scope.
func requiredScope(pattern string) string {
	method, path, _ := strings.Cut(pattern, " ")
	switch {
	case pattern == eventsPattern:
		return devices.ScopeEvents
	case strings.HasPrefix(path, "/v1/devices/{id}/push"):
		return devices.ScopePush
	case method == http.MethodPost && strings.Contains(path, "/approvals/{approval}"):
		return devices.ScopeApprovals
	case method == http.MethodPost && strings.HasSuffix(path, "/payments/{payment}/decision"):
		return devices.ScopeApprovals
	case strings.Contains(path, "/handoffs"):
		return devices.ScopeHandoff
	case method == http.MethodGet && readRoutes[pattern]:
		return devices.ScopeRead
	}
	return devices.ScopeWrite
}

// RouteScopes returns a copy of the route -> required device scope map. Public
// routes have no entry.
func (s *Server) RouteScopes() map[string]string {
	out := make(map[string]string, len(s.routeScopes))
	for k, v := range s.routeScopes {
		out[k] = v
	}
	return out
}

func (s *Server) registerDeviceRoutes() {
	s.handlePublic(pairPattern, s.limiter, s.publicPair)
	s.handlePublic(tokenPattern, s.tokenLimiter, s.publicToken)
	s.handle(deviceCodesPattern, "studio-unscoped", s.handleCreateDeviceCode)
	s.handle("GET /v1/devices", "studio,client", s.handleListDevices)
	s.handle("DELETE /v1/devices/{id}", "studio,client", s.handleRevokeDevice)
	s.handle("POST /v1/devices/{id}/push", "studio,client", s.handleSetPush)
	s.handle("DELETE /v1/devices/{id}/push", "studio,client", s.handleDeletePush)
}

func (s *Server) authenticateDevice(ctx context.Context, raw string) (Principal, bool, error) {
	dp, ok, err := s.devices.Authenticate(ctx, raw)
	if err != nil || !ok {
		return Principal{}, false, err
	}
	return Principal{
		TokenID: dp.DeviceID, Name: "device", Role: string(dp.Role), Scope: string(dp.Scope),
		TenantID: core.TenantID(dp.TenantID), DeviceID: dp.DeviceID, DeviceTokenID: dp.TokenID,
		Scopes: dp.Scopes,
	}, true, nil
}

// ---- unauthenticated routes -------------------------------------------------

var errPublic = errors.New("request failed")

// handlePublic registers a route that needs no credential. Every failure is the
// same 401, so a caller learns nothing about codes, devices or keys; attempts
// are rate limited per source (IPv6 by /64). Pairing also has a global cap
// against code guessing; token refresh has none, so a flood from many sources
// cannot lock out legitimate devices, and the two never share buckets.
func (s *Server) handlePublic(pattern string, lim *devices.AttemptLimiter, fn func(*http.Request) (any, Principal, error)) {
	s.routeRoles[pattern] = rolePublic
	s.mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		ip, _, err := net.SplitHostPort(r.RemoteAddr)
		if err != nil {
			ip = r.RemoteAddr
		}
		if !lim.Allow(devices.SourceKey(ip)) {
			s.auditPublicFailure(r.Context(), pattern, http.StatusTooManyRequests)
			w.Header().Set("Retry-After", "60")
			writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "too many requests"})
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, maxPublicBody)
		res, p, err := fn(r)
		if err != nil {
			s.auditPublicFailure(r.Context(), pattern, http.StatusUnauthorized)
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
			return
		}
		if p.TokenID != "" {
			s.auditDecision(r.Context(), p, pattern, r.URL.Path, http.StatusOK)
		}
		writeJSON(w, http.StatusOK, res)
	})
}

// auditPublicFailure records at most one failure row per second so an
// unauthenticated flood cannot grow the audit log.
func (s *Server) auditPublicFailure(ctx context.Context, pattern string, code int) {
	s.pubMu.Lock()
	now := time.Now()
	if now.Sub(s.lastPub) < time.Second {
		s.pubMu.Unlock()
		return
	}
	s.lastPub = now
	s.pubMu.Unlock()
	s.auditDecision(ctx, Principal{}, pattern, "device-auth", code)
}

func decodeB64(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

func (s *Server) publicPair(r *http.Request) (any, Principal, error) {
	var in struct {
		Code      string `json:"code"`
		Name      string `json:"name"`
		PublicKey string `json:"public_key"`
		Signature string `json:"signature"`
	}
	if err := decodeJSON(r, &in); err != nil {
		return nil, Principal{}, errPublic
	}
	pub, err1 := decodeB64(in.PublicKey)
	sig, err2 := decodeB64(in.Signature)
	if err1 != nil || err2 != nil {
		return nil, Principal{}, errPublic
	}
	d, err := s.devices.Pair(r.Context(), in.Code, in.Name, pub, sig)
	if err != nil {
		return nil, Principal{}, errPublic
	}
	return deviceView(d), Principal{TokenID: d.ID, Role: string(d.Role)}, nil
}

func (s *Server) publicToken(r *http.Request) (any, Principal, error) {
	var in struct {
		DeviceID  string `json:"device_id"`
		Nonce     string `json:"nonce"`
		Signature string `json:"signature"`
	}
	if err := decodeJSON(r, &in); err != nil || in.DeviceID == "" || len(in.DeviceID) > 64 {
		return nil, Principal{}, errPublic
	}
	if in.Nonce == "" {
		if in.Signature != "" {
			return nil, Principal{}, errPublic
		}
		// Stateless and database-free: unknown, revoked and live devices look alike.
		nonce, exp := s.devices.Challenge(in.DeviceID)
		return map[string]string{"nonce": nonce, "expires_at": exp.UTC().Format(time.RFC3339)}, Principal{}, nil
	}
	sig, err := decodeB64(in.Signature)
	if err != nil {
		return nil, Principal{}, errPublic
	}
	tok, exp, err := s.devices.Token(r.Context(), in.DeviceID, in.Nonce, sig)
	if err != nil {
		return nil, Principal{}, errPublic
	}
	return map[string]string{"token": tok, "expires_at": exp.UTC().Format(time.RFC3339)},
		Principal{TokenID: in.DeviceID}, nil
}

// ---- device management ------------------------------------------------------

type deviceCodeRequest struct {
	Role     devices.Role `json:"role"`
	TenantID string       `json:"tenant_id"`
	Scopes   []string     `json:"scopes"`
}

type deviceCodeJSON struct {
	Code      string `json:"code"`
	ExpiresAt string `json:"expires_at"`
	deviceCodeRequest
}

func (s *Server) handleCreateDeviceCode(r *http.Request) (any, error) {
	if principalFrom(r).IsDevice() {
		return nil, errStatus(http.StatusForbidden, "forbidden")
	}
	var in deviceCodeRequest
	if err := decodeJSON(r, &in); err != nil {
		return nil, err
	}
	issued, err := s.devices.CreateCodeDetails(r.Context(), in.Role, in.TenantID, in.Scopes)
	switch {
	case errors.Is(err, devices.ErrUnknownTenant):
		return nil, errStatus(http.StatusNotFound, "not found")
	case errors.Is(err, devices.ErrInvalid):
		return nil, errStatus(http.StatusBadRequest, "invalid device role, tenant or scopes")
	case err != nil:
		return nil, err
	}
	in.Scopes = issued.Scopes
	return deviceCodeJSON{Code: issued.Code, ExpiresAt: issued.ExpiresAt.Format(time.RFC3339), deviceCodeRequest: in}, nil
}

type pushInfo struct {
	Kind string `json:"kind"`
	Host string `json:"host"` // never the endpoint itself: it is a capability
}

type deviceJSON struct {
	ID        string    `json:"id"`
	Name      string    `json:"name"`
	Role      string    `json:"role"`
	Scope     string    `json:"scope"`
	TenantID  string    `json:"tenant_id,omitempty"`
	Scopes    []string  `json:"scopes"`
	CreatedAt string    `json:"created_at"`
	LastSeen  string    `json:"last_seen,omitempty"`
	RevokedAt string    `json:"revoked_at,omitempty"`
	Push      *pushInfo `json:"push,omitempty"`
}

func deviceView(d devices.Device) deviceJSON {
	j := deviceJSON{ID: d.ID, Name: d.Name, Role: string(d.Role), Scope: string(d.Scope), TenantID: d.TenantID,
		Scopes: d.Scopes, CreatedAt: d.CreatedAt.UTC().Format(time.RFC3339)}
	if !d.LastSeen.IsZero() {
		j.LastSeen = d.LastSeen.UTC().Format(time.RFC3339)
	}
	if !d.RevokedAt.IsZero() {
		j.RevokedAt = d.RevokedAt.UTC().Format(time.RFC3339)
	}
	return j
}

func endpointHost(endpoint string) string {
	u, err := url.Parse(endpoint)
	if err != nil {
		return ""
	}
	return u.Hostname()
}

// canSeeDevice is the single tenant rule for device routes: unscoped studio
// sees all, a tenant-bound studio sees its tenant's devices, a client token its
// tenant's client devices, a client device only itself, a lead nothing.
func canSeeDevice(p Principal, d devices.Device) bool {
	switch {
	case p.IsUnscopedStudio():
		return true
	case p.TenantID == "":
		return false
	case p.Role == RoleClient && p.IsDevice():
		return d.ID == p.DeviceID
	case p.Role == RoleClient:
		return d.Role == devices.RoleClient && d.TenantID == string(p.TenantID)
	case p.Role == RoleStudio && p.Scope == ScopeTenant:
		return d.TenantID == string(p.TenantID)
	}
	return false
}

func (s *Server) handleListDevices(r *http.Request) (any, error) {
	p := principalFrom(r)
	all, err := s.devices.List(r.Context(), devices.Filter{IncludeRevoked: true})
	if err != nil {
		return nil, err
	}
	out := []deviceJSON{}
	for _, d := range all {
		if !canSeeDevice(p, d) {
			continue
		}
		j := deviceView(d)
		if row, err := s.devices.GetPush(r.Context(), d.ID); err == nil {
			j.Push = &pushInfo{Kind: string(row.Kind), Host: endpointHost(row.Endpoint)}
		}
		out = append(out, j)
	}
	return map[string]any{"devices": out}, nil
}

var errDeviceNotFound = errStatus(http.StatusNotFound, "not found")

// visibleDevice loads a device the caller may act on. Missing and foreign ids
// are the same error.
func (s *Server) visibleDevice(r *http.Request, id string) (devices.Device, error) {
	d, err := s.devices.Get(r.Context(), id)
	if errors.Is(err, devices.ErrNotFound) {
		return devices.Device{}, errDeviceNotFound
	}
	if err != nil {
		return devices.Device{}, err
	}
	if !canSeeDevice(principalFrom(r), d) {
		return devices.Device{}, errDeviceNotFound
	}
	return d, nil
}

func (s *Server) handleRevokeDevice(r *http.Request) (any, error) {
	d, err := s.visibleDevice(r, r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	if err := s.devices.Revoke(r.Context(), d.ID); err != nil {
		if errors.Is(err, devices.ErrNotFound) {
			return nil, errDeviceNotFound
		}
		return nil, err
	}
	return nil, nil
}

// pushDevice loads the device a push route targets: the device itself, an
// unscoped write-scoped studio device, or an unscoped studio token; everyone
// else sees a plain 404.
func (s *Server) pushDevice(r *http.Request) (devices.Device, error) {
	p, id := principalFrom(r), r.PathValue("id")
	switch {
	case p.IsDevice():
		// A device manages its own row; another device's only an unscoped
		// studio device that holds the broad write scope.
		if p.DeviceID != id && !(p.IsUnscopedStudio() && slices.Contains(p.Scopes, devices.ScopeWrite)) {
			return devices.Device{}, errDeviceNotFound
		}
	case !p.IsUnscopedStudio():
		return devices.Device{}, errDeviceNotFound
	}
	d, err := s.devices.Get(r.Context(), id)
	if errors.Is(err, devices.ErrNotFound) || (err == nil && !d.RevokedAt.IsZero()) {
		return devices.Device{}, errDeviceNotFound
	}
	return d, err
}

func (s *Server) handleSetPush(r *http.Request) (any, error) {
	d, err := s.pushDevice(r)
	if err != nil {
		return nil, err
	}
	var in struct {
		Kind     string `json:"kind"`
		Endpoint string `json:"endpoint"`
	}
	if err := decodeJSON(r, &in); err != nil {
		return nil, errStatus(http.StatusBadRequest, "invalid push registration")
	}
	switch in.Kind {
	case push.KindUnifiedPush, push.KindNtfy, push.KindWebhook:
	default:
		return nil, errStatus(http.StatusBadRequest, "invalid push registration")
	}
	// The endpoint is a capability URL: neither it nor the validator's reason
	// is echoed, logged or audited.
	if push.ValidateEndpoint(in.Kind, in.Endpoint) != nil {
		return nil, errStatus(http.StatusBadRequest, "invalid push registration")
	}
	var master []byte
	if in.Kind == push.KindWebhook {
		if s.opts.PushMaster == nil {
			return nil, errStatus(http.StatusServiceUnavailable, "webhook push unavailable")
		}
		if master, err = s.opts.PushMaster(r.Context()); err != nil || len(master) == 0 {
			return nil, errStatus(http.StatusServiceUnavailable, "webhook push unavailable")
		}
	}
	row, err := s.devices.SetPush(r.Context(), d.ID, devices.PushKind(in.Kind), in.Endpoint)
	switch {
	case errors.Is(err, devices.ErrNotFound):
		return nil, errDeviceNotFound
	case errors.Is(err, devices.ErrInvalid):
		return nil, errStatus(http.StatusBadRequest, "invalid push registration")
	case err != nil:
		return nil, errors.New("push registration failed")
	}
	out := map[string]string{"kind": in.Kind, "host": endpointHost(in.Endpoint)}
	if in.Kind == push.KindWebhook {
		// Shown once; the receiver verifies signatures with it.
		out["secret"] = hex.EncodeToString(push.DeriveSecret(master, d.ID, row.Salt))
	}
	return out, nil
}

func (s *Server) handleDeletePush(r *http.Request) (any, error) {
	d, err := s.pushDevice(r)
	if err != nil {
		return nil, err
	}
	if err := s.devices.DeletePush(r.Context(), d.ID); err != nil {
		return nil, errors.New("push removal failed")
	}
	return nil, nil
}
