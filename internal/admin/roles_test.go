package admin

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

// TestF095RouteIsolation enforces Project Rule 4: every registered admin route
// declares its roles, is listed in this isolation table, rejects unauthorized
// roles with 403, enforces studio-unscoped on structural/sensitive routes, and
// returns indistinguishable 404s when scoped tokens access foreign tenants.
func TestF095RouteIsolation(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	home := config.Home(t.TempDir())
	for _, id := range []string{"own", "foreign"} {
		if err := os.MkdirAll(filepath.Join(string(home), "agents", id), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	s, err := New(Options{Home: home, EngineDB: db})
	if err != nil {
		t.Fatal(err)
	}

	expected := map[string]string{
		"GET /v1/status":                                             "studio,lead,client",
		"GET /v1/branding":                                           "studio,lead,client",
		"GET /v1/agents/{agent}/client-settings":                     "studio,client",
		"PUT /v1/agents/{agent}/client-settings":                     "studio,client",
		"GET /v1/events":                                             "studio,lead,client",
		"POST /v1/pause":                                             "studio-unscoped",
		"POST /v1/resume":                                            "studio-unscoped",
		"GET /v1/agents":                                             "studio,lead",
		"POST /v1/agents":                                            "studio-unscoped",
		"GET /v1/agents/{agent}":                                     "studio",
		"DELETE /v1/agents/{agent}":                                  "studio-unscoped",
		"POST /v1/agents/{agent}/reload":                             "studio",
		"GET /v1/agents/{agent}/config-view":                         "studio-unscoped",
		"GET /v1/agents/{agent}/config":                              "studio-unscoped",
		"PUT /v1/agents/{agent}/config":                              "studio-unscoped",
		"GET /v1/agents/{agent}/profiles":                            "studio,client",
		"PUT /v1/agents/{agent}/profiles/{profile}":                  "studio-unscoped",
		"DELETE /v1/agents/{agent}/profiles/{profile}":               "studio-unscoped",
		"GET /v1/agents/{agent}/profiles/{profile}/policy":           "studio-unscoped",
		"PUT /v1/agents/{agent}/profiles/{profile}/policy":           "studio-unscoped",
		"POST /v1/agents/{agent}/profiles/{profile}/policy/simulate": "studio-unscoped",
		"GET /v1/agents/{agent}/routes":                              "studio",
		"POST /v1/agents/{agent}/routes":                             "studio-unscoped",
		"DELETE /v1/agents/{agent}/routes/{number}":                  "studio-unscoped",
		"GET /v1/agents/{agent}/channels":                            "studio",
		"PUT /v1/agents/{agent}/channels/{type}/{account}":           "studio-unscoped",
		"DELETE /v1/agents/{agent}/channels/{type}/{account}":        "studio-unscoped",
		"POST /v1/agents/{agent}/channels/wa-bridge/{account}/pair":  "studio-unscoped",
		"GET /v1/agents/{agent}/channels/wa-bridge/{account}/pair":   "studio-unscoped",
		"POST /v1/agents/{agent}/pause":                              "studio,client",
		"POST /v1/agents/{agent}/resume":                             "studio,client",
		"GET /v1/agents/{agent}/business":                            "studio,client",
		"PUT /v1/agents/{agent}/business":                            "studio,client",
		"GET /v1/agents/{agent}/logs":                                "studio",
		"GET /v1/agents/{agent}/usage":                               "studio,lead,client",
		"GET /v1/agents/{agent}/usage/cloudapi":                      "studio,lead,client",
		"GET /v1/agents/{agent}/report":                              "studio,lead,client",
		"GET /v1/agents/{agent}/budget":                              "studio",
		"PUT /v1/agents/{agent}/budget":                              "studio-unscoped",
		"GET /v1/support-requests":                                   "studio-unscoped",
		"POST /v1/support-requests/{request}/done":                   "studio-unscoped",
		"POST /v1/agents/{agent}/cloudapi/templates":                 "studio",
		"GET /v1/agents/{agent}/cloudapi/templates/{key}":            "studio",
		"GET /v1/agents/{agent}/approvals":                           "studio,client",
		"POST /v1/agents/{agent}/approvals/{approval}":               "studio-unscoped",
		"GET /v1/agents/{agent}/payments":                            "studio,client",
		"GET /v1/agents/{agent}/payments/{payment}":                  "studio,client",
		"POST /v1/agents/{agent}/payments/{payment}/decision":        "studio-unscoped",
		"POST /v1/agents/{agent}/payments/confirmations":             "studio-unscoped",
		"GET /v1/agents/{agent}/orders":                              "studio,client",
		"GET /v1/agents/{agent}/appointments":                        "studio,client",
		"POST /v1/agents/{agent}/campaigns":                          "studio",
		"GET /v1/agents/{agent}/reports/sales":                       "studio,client",
		"GET /v1/agents/{agent}/campaigns/{campaign}":                "studio",
		"PUT /v1/agents/{agent}/contacts/{contact}/tags":             "studio",
		// client tokens may only set "cancelled"; the handler returns 403 otherwise (TestOrders_ClientCannotRunStaffTransitions).
		"PUT /v1/agents/{agent}/orders/{order}/status":                 "studio,client",
		"PUT /v1/agents/{agent}/appointments/{appointment}/status":     "studio,client",
		"GET /v1/agents/{agent}/kb":                                    "studio",
		"POST /v1/agents/{agent}/kb/ingest":                            "studio",
		"POST /v1/agents/{agent}/kb/upload":                            "studio",
		"DELETE /v1/agents/{agent}/kb/{document}":                      "studio",
		"GET /v1/agents/{agent}/contacts":                              "studio",
		"GET /v1/agents/{agent}/contacts/{contact}/export":             "studio",
		"PATCH /v1/agents/{agent}/contacts/{contact}":                  "studio",
		"DELETE /v1/agents/{agent}/contacts/{contact}":                 "studio",
		"PUT /v1/agents/{agent}/contacts/{contact}/vip":                "studio,client",
		"GET /v1/agents/{agent}/conversations":                         "studio",
		"GET /v1/agents/{agent}/conversations/{conversation}/messages": "studio",
		"GET /v1/agents/{agent}/handoffs":                              "studio",
		"POST /v1/agents/{agent}/handoffs/{conversation}":              "studio",
		"POST /v1/agents/{agent}/handoffs/{conversation}/messages":     "studio",
		"DELETE /v1/agents/{agent}/handoffs/{conversation}":            "studio",
		"PUT /v1/agents/{agent}/handoffs/{conversation}/assign":        "studio",
		"GET /v1/agents/{agent}/keys":                                  "studio,client",
		"GET /v1/agents/{agent}/keys/{provider}":                       "studio,client",
		"PUT /v1/agents/{agent}/keys/{provider}":                       "studio,client",
		"POST /v1/agents/{agent}/keys/{provider}/verify":               "studio,client",
		"DELETE /v1/agents/{agent}/keys/{provider}":                    "studio,client",
		"POST /v1/agents/onboard":                                      "studio-unscoped",
		"POST /v1/agents/{agent}/onboarding/client-token":              "studio-unscoped",
		"POST /v1/agents/{agent}/ask":                                  "studio-unscoped",
		"POST /v1/agents/{agent}/simulate":                             "studio,client",
		"GET /v1/agents/{agent}/whatsapp":                              "studio-unscoped",
		"PUT /v1/agents/{agent}/whatsapp":                              "studio-unscoped",
		"POST /v1/devices/codes":                                       "studio-unscoped",
		"POST /v1/devices/pair":                                        "public",
		"POST /v1/devices/token":                                       "public",
		"GET /v1/devices":                                              "studio,client",
		"DELETE /v1/devices/{id}":                                      "studio,client",
		"POST /v1/devices/{id}/push":                                   "studio,client",
		"DELETE /v1/devices/{id}/push":                                 "studio,client",
	}

	got := s.RouteRoles()
	if len(got) != len(expected) {
		for k := range got {
			if _, ok := expected[k]; !ok {
				t.Errorf("untested registered route: %s (%s)", k, got[k])
			}
		}
		for k := range expected {
			if _, ok := got[k]; !ok {
				t.Errorf("expected route not registered: %s", k)
			}
		}
		t.Fatalf("registered %d routes, expected %d", len(got), len(expected))
	}

	expand := func(pattern, agent string) (string, string) {
		method, path, _ := strings.Cut(pattern, " ")
		path = strings.NewReplacer(
			"{agent}", agent,
			"{profile}", "customer",
			"{number}", "1",
			"{type}", "fake",
			"{account}", "main",
			"{key}", "template:k1",
			"{approval}", "a1",
			"{payment}", "p1",
			"{document}", "d1",
			"{contact}", "c1",
			"{conversation}", "conv1",
			"{provider}", "gemini",
			"{request}", "req1",
			"{id}", "dev_missing",
		).Replace(path)
		return method, path
	}

	// Pre-create tokens for each role once.
	_, leadTok, err := CreateToken(t.Context(), db, "lead", RoleLead)
	if err != nil {
		t.Fatal(err)
	}
	_, clientTok, err := CreateScopedToken(t.Context(), db, "client-own", RoleClient, "own")
	if err != nil {
		t.Fatal(err)
	}
	_, scopedStudioTok, err := CreateScopedToken(t.Context(), db, "studio-own", RoleStudio, "own")
	if err != nil {
		t.Fatal(err)
	}
	roleToks := map[string]string{
		"lead":   leadTok,
		"client": clientTok,
	}

	for pattern, roles := range expected {
		if got[pattern] != roles {
			t.Errorf("%s: roles %q, want %q", pattern, got[pattern], roles)
		}
		if roles == "public" {
			continue // unauthenticated by design; see TestPublicRoutesAreExactlyThePairingPair
		}

		// 1. Disallowed roles must receive 403.
		for role, tok := range roleToks {
			if strings.Contains(","+roles+",", ","+role+",") {
				continue
			}
			method, path := expand(pattern, "own")
			r := httptest.NewRequest(method, "http://localhost"+path, nil)
			r.Header.Set("Authorization", "Bearer "+tok)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s as %s: got %d, want 403", pattern, role, w.Code)
			}
		}

		// 2. studio-unscoped routes must deny scoped studio tokens with 403 (even on own agent!).
		if roles == "studio-unscoped" {
			method, path := expand(pattern, "own")
			r := httptest.NewRequest(method, "http://localhost"+path, nil)
			r.Header.Set("Authorization", "Bearer "+scopedStudioTok)
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if w.Code != http.StatusForbidden {
				t.Errorf("%s as scoped studio on own agent: got %d, want 403", pattern, w.Code)
			}
		}

		// 3. Foreign-agent requests by scoped studio and client tokens must return identical 404.
		if strings.Contains(pattern, "{agent}") && roles != "studio-unscoped" {
			for _, tc := range []struct {
				name, tok string
			}{{"scoped-studio", scopedStudioTok}, {"client", clientTok}} {
				if tc.name == "client" && !strings.Contains(","+roles+",", ",client,") {
					continue
				}
				do := func(ag string) *httptest.ResponseRecorder {
					method, path := expand(pattern, ag)
					r := httptest.NewRequest(method, "http://localhost"+path, nil)
					r.Header.Set("Authorization", "Bearer "+tc.tok)
					w := httptest.NewRecorder()
					s.ServeHTTP(w, r)
					return w
				}
				foreign, missing := do("foreign"), do("missing")
				if foreign.Code != http.StatusNotFound || missing.Code != http.StatusNotFound || foreign.Body.String() != missing.Body.String() {
					t.Errorf("%s (%s): foreign=%d %q missing=%d %q", pattern, tc.name, foreign.Code, foreign.Body.String(), missing.Code, missing.Body.String())
				}
			}
		}
	}
}
