package admin

import (
	"net/http"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/events"
)

// TestPublicRoutesAreExactlyThePairingPair proves no route besides the two
// device bootstrap routes is reachable without a credential.
func TestPublicRoutesAreExactlyThePairingPair(t *testing.T) {
	e := newDevEnv(t)
	var public []string
	for pattern, roles := range e.s.RouteRoles() {
		if roles == "public" {
			public = append(public, pattern)
		}
	}
	sort.Strings(public)
	want := []string{"POST /v1/devices/pair", "POST /v1/devices/token"}
	if !slices.Equal(public, want) {
		t.Fatalf("public routes = %v, want %v", public, want)
	}
}

// TestRouteScopes_EveryAuthenticatedRouteHasExactlyOneScope pins the
// route -> scope mapping, including the "unmapped means write" default.
func TestRouteScopes_EveryAuthenticatedRouteHasExactlyOneScope(t *testing.T) {
	e := newDevEnv(t)
	scopes := e.s.RouteScopes()
	for pattern, roles := range e.s.RouteRoles() {
		sc, ok := scopes[pattern]
		if roles == "public" {
			if ok {
				t.Errorf("%s: public route has scope %q", pattern, sc)
			}
			continue
		}
		if !ok || sc == "" {
			t.Errorf("%s: no scope", pattern)
		}
	}
	for pattern, want := range map[string]string{
		"GET /v1/events":                                    "events",
		"POST /v1/devices/{id}/push":                        "push",
		"DELETE /v1/devices/{id}/push":                      "push",
		"POST /v1/agents/{agent}/approvals/{approval}":      "approvals",
		"GET /v1/agents/{agent}/approvals":                  "read",
		"GET /v1/agents/{agent}/handoffs":                   "handoff",
		"POST /v1/agents/{agent}/handoffs/{conversation}":   "handoff",
		"DELETE /v1/agents/{agent}/handoffs/{conversation}": "handoff",
		"GET /v1/status":                                    "read",
		"GET /v1/devices":                                   "read",
		"DELETE /v1/devices/{id}":                           "write",
		"POST /v1/pause":                                    "write",
		"PUT /v1/agents/{agent}/business":                   "write",
	} {
		if scopes[pattern] != want {
			t.Errorf("%s: scope %q, want %q", pattern, scopes[pattern], want)
		}
	}
	if got := requiredScope("PATCH /v1/never/seen"); got != "write" {
		t.Errorf("unmapped route scope = %q, want write", got)
	}
}

// TestRouteScopes_AllRoutesPinned classifies every registered route. A new
// route fails here until it is added, so no GET silently gets the default
// "read" scope.
func TestRouteScopes_AllRoutesPinned(t *testing.T) {
	want := map[string]string{
		"GET /v1/events": "events",
		"GET /v1/status": "read", "GET /v1/agents": "read", "GET /v1/branding": "read",
		"GET /v1/agents/{agent}/client-settings": "read", "GET /v1/agents/{agent}": "read",
		"GET /v1/agents/{agent}/profiles": "read", "GET /v1/agents/{agent}/routes": "read",
		"GET /v1/agents/{agent}/usage": "read", "GET /v1/agents/{agent}/report": "read",
		"GET /v1/agents/{agent}/approvals": "read", "GET /v1/agents/{agent}/conversations": "read",
		"GET /v1/agents/{agent}/conversations/{conversation}/messages": "read", "GET /v1/devices": "read",
		"POST /v1/devices/{id}/push": "push", "DELETE /v1/devices/{id}/push": "push",
		"POST /v1/agents/{agent}/approvals/{approval}": "approvals",
		"GET /v1/agents/{agent}/payments":              "read", "GET /v1/agents/{agent}/payments/{payment}": "read",
		"POST /v1/agents/{agent}/payments/{payment}/decision": "approvals",
		"GET /v1/agents/{agent}/orders":                       "read", "GET /v1/agents/{agent}/appointments": "read",
		"GET /v1/agents/{agent}/campaigns/{campaign}": "read", "GET /v1/agents/{agent}/reports/sales": "read",
		"PUT /v1/agents/{agent}/handoffs/{conversation}/assign": "handoff",
		"GET /v1/agents/{agent}/handoffs":                       "handoff", "POST /v1/agents/{agent}/handoffs/{conversation}": "handoff",
		"POST /v1/agents/{agent}/handoffs/{conversation}/messages": "handoff", "DELETE /v1/agents/{agent}/handoffs/{conversation}": "handoff",
		"GET /v1/agents/{agent}/whatsapp": "write",
		"PUT /v1/agents/{agent}/whatsapp": "write",
		"POST /v1/devices/codes":          "write",
		// Sensitive GETs need write.
		"GET /v1/agents/{agent}/channels/wa-bridge/{account}/pair": "write",
		"GET /v1/agents/{agent}/config":                            "write", "GET /v1/agents/{agent}/config-view": "write",
		"GET /v1/agents/{agent}/profiles/{profile}/policy": "write", "GET /v1/agents/{agent}/contacts/{contact}/export": "write",
		"GET /v1/agents/{agent}/logs": "write", "GET /v1/agents/{agent}/contacts": "write", "GET /v1/agents/{agent}/keys": "write",
		"GET /v1/agents/{agent}/kb": "write", "GET /v1/agents/{agent}/budget": "write", "GET /v1/agents/{agent}/keys/{provider}": "write", "GET /v1/agents/{agent}/channels": "write",
		"GET /v1/agents/{agent}/business": "write", "GET /v1/support-requests": "write",
		"GET /v1/agents/{agent}/usage/cloudapi": "write", "GET /v1/agents/{agent}/cloudapi/templates/{key}": "write",
	}
	e := newInProcessDevEnv(t, events.Options{}, 0, nil)
	scopes := e.s.RouteScopes()
	for pattern, sc := range scopes {
		method, _, _ := strings.Cut(pattern, " ")
		exp, pinned := want[pattern]
		if !pinned {
			if method == http.MethodGet {
				t.Errorf("%s: unclassified GET (scope %q): add it to the table", pattern, sc)
				continue
			}
			exp = "write" // every other unlisted mutating route is write
		}
		if sc != exp {
			t.Errorf("%s: scope %q, want %q", pattern, sc, exp)
		}
	}
	for pattern := range want {
		if _, ok := scopes[pattern]; !ok {
			t.Errorf("%s pinned but not registered", pattern)
		}
	}
}

func TestDeviceAuth_DefaultScopeStudioDeviceCannotFetchPairingQR(t *testing.T) {
	e := newDevEnv(t)
	d := e.device(t, devices.RoleStudio, "") // default scopes: events, read, handoff, push
	for _, path := range []string{
		"/v1/agents/own/channels/wa-bridge/main/pair",
		"/v1/agents/own/config",
		"/v1/agents/own/logs",
		"/v1/agents/own/contacts/c1/export",
	} {
		if w := e.call(http.MethodGet, path, d.tok, nil); w.Code != http.StatusForbidden {
			t.Errorf("GET %s with default scopes: %d, want 403", path, w.Code)
		}
	}
	if w := e.call(http.MethodGet, "/v1/status", d.tok, nil); w.Code != http.StatusOK {
		t.Errorf("status with read: %d", w.Code)
	}
}
