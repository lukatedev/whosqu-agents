package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type fakePairer struct {
	calls   *atomic.Int32
	release chan error
}

func (f *fakePairer) Pair(ctx context.Context, onQR func(string)) error {
	f.calls.Add(1)
	onQR("fake-qr-1")
	select {
	case err := <-f.release:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type pairEngine struct {
	EngineAPI
	pairer *fakePairer
}

func (e pairEngine) ChannelPairer(_ context.Context, tid core.TenantID, account string) (ext.Pairer, error) {
	if tid != "tenant-a" || account != "main" {
		return nil, core.ErrNotFound
	}
	return e.pairer, nil
}

func pairSetup(t *testing.T) (*Server, string, *fakePairer) {
	t.Helper()
	_, eng, srv := setupTwoTenantEngine(t)
	fp := &fakePairer{calls: &atomic.Int32{}, release: make(chan error, 1)}
	srv.opts.Engine = pairEngine{EngineAPI: eng, pairer: fp}
	_, tok, err := CreateToken(t.Context(), eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	return srv, tok, fp
}

func pairDo(srv *Server, tok, method, path string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(method, "http://localhost"+path, nil)
	r.Header.Set("Authorization", "Bearer "+tok)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, r)
	return w
}

const pairPath = "/v1/agents/tenant-a/channels/wa-bridge/main/pair"

func pairBody(t *testing.T, w *httptest.ResponseRecorder) pairView {
	t.Helper()
	var v pairView
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("body %q: %v", w.Body.String(), err)
	}
	return v
}

func waitPair(t *testing.T, srv *Server, tok string, ok func(pairView) bool) pairView {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		w := pairDo(srv, tok, http.MethodGet, pairPath)
		if w.Code == http.StatusOK {
			if v := pairBody(t, w); ok(v) {
				return v
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("pairing condition not reached")
	return pairView{}
}

func TestPairing_StartReturnsQRAndIsIdempotent(t *testing.T) {
	srv, tok, fp := pairSetup(t)
	w := pairDo(srv, tok, http.MethodPost, pairPath)
	if w.Code != http.StatusOK {
		t.Fatalf("start: %d %s", w.Code, w.Body)
	}
	v := pairBody(t, w)
	if v.State != pairPending {
		t.Fatalf("state %q", v.State)
	}
	if _, err := time.Parse(time.RFC3339, v.ExpiresAt); err != nil {
		t.Fatalf("expires_at: %v", err)
	}
	waitPair(t, srv, tok, func(v pairView) bool { return v.QR == "fake-qr-1" })
	w2 := pairDo(srv, tok, http.MethodPost, pairPath)
	if w2.Code != http.StatusOK || pairBody(t, w2).State != pairPending {
		t.Fatalf("second start: %d %s", w2.Code, w2.Body)
	}
	if n := fp.calls.Load(); n != 1 {
		t.Fatalf("Pair called %d times, want 1", n)
	}
	fp.release <- nil
	waitPair(t, srv, tok, func(v pairView) bool { return v.State == pairPaired })
}

func TestPairing_GetPollsState(t *testing.T) {
	srv, tok, fp := pairSetup(t)
	if w := pairDo(srv, tok, http.MethodGet, pairPath); w.Code != http.StatusNotFound {
		t.Fatalf("get before start: %d", w.Code)
	}
	pairDo(srv, tok, http.MethodPost, pairPath)
	waitPair(t, srv, tok, func(v pairView) bool { return v.State == pairPending && v.QR != "" })
	fp.release <- errors.New("bridge refused")
	v := waitPair(t, srv, tok, func(v pairView) bool { return v.State == pairFailed })
	if v.QR != "" {
		t.Fatalf("qr leaked after failure: %q", v.QR)
	}
}

func TestPairing_ClientAndScopedTokensForbidden(t *testing.T) {
	srv, _, _ := pairSetup(t)
	db := srv.engineDB
	_, client, err := CreateScopedToken(t.Context(), db, "c", RoleClient, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	_, scoped, err := CreateScopedToken(t.Context(), db, "s", RoleStudio, "tenant-a")
	if err != nil {
		t.Fatal(err)
	}
	for name, tok := range map[string]string{"client": client, "scoped": scoped} {
		for _, m := range []string{http.MethodPost, http.MethodGet} {
			if w := pairDo(srv, tok, m, pairPath); w.Code != http.StatusForbidden {
				t.Errorf("%s %s: %d, want 403", name, m, w.Code)
			}
		}
	}
}

func TestPairing_NonBridgeChannel404(t *testing.T) {
	_, eng, srv := setupTwoTenantEngine(t) // real engine: no wa-bridge channel configured
	_, tok, err := CreateToken(t.Context(), eng.Store().Engine(), "root", RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{
		"/v1/agents/tenant-a/channels/wa-bridge/main/pair",
		"/v1/agents/nope-tenant/channels/wa-bridge/main/pair",
	} {
		w := pairDo(srv, tok, http.MethodPost, p)
		if w.Code != http.StatusNotFound || w.Body.String() != "{\"error\":\"not found\"}\n" {
			t.Errorf("%s: %d %q", p, w.Code, w.Body)
		}
	}
}

func TestPairing_SessionExpiresWithoutLeak(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var events []string
		m := newPairings(2, 3*time.Minute, func(_ core.TenantID, _, _, what string) {
			mu.Lock()
			events = append(events, what)
			mu.Unlock()
		})
		fp := &fakePairer{calls: &atomic.Int32{}, release: make(chan error)}
		if _, err := m.start("t", "a", "tok", fp); err != nil {
			t.Fatal(err)
		}
		if _, err := m.start("t", "b", "tok", fp); err != nil {
			t.Fatal(err)
		}
		if _, err := m.start("t", "c", "tok", fp); err == nil {
			t.Fatal("cap not enforced")
		}
		synctest.Wait()
		if v, _ := m.get("t", "a"); v.State != pairPending || v.QR != "fake-qr-1" {
			t.Fatalf("before ttl: %+v", v)
		}
		time.Sleep(3*time.Minute + time.Second)
		synctest.Wait() // fails with deadlock if a pairing goroutine leaked
		for _, acct := range []string{"a", "b"} {
			if v, _ := m.get("t", acct); v.State != pairExpired || v.QR != "" {
				t.Fatalf("%s after ttl: %+v", acct, v)
			}
		}
		mu.Lock()
		defer mu.Unlock()
		if len(events) != 4 {
			t.Fatalf("events %v", events)
		}
	})
}

func TestPairing_AuditEventsCarryAdminActor(t *testing.T) {
	var mu sync.Mutex
	var got []string
	done := make(chan struct{})
	m := newPairings(2, 3*time.Minute, func(_ core.TenantID, acct, actor, what string) {
		mu.Lock()
		got = append(got, what+":"+acct+":"+actor)
		mu.Unlock()
		if what == pairPaired {
			close(done)
		}
	})
	fp := &fakePairer{calls: &atomic.Int32{}, release: make(chan error, 1)}
	fp.release <- nil
	if _, err := m.start("t", "a", "tok-42", fp); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("pairing did not finish")
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 2 || got[0] != "start:a:tok-42" || got[1] != pairPaired+":a:tok-42" {
		t.Fatalf("events=%v", got)
	}
}
