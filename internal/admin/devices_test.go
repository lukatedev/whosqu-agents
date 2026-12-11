package admin

import (
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/internal/push"
)

func (e *devEnv) pairBody(code string, priv ed25519.PrivateKey) map[string]string {
	return map[string]string{"code": code, "name": "phone",
		"public_key": b64(priv.Public().(ed25519.PublicKey)), "signature": b64(pairSig(priv, code))}
}

func TestDevicePair_HTTPFlowAndOneGenericFailure(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Second, func(o *Options) {
		o.PairLimiter = devices.NewAttemptLimiter(1000, 1000, time.Minute, 16, nil)
	})
	code, priv := e.newCodeAndKey(t, devices.RoleClient, "own")
	w := e.call(http.MethodPost, "/v1/devices/pair", "", e.pairBody(code, priv))
	wantCode(t, w, http.StatusOK)
	dev := jsonBody[map[string]any](t, w)
	id, _ := dev["id"].(string)
	if !strings.HasPrefix(id, "dev_") || dev["role"] != "client" || dev["tenant_id"] != "own" {
		t.Fatalf("pair response %v", dev)
	}

	// Challenge, then exchange.
	w = e.call(http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": id})
	wantCode(t, w, http.StatusOK)
	nonce := jsonBody[map[string]string](t, w)["nonce"]
	if nonce == "" {
		t.Fatal("no nonce")
	}
	exchange := func(nonce string, sig []byte) *httpRec {
		return e.call(http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": id, "nonce": nonce, "signature": b64(sig)})
	}
	w = exchange(nonce, tokenSig(priv, id, nonce))
	wantCode(t, w, http.StatusOK)
	tok := jsonBody[map[string]string](t, w)["token"]
	if !strings.HasPrefix(tok, "wsd_") {
		t.Fatalf("token %q", tok)
	}
	w = e.call(http.MethodGet, "/v1/devices", tok, nil)
	wantCode(t, w, http.StatusOK)
	if got := listIDs(t, w); !slices.Equal(got, []string{id}) {
		t.Fatalf("device listing %v", got)
	}

	// Every failure is the same 401 body: replayed code, bad signature, replayed
	// nonce, unknown device, malformed or oversized JSON, unknown field.
	code2, priv2 := e.newCodeAndKey(t, devices.RoleClient, "own")
	badSig := e.pairBody(code2, priv2)
	badSig["signature"] = b64(make([]byte, 64))
	unknown := e.pairBody(code2, priv2)
	unknown["extra"] = "x"
	nonce2, _ := e.ds.Challenge(id)
	fails := map[string]*httpRec{
		"replayed code":     e.call(http.MethodPost, "/v1/devices/pair", "", e.pairBody(code, priv)),
		"bad signature":     e.call(http.MethodPost, "/v1/devices/pair", "", badSig),
		"unknown field":     e.call(http.MethodPost, "/v1/devices/pair", "", unknown),
		"malformed":         e.call(http.MethodPost, "/v1/devices/pair", "", "{nope"),
		"oversized":         e.call(http.MethodPost, "/v1/devices/pair", "", strings.Repeat("a", maxPublicBody+1)),
		"replayed nonce":    exchange(nonce, tokenSig(priv, id, nonce)),
		"wrong signature":   exchange(nonce2, make([]byte, 64)),
		"unknown device":    e.call(http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": "dev_nope", "nonce": nonce2, "signature": b64(make([]byte, 64))}),
		"sig without nonce": e.call(http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": id, "signature": b64(make([]byte, 64))}),
	}
	for name, got := range fails {
		if got.Code != http.StatusUnauthorized || got.Body.String() != fails["replayed code"].Body.String() {
			t.Errorf("%s: %d %q", name, got.Code, got.Body.String())
		}
	}
	// A challenge for an unknown device looks like one for a real device.
	w = e.call(http.MethodPost, "/v1/devices/token", "", map[string]string{"device_id": "dev_unknown"})
	wantCode(t, w, http.StatusOK)

	// Audit holds the device id but never a code, nonce, key or token.
	var rows string
	if err := e.db.QueryRow(`SELECT group_concat(coalesce(token_id,'') || ' ' || action || ' ' || target_redacted, char(10)) FROM admin_audit`).Scan(&rows); err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{code, strings.ReplaceAll(code, "-", ""), nonce, nonce2, tok, b64(priv.Public().(ed25519.PublicKey))} {
		if strings.Contains(rows, secret) {
			t.Fatalf("audit leaks %q", secret)
		}
	}
	// The redactor can rewrite a digit run inside the random id, so compare the prefix.
	if !strings.Contains(rows, id[:len("dev_")+8]+"") || !strings.Contains(rows, "dev_") || !strings.Contains(rows, " POST /v1/devices/pair") {
		t.Fatalf("pair not audited with the device id:\n%s", rows)
	}
}

func TestDevicePair_RateLimitedPerSourceAndGlobally(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Second, func(o *Options) {
		o.PairLimiter = devices.NewAttemptLimiter(3, 5, time.Minute, 16, func() time.Time { return time.Unix(1_800_000_000, 0) })
	})
	body := map[string]string{"code": "x"}
	// The body is invalid, so an allowed attempt answers 401 and a limited one 429.
	for i := range 3 {
		if w := e.callFrom("192.0.2.1:1", http.MethodPost, "/v1/devices/pair", "", body); w.Code != http.StatusUnauthorized {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	w := e.callFrom("192.0.2.1:2", http.MethodPost, "/v1/devices/pair", "", body)
	if w.Code != http.StatusTooManyRequests || w.Header().Get("Retry-After") == "" {
		t.Fatalf("per-source limit: %d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	// Another source still has budget; the global budget (5) then runs out.
	for i, ip := range []string{"192.0.2.2:1", "192.0.2.3:1"} {
		if w := e.callFrom(ip, http.MethodPost, "/v1/devices/pair", "", body); w.Code != http.StatusUnauthorized {
			t.Fatalf("other source %d: %d", i, w.Code)
		}
	}
	if w := e.callFrom("192.0.2.4:1", http.MethodPost, "/v1/devices/pair", "", body); w.Code != http.StatusTooManyRequests {
		t.Fatalf("global limit: %d", w.Code)
	}
}

func TestDeviceToken_FloodFromManySourcesDoesNotBlockLegitimateRefresh(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Second, func(o *Options) {
		o.PairLimiter = devices.NewAttemptLimiter(3, 5, time.Minute, 16, nil)
		o.TokenLimiter = devices.NewAttemptLimiter(5, 0, time.Minute, 16, nil)
	})
	d := e.device(t, devices.RoleClient, "own", "read")
	body := map[string]string{"device_id": d.ID}
	// Far more distinct sources than any plausible global cap, and more than
	// the key table holds.
	for i := range 200 {
		ip := fmt.Sprintf("198.51.100.%d:1", i%250)
		if i >= 100 {
			ip = fmt.Sprintf("[2001:db8:%x::1]:1", i)
		}
		e.callFrom(ip, http.MethodPost, "/v1/devices/token", "", body)
	}
	// The pair global bucket is exhausted too: they are independent.
	for range 6 {
		e.callFrom("203.0.113.9:1", http.MethodPost, "/v1/devices/pair", "", map[string]string{"code": "x"})
	}
	if w := e.callFrom("192.0.2.77:1", http.MethodPost, "/v1/devices/token", "", body); w.Code != http.StatusOK {
		t.Fatalf("legitimate token request during a flood: %d", w.Code)
	}
}

func TestDeviceToken_IPv6SourcesShareTheirSlash64Bucket(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Second, func(o *Options) {
		o.TokenLimiter = devices.NewAttemptLimiter(2, 0, time.Minute, 16, nil)
	})
	body := map[string]string{"device_id": "dev_x"}
	for i, ip := range []string{"[2001:db8:1:2::1]:1", "[2001:db8:1:2:ffff::9]:1"} {
		if w := e.callFrom(ip, http.MethodPost, "/v1/devices/token", "", body); w.Code != http.StatusOK {
			t.Fatalf("attempt %d: %d", i, w.Code)
		}
	}
	if w := e.callFrom("[2001:db8:1:2:abcd::5]:1", http.MethodPost, "/v1/devices/token", "", body); w.Code != http.StatusTooManyRequests {
		t.Fatalf("same /64, third attempt: %d, want 429", w.Code)
	}
	if w := e.callFrom("[2001:db8:1:3::1]:1", http.MethodPost, "/v1/devices/token", "", body); w.Code != http.StatusOK {
		t.Fatalf("another /64 was limited: %d", w.Code)
	}
}

func TestDeviceAuth_ScopeMatrixOnlyNarrows(t *testing.T) {
	e := newDevEnv(t)
	scoped := map[string]*testDevice{}
	for _, sc := range []string{"events", "read", "handoff", "approvals", "push", "write"} {
		scoped[sc] = e.device(t, devices.RoleStudio, "", sc) // unscoped studio: only the scope list narrows
	}
	for pattern, roles := range e.s.RouteRoles() {
		if roles == "public" {
			continue
		}
		need := requiredScope(pattern)
		method, path := expandPattern(pattern, "own")
		for sc, d := range scoped {
			if sc == need {
				continue
			}
			w := e.call(method, path, d.tok, "{}")
			if w.Code != http.StatusForbidden {
				t.Errorf("%s with only %q: %d, want 403", pattern, sc, w.Code)
			}
		}
	}
	// With exactly the right scope the request passes the gate.
	if w := e.call(http.MethodGet, "/v1/devices", scoped["read"].tok, nil); w.Code != http.StatusOK {
		t.Fatalf("read scope: %d", w.Code)
	}
	if w := e.call(http.MethodDelete, "/v1/devices/dev_missing", scoped["write"].tok, nil); w.Code != http.StatusNotFound {
		t.Fatalf("write scope reaches the handler: %d", w.Code)
	}
	if w := e.call(http.MethodDelete, "/v1/devices/dev_missing/push", scoped["push"].tok, nil); w.Code != http.StatusNotFound {
		t.Fatalf("push scope reaches the handler: %d", w.Code)
	}
	e.toks["ev"] = scoped["events"].tok
	e.open(t, e.url, "ev", "", "")

	// A scope never widens the role: a lead-style limit (client device on a
	// studio-only route) stays forbidden even with write.
	client := e.device(t, devices.RoleClient, "own", "write", "read")
	if w := e.call(http.MethodGet, "/v1/agents/own/budget", client.tok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("client device on studio route: %d", w.Code)
	}
	if w := e.call(http.MethodPost, "/v1/pause", client.tok, nil); w.Code != http.StatusForbidden {
		t.Fatalf("client device on engine-wide route: %d", w.Code)
	}
}

func TestDeviceAuth_RevokedExpiredOrUnknownTokenIs401AndAuditNamesTheDevice(t *testing.T) {
	e := newDevEnv(t)
	d := e.device(t, devices.RoleClient, "own")
	if w := e.call(http.MethodGet, "/v1/devices", d.tok, nil); w.Code != http.StatusOK {
		t.Fatalf("live: %d", w.Code)
	}
	unknown := e.call(http.MethodGet, "/v1/devices", "wsd_unknown", nil)
	wantCode(t, unknown, http.StatusUnauthorized)
	e.advance(devices.TokenTTL + time.Second)
	expired := e.call(http.MethodGet, "/v1/devices", d.tok, nil)
	wantCode(t, expired, http.StatusUnauthorized)
	d.tok = e.login(t, d)
	if err := e.ds.Revoke(t.Context(), d.ID); err != nil {
		t.Fatal(err)
	}
	revoked := e.call(http.MethodGet, "/v1/devices", d.tok, nil)
	wantCode(t, revoked, http.StatusUnauthorized)
	if expired.Body.String() != unknown.Body.String() || revoked.Body.String() != unknown.Body.String() {
		t.Fatal("401 bodies differ")
	}
	// An admin token never works as a device token and vice versa.
	live := e.device(t, devices.RoleStudio, "")
	if w := e.call(http.MethodGet, "/v1/devices", "wsd_"+strings.TrimPrefix(e.toks["studio"], "wsq_"), nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("admin secret under the device prefix: %d", w.Code)
	}
	// A device action is audited under its device id.
	if w := e.call(http.MethodDelete, "/v1/devices/dev_missing", live.tok, nil); w.Code != http.StatusForbidden { // no write scope
		t.Fatalf("delete without write: %d", w.Code)
	}
	// The redactor may rewrite digit runs inside the random device id, so match
	// the row by action and check it carries a device id, not the empty one.
	var n int
	_ = e.db.QueryRow(`SELECT count(*) FROM admin_audit WHERE token_id LIKE 'dev_%' AND action = 'DELETE /v1/devices/{id}'`).Scan(&n)
	if n != 1 {
		t.Fatalf("audit rows for device = %d", n)
	}
}

func listIDs(t *testing.T, w *httpRec) []string {
	t.Helper()
	v := jsonBody[struct {
		Devices []struct {
			ID string `json:"id"`
		} `json:"devices"`
	}](t, w)
	var ids []string
	for _, d := range v.Devices {
		ids = append(ids, d.ID)
	}
	slices.Sort(ids)
	return ids
}

func TestDevices_ListIncludesRevokedForTenantStudio(t *testing.T) {
	e := newInProcessDevEnv(t, events.Options{}, time.Second, nil)
	active := e.device(t, devices.RoleClient, "own", "read")
	e.advance(time.Second)
	revoked := e.device(t, devices.RoleClient, "own", "read")
	foreign := e.device(t, devices.RoleClient, "foreign", "read")
	for _, d := range []*testDevice{revoked, foreign} {
		if err := e.ds.Revoke(t.Context(), d.ID); err != nil {
			t.Fatal(err)
		}
	}
	w := e.call(http.MethodGet, "/v1/devices", e.toks["studio-own"], nil)
	wantCode(t, w, http.StatusOK)
	got := jsonBody[struct {
		Devices []deviceJSON `json:"devices"`
	}](t, w).Devices
	if len(got) != 2 || got[0].ID != revoked.ID || got[1].ID != active.ID {
		t.Fatalf("list = %+v, want revoked device %s then active device %s", got, revoked.ID, active.ID)
	}
	if _, err := time.Parse(time.RFC3339, got[0].RevokedAt); err != nil {
		t.Fatalf("revoked_at = %q: %v", got[0].RevokedAt, err)
	}
}

func TestDevices_ListRevokeAndPushAreTenantIsolated(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, time.Second, func(o *Options) {
		o.PushMaster = func(context.Context) ([]byte, error) { return []byte("0123456789abcdef0123456789abcdef"), nil }
	})
	a1 := e.device(t, devices.RoleClient, "own", "read", "push", "write")
	a2 := e.device(t, devices.RoleStudio, "own", "read", "push", "write")
	b1 := e.device(t, devices.RoleClient, "foreign", "read", "push", "write")
	s := e.device(t, devices.RoleStudio, "", "read", "push", "write")
	all := []string{a1.ID, a2.ID, b1.ID, s.ID}
	sorted := func(ids ...string) []string { slices.Sort(ids); return ids }

	for _, tc := range []struct {
		who  string
		tok  string
		want []string // nil with code 403 for the lead
	}{
		{"unscoped studio token", e.toks["studio"], sorted(all...)},
		{"scoped studio token", e.toks["studio-own"], sorted(a1.ID, a2.ID)},
		{"client token", e.toks["client-own"], sorted(a1.ID)},
		{"other client token", e.toks["client-foreign"], sorted(b1.ID)},
		{"client device", a1.tok, sorted(a1.ID)},
		{"scoped studio device", a2.tok, sorted(a1.ID, a2.ID)},
		{"unscoped studio device", s.tok, sorted(all...)},
		{"foreign client device", b1.tok, sorted(b1.ID)},
	} {
		w := e.call(http.MethodGet, "/v1/devices", tc.tok, nil)
		wantCode(t, w, http.StatusOK)
		if got := listIDs(t, w); !slices.Equal(got, tc.want) {
			t.Errorf("%s lists %v, want %v", tc.who, got, tc.want)
		}
	}
	if w := e.call(http.MethodGet, "/v1/devices", e.toks["lead"], nil); w.Code != http.StatusForbidden {
		t.Fatalf("lead: %d", w.Code)
	}

	// Foreign and missing ids are byte-identical 404s, for delete and push alike.
	missing := e.call(http.MethodDelete, "/v1/devices/dev_missing", e.toks["studio-own"], nil)
	wantCode(t, missing, http.StatusNotFound)
	pushBody := map[string]string{"kind": "ntfy", "endpoint": "https://ntfy.example/topic1"}
	missingPush := e.call(http.MethodPost, "/v1/devices/dev_missing/push", s.tok, pushBody)
	wantCode(t, missingPush, http.StatusNotFound)
	for name, tc := range map[string]struct{ tok, id string }{
		"scoped studio token":   {e.toks["studio-own"], b1.ID},
		"client token":          {e.toks["client-own"], b1.ID},
		"client device":         {a1.tok, b1.ID},
		"client device vs peer": {a1.tok, a2.ID},
		"scoped studio device":  {a2.tok, b1.ID},
		"foreign device":        {b1.tok, a1.ID},
	} {
		w := e.call(http.MethodDelete, "/v1/devices/"+tc.id, tc.tok, nil)
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("delete %s: %d %q", name, w.Code, w.Body.String())
		}
	}
	for name, tc := range map[string]struct{ tok, id string }{
		"scoped studio token":   {e.toks["studio-own"], a1.ID},
		"client token":          {e.toks["client-own"], a1.ID},
		"client device vs peer": {a1.tok, a2.ID},
		"scoped studio device":  {a2.tok, a1.ID},
		"foreign device":        {b1.tok, a1.ID},
	} {
		w := e.call(http.MethodPost, "/v1/devices/"+tc.id+"/push", tc.tok, pushBody)
		if w.Code != http.StatusNotFound || w.Body.String() != missingPush.Body.String() {
			t.Errorf("push %s: %d %q", name, w.Code, w.Body.String())
		}
		if w := e.call(http.MethodDelete, "/v1/devices/"+tc.id+"/push", tc.tok, nil); w.Code != http.StatusNotFound {
			t.Errorf("push delete %s: %d", name, w.Code)
		}
	}
	for _, id := range []string{a1.ID, a2.ID, b1.ID} {
		if d, err := e.ds.Get(t.Context(), id); err != nil || !d.RevokedAt.IsZero() {
			t.Fatalf("device %s changed by a refused call: %v", id, err)
		}
		if _, err := e.ds.GetPush(t.Context(), id); err == nil {
			t.Fatalf("device %s gained push through a refused call", id)
		}
	}

	// Allowed: own push, unscoped studio push for anyone, own revoke, studio revoke.
	secretPath := "/very-secret-topic-9f3"
	w := e.call(http.MethodPost, "/v1/devices/"+a1.ID+"/push", a1.tok, map[string]string{"kind": "ntfy", "endpoint": "https://ntfy.example" + secretPath})
	wantCode(t, w, http.StatusOK)
	if got := jsonBody[map[string]string](t, w); got["secret"] != "" || got["host"] != "ntfy.example" {
		t.Fatalf("ntfy registration response %v", got)
	}
	w = e.call(http.MethodPost, "/v1/devices/"+b1.ID+"/push", e.toks["studio"], map[string]string{"kind": "webhook", "endpoint": "https://hooks.example/h" + secretPath})
	wantCode(t, w, http.StatusOK)
	got := jsonBody[map[string]string](t, w)
	row, err := e.ds.GetPush(t.Context(), b1.ID)
	if err != nil {
		t.Fatal(err)
	}
	want := hex.EncodeToString(push.DeriveSecret([]byte("0123456789abcdef0123456789abcdef"), b1.ID, row.Salt))
	if got["secret"] != want {
		t.Fatalf("webhook secret %q, want derived %q", got["secret"], want)
	}
	// Endpoints are listed by host only and never reach the audit log.
	list := e.call(http.MethodGet, "/v1/devices", e.toks["studio"], nil)
	if strings.Contains(list.Body.String(), secretPath) || !strings.Contains(list.Body.String(), `"host":"ntfy.example"`) {
		t.Fatalf("listing: %s", list.Body.String())
	}
	var rows string
	_ = e.db.QueryRow(`SELECT group_concat(target_redacted, char(10)) FROM admin_audit`).Scan(&rows)
	if strings.Contains(rows, secretPath) || strings.Contains(rows, "ntfy.example") {
		t.Fatal("audit log holds a push endpoint")
	}
	// A refresh of the registration does not repeat the old secret (fresh salt).
	w2 := e.call(http.MethodPost, "/v1/devices/"+b1.ID+"/push", e.toks["studio"], map[string]string{"kind": "webhook", "endpoint": "https://hooks.example/h"})
	if jsonBody[map[string]string](t, w2)["secret"] == want {
		t.Fatal("re-registration reused the salt")
	}
	// Bad registrations are one generic 400 that never echoes the endpoint.
	for _, bad := range []map[string]string{
		{"kind": "ntfy", "endpoint": "http://ntfy.example/t"}, {"kind": "ntfy", "endpoint": "https://10.0.0.1/t"},
		{"kind": "pigeon", "endpoint": "https://ntfy.example/t"}, {"kind": "ntfy", "endpoint": "https://ntfy.example/a/b"},
	} {
		w := e.call(http.MethodPost, "/v1/devices/"+a1.ID+"/push", a1.tok, bad)
		if w.Code != http.StatusBadRequest || strings.Contains(w.Body.String(), bad["endpoint"]) {
			t.Errorf("bad push %v: %d %s", bad, w.Code, w.Body.String())
		}
	}
	wantCode(t, e.call(http.MethodDelete, "/v1/devices/"+a1.ID+"/push", a1.tok, nil), http.StatusOK)
	wantCode(t, e.call(http.MethodDelete, "/v1/devices/"+a1.ID, e.toks["studio-own"], nil), http.StatusOK)
	wantCode(t, e.call(http.MethodDelete, "/v1/devices/"+a2.ID, a2.tok, nil), http.StatusOK)
	if w := e.call(http.MethodGet, "/v1/devices", a2.tok, nil); w.Code != http.StatusUnauthorized {
		t.Fatalf("revoked device token still works: %d", w.Code)
	}
}

func TestDevicePush_WebhookWithoutMasterIs503AndOthersStillWork(t *testing.T) {
	e := newDevEnv(t)
	d := e.device(t, devices.RoleClient, "own")
	w := e.call(http.MethodPost, "/v1/devices/"+d.ID+"/push", d.tok, map[string]string{"kind": "webhook", "endpoint": "https://hooks.example/h"})
	wantCode(t, w, http.StatusServiceUnavailable)
	if _, err := e.ds.GetPush(t.Context(), d.ID); err == nil {
		t.Fatal("push row stored without a secret master")
	}
	wantCode(t, e.call(http.MethodPost, "/v1/devices/"+d.ID+"/push", d.tok, map[string]string{"kind": "unifiedpush", "endpoint": "https://up.example/x"}), http.StatusOK)
}

func TestDeviceStream_EndsOnExpiryAndRevocationAndCapsPerDevice(t *testing.T) {
	e := newDevEnvWith(t, events.Options{MaxPerOwner: 2}, 20*time.Millisecond, nil)
	d := e.device(t, devices.RoleClient, "own")
	e.toks["d1"] = d.tok
	st := e.open(t, e.url, "d1", "", "")
	e.pub("foreign", bus.AgentStatus, "x")
	e.pub("own", bus.AgentStatus, "paused")
	if f := st.wait(t, time.Second); f.Event != bus.AgentStatus || decode(t, f)["agent"] != "own" {
		t.Fatalf("frame %+v", f)
	}

	// The cap is per device: a refreshed token shares it.
	e.toks["d2"] = e.login(t, d)
	e.open(t, e.url, "d2", "", "")
	e.toks["d3"] = e.login(t, d)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, e.url+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["d3"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("third stream of one device: %d, want 429", resp.StatusCode)
	}

	// All of d's tokens expire: its streams end on the next heartbeat check.
	e.advance(devices.TokenTTL + time.Second)
	st.ended(t, 2*time.Second)

	// Revocation ends a stream of a fresh login.
	e2 := e.device(t, devices.RoleClient, "own")
	e.toks["r"] = e2.tok
	rs := e.open(t, e.url, "r", "", "")
	if err := e.ds.Revoke(t.Context(), e2.ID); err != nil {
		t.Fatal(err)
	}
	rs.ended(t, 2*time.Second)
}

func TestDeviceStream_BusyStreamStillNoticesRevocation(t *testing.T) {
	e := newDevEnvWith(t, events.Options{}, 30*time.Millisecond, nil)
	d := e.device(t, devices.RoleClient, "own")
	e.toks["d"] = d.tok
	st := e.open(t, e.url, "d", "", "")
	if err := e.ds.Revoke(t.Context(), d.ID); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	defer close(stop)
	go func() { // a flood of events means Next never idles into the heartbeat branch
		for {
			select {
			case <-stop:
				return
			default:
				e.pub("own", bus.AgentStatus, "busy")
				time.Sleep(time.Millisecond)
			}
		}
	}()
	st.ended(t, 3*time.Second)
}

func TestDevicePush_KindsFollowTheStreamFilter(t *testing.T) {
	for _, tc := range []struct {
		role, kind string
		want       bool
	}{
		{RoleStudio, bus.PolicyDenied, true}, {RoleStudio, bus.ApprovalPending, true},
		{RoleClient, bus.ApprovalPending, true}, {RoleClient, bus.PolicyDenied, false},
		{RoleClient, bus.TurnDone, false}, {RoleLead, bus.BudgetWarning, true}, {RoleLead, bus.ApprovalPending, false},
		{"", bus.ApprovalPending, false},
	} {
		if got := EventKindVisible(tc.role, tc.kind); got != tc.want {
			t.Errorf("EventKindVisible(%q,%q) = %t, want %t", tc.role, tc.kind, got, tc.want)
		}
	}
}

func TestDevicePush_OtherDeviceNeedsUnscopedStudioWithWrite(t *testing.T) {
	e := newDevEnv(t)
	victim := e.device(t, devices.RoleClient, "own", "read", "push")
	noWrite := e.device(t, devices.RoleStudio, "", "read", "push")
	withWrite := e.device(t, devices.RoleStudio, "", "read", "push", "write")
	scoped := e.device(t, devices.RoleStudio, "own", "read", "push", "write")
	body := map[string]string{"kind": "ntfy", "endpoint": "https://ntfy.example/t1"}
	path := "/v1/devices/" + victim.ID + "/push"
	for name, d := range map[string]*testDevice{"studio device without write": noWrite, "tenant studio device": scoped} {
		if w := e.call(http.MethodPost, path, d.tok, body); w.Code != http.StatusNotFound {
			t.Errorf("%s set another device's push: %d", name, w.Code)
		}
	}
	if w := e.call(http.MethodPost, path, withWrite.tok, body); w.Code != http.StatusOK {
		t.Errorf("unscoped studio device with write: %d", w.Code)
	}
	// Its own row needs no write scope.
	if w := e.call(http.MethodPost, "/v1/devices/"+noWrite.ID+"/push", noWrite.tok, body); w.Code != http.StatusOK {
		t.Errorf("own push: %d", w.Code)
	}
}

func TestDeviceAuth_DatabaseErrorIs500NotUnauthorized(t *testing.T) {
	e := newDevEnv(t)
	d := e.device(t, devices.RoleStudio, "", "read")
	if _, err := e.s.engineDB.Exec(`DROP TABLE device_tokens`); err != nil {
		t.Fatal(err)
	}
	if w := e.call(http.MethodGet, "/v1/devices", d.tok, nil); w.Code != http.StatusInternalServerError {
		t.Fatalf("db failure answered %d, want 500", w.Code)
	}
}
