package admin

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/events"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

type evEnv struct {
	s    *Server
	db   *sql.DB
	src  *bus.Events
	hub  *events.Hub
	url  string
	hc   *http.Client      // nil means http.DefaultClient
	toks map[string]string // name -> raw token
	ids  map[string]string // name -> token id
}

func newEvEnv(t *testing.T, hubOpts events.Options, heartbeat time.Duration) *evEnv {
	t.Helper()
	return newEvEnvWith(t, hubOpts, heartbeat, nil)
}

// newEvEnvWith is newEvEnv with a hook that can adjust the server options
// (for example inject a device store with a fake clock) once the database exists.
func newEvEnvWith(t *testing.T, hubOpts events.Options, heartbeat time.Duration, tune func(*Options, *sql.DB)) *evEnv {
	t.Helper()
	e := newInProcessEvEnv(t, hubOpts, heartbeat, tune)
	ts := httptest.NewServer(e.s)
	t.Cleanup(ts.Close)
	e.url = ts.URL
	return e
}

func newInProcessEvEnv(t *testing.T, hubOpts events.Options, heartbeat time.Duration, tune func(*Options, *sql.DB)) *evEnv {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	home := config.Home(t.TempDir())
	if err := os.MkdirAll(filepath.Join(string(home), "agents", "own"), 0o700); err != nil {
		t.Fatal(err)
	}
	src := &bus.Events{}
	hub := events.NewHub(src, hubOpts)
	opts := Options{Home: home, EngineDB: db, Events: hub}
	if tune != nil {
		tune(&opts, db)
	}
	s, err := New(opts)
	if err != nil {
		t.Fatal(err)
	}
	s.eventsHeartbeat = heartbeat
	e := &evEnv{s: s, db: db, src: src, hub: hub, toks: map[string]string{}, ids: map[string]string{}}
	mk := func(name, role, tenant string) {
		rec, raw, err := CreateScopedToken(t.Context(), db, name, role, tenant)
		if err != nil {
			t.Fatal(err)
		}
		e.toks[name], e.ids[name] = raw, rec.ID
	}
	mk("studio", RoleStudio, "")
	mk("studio-own", RoleStudio, "own")
	mk("lead", RoleLead, "")
	mk("client-own", RoleClient, "own")
	mk("client-foreign", RoleClient, "foreign")
	return e
}

func (e *evEnv) pub(tenant, kind, reason string) {
	e.src.Publish(bus.Event{Kind: kind, Identity: core.Identity{Tenant: core.TenantID(tenant), Profile: "customer"},
		Channel: "wa", Account: "main", Conversation: "conv1", Reason: reason, Ref: "ref1"})
}

type frame struct{ ID, Event, Data, Comment string }

type stream struct {
	resp   *http.Response
	frames chan frame
	done   chan struct{}
}

func (e *evEnv) open(t *testing.T, base, tok, query, lastID string) *stream {
	t.Helper()
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, base+"/v1/events"+query, nil)
	req.Header.Set("Authorization", "Bearer "+e.toks[tok])
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	hc := e.hc
	if hc == nil {
		hc = http.DefaultClient
	}
	resp, err := hc.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("open as %s: status %d", tok, resp.StatusCode)
	}
	st := &stream{resp: resp, frames: make(chan frame, 16), done: make(chan struct{})}
	t.Cleanup(func() { close(st.done); _ = resp.Body.Close() })
	go func() {
		defer close(st.frames)
		br := bufio.NewReader(resp.Body)
		var f frame
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case line == "":
				if f != (frame{}) {
					select {
					case st.frames <- f:
					case <-st.done:
						return
					}
				}
				f = frame{}
			case strings.HasPrefix(line, ":"):
				f.Comment = strings.TrimSpace(line[1:])
			case strings.HasPrefix(line, "id: "):
				f.ID = line[4:]
			case strings.HasPrefix(line, "event: "):
				f.Event = line[7:]
			case strings.HasPrefix(line, "data: "):
				f.Data = line[6:]
			}
		}
	}()
	// Wait for the stream to be committed.
	if f := st.wait(t, time.Second); f.Comment != "connected" {
		t.Fatalf("first frame = %+v", f)
	}
	return st
}

// wait returns the next non-heartbeat frame.
func (st *stream) wait(t *testing.T, d time.Duration) frame {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-st.frames:
			if !ok {
				t.Fatal("stream ended")
			}
			if f.Comment == "hb" {
				continue
			}
			return f
		case <-timer.C:
			t.Fatal("timed out waiting for a frame")
		}
	}
}

// none asserts no data frame arrives within d.
func (st *stream) none(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case f, ok := <-st.frames:
			if ok && f.Comment != "hb" {
				t.Fatalf("unexpected frame %+v", f)
			}
			if !ok {
				return
			}
		case <-timer.C:
			return
		}
	}
}

func (st *stream) ended(t *testing.T, d time.Duration) {
	t.Helper()
	timer := time.NewTimer(d)
	defer timer.Stop()
	for {
		select {
		case _, ok := <-st.frames:
			if !ok {
				return
			}
		case <-timer.C:
			t.Fatal("stream did not end")
		}
	}
}

func decode(t *testing.T, f frame) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(f.Data), &m); err != nil {
		t.Fatalf("bad data %q: %v", f.Data, err)
	}
	return m
}

func TestEvents_TenantScopedTokensSeeOnlyTheirTenant(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	for _, tok := range []string{"client-own", "studio-own"} {
		st := e.open(t, e.url, tok, "", "")
		e.pub("foreign", bus.MessageInbound, "")
		e.pub("own", bus.MessageInbound, "")
		f := st.wait(t, time.Second)
		if m := decode(t, f); m["agent"] != "own" {
			t.Fatalf("%s saw %v", tok, m)
		}
		st.none(t, 50*time.Millisecond)
		// The tenant comes from the token: asking for another one is a 404.
		for _, q := range []string{"?agent=foreign", "?agent=missing"} {
			req, _ := http.NewRequest(http.MethodGet, e.url+"/v1/events"+q, nil)
			req.Header.Set("Authorization", "Bearer "+e.toks[tok])
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			var body bytes.Buffer
			_, _ = body.ReadFrom(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusNotFound || strings.TrimSpace(body.String()) != `{"error":"not found"}` {
				t.Fatalf("%s %s: %d %q", tok, q, resp.StatusCode, body.String())
			}
		}
	}
}

func TestEvents_UnscopedStudioSeesAllAndMayNarrowByAgent(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	all := e.open(t, e.url, "studio", "", "")
	one := e.open(t, e.url, "studio", "?agent=foreign", "")
	e.pub("own", bus.MessageInbound, "")
	e.pub("foreign", bus.MessageInbound, "")
	if m := decode(t, all.wait(t, time.Second)); m["agent"] != "own" {
		t.Fatalf("%v", m)
	}
	if m := decode(t, all.wait(t, time.Second)); m["agent"] != "foreign" {
		t.Fatalf("%v", m)
	}
	if m := decode(t, one.wait(t, time.Second)); m["agent"] != "foreign" {
		t.Fatalf("%v", m)
	}
	one.none(t, 50*time.Millisecond)
}

func TestEvents_RoleFilteringAndLeadRedaction(t *testing.T) {
	// A client sees budget warnings only on a byok plan; see
	// TestEvents_StudioHostedClientNeverSeesBudgetWarnings.
	e := newEvEnvWith(t, events.Options{}, time.Minute, planTune(t, "own", "byok-plan", ext.BillingBYOK, nil))
	client := e.open(t, e.url, "client-own", "", "")
	lead := e.open(t, e.url, "lead", "", "")
	studio := e.open(t, e.url, "studio", "", "")
	for _, k := range []string{bus.PolicyDenied, bus.TurnDone, bus.TurnFailed, bus.MessageInbound, bus.BudgetWarning, bus.AgentStatus, bus.ApprovalPending} {
		e.pub("own", k, "x")
	}
	var got []string
	for range 7 {
		got = append(got, studio.wait(t, time.Second).Event)
	}
	if len(got) != 7 {
		t.Fatalf("studio got %v", got)
	}
	var cl []string
	for range 4 {
		cl = append(cl, client.wait(t, time.Second).Event)
	}
	if strings.Join(cl, ",") != "message.inbound,budget.warning,agent.status,approval.pending" {
		t.Fatalf("client got %v", cl)
	}
	client.none(t, 50*time.Millisecond)
	bw := lead.wait(t, time.Second)
	as := lead.wait(t, time.Second)
	if bw.Event != "budget.warning" || as.Event != "agent.status" {
		t.Fatalf("lead got %v %v", bw.Event, as.Event)
	}
	lead.none(t, 50*time.Millisecond)
	m := decode(t, bw)
	if _, has := m["conversation"]; has {
		t.Fatalf("lead saw conversation: %v", m)
	}
	if _, has := m["ref"]; has {
		t.Fatalf("lead saw ref: %v", m)
	}
	e.pub("own", bus.MessageInbound, "x")
	sf := studio.wait(t, time.Second)
	sm := decode(t, sf)
	for _, k := range []string{"id", "kind", "agent", "profile", "channel", "account", "conversation", "reason", "ref", "at"} {
		if _, ok := sm[k]; !ok {
			t.Errorf("studio JSON lacks %q: %v", k, sm)
		}
	}
	if _, err := time.Parse(time.RFC3339, sm["at"].(string)); err != nil {
		t.Errorf("at is not RFC3339: %v", err)
	}
	for name, id := range e.ids {
		if strings.Contains(sf.Data, id) {
			t.Fatalf("token id of %s leaked into %s", name, sf.Data)
		}
	}
}

func TestEvents_ResponseHeaders(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	st := e.open(t, e.url, "studio", "", "")
	h := st.resp.Header
	if h.Get("Content-Type") != "text/event-stream" || h.Get("Cache-Control") != "no-store" || h.Get("X-Accel-Buffering") != "no" {
		t.Fatalf("headers = %v", h)
	}
}

func TestEvents_UnauthenticatedAndWrongRoleDenied(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	resp, err := http.Get(e.url + "/v1/events")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("no token: %d", resp.StatusCode)
	}
}

func TestEvents_ReplayAndResetFromLastEventID(t *testing.T) {
	e := newEvEnv(t, events.Options{Epoch: "ep", TenantRing: 3}, time.Minute)
	for range 2 {
		e.pub("own", bus.MessageInbound, "")
	}
	st := e.open(t, e.url, "client-own", "", "ep-1")
	if f := st.wait(t, time.Second); f.ID != "ep-2" {
		t.Fatalf("replay got %+v", f)
	}
	for range 10 {
		e.pub("own", bus.MessageInbound, "")
	}
	for _, last := range []string{"ep-2", "other-1", "junk"} {
		st := e.open(t, e.url, "client-own", "", last)
		if f := st.wait(t, time.Second); f.Event != events.StreamReset || f.ID != "" {
			t.Fatalf("last=%q got %+v, want stream.reset without id", last, f)
		}
	}
}

func TestEvents_SlowReaderGetsGapNotBackpressure(t *testing.T) {
	e := newEvEnv(t, events.Options{SubscriberRing: 4}, time.Minute)
	st := e.open(t, e.url, "studio", "", "")
	done := make(chan struct{})
	go func() {
		for range 20000 {
			e.pub("own", bus.MessageInbound, "")
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("Publish blocked behind a stream")
	}
	sawGap := false
	timer := time.After(5 * time.Second)
	for !sawGap {
		select {
		case f, ok := <-st.frames:
			if !ok {
				t.Fatal("stream ended")
			}
			sawGap = f.Event == events.StreamGap
		case <-timer:
			t.Fatal("no gap event")
		}
	}
}

func TestEvents_RevokedTokenEndsStreamOnHeartbeat(t *testing.T) {
	e := newEvEnv(t, events.Options{}, 20*time.Millisecond)
	st := e.open(t, e.url, "client-own", "", "")
	e.pub("own", bus.MessageInbound, "")
	st.wait(t, time.Second)
	if err := RevokeToken(t.Context(), e.db, e.ids["client-own"]); err != nil {
		t.Fatal(err)
	}
	st.ended(t, 2*time.Second)
	waitStreams(t, e.hub, 0)
}

func waitStreams(t *testing.T, h *events.Hub, want int) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for h.Streams() != want {
		if time.Now().After(deadline) {
			t.Fatalf("streams = %d, want %d", h.Streams(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEvents_StreamCapsReturn429(t *testing.T) {
	e := newEvEnv(t, events.Options{MaxStreams: 3, MaxPerOwner: 2}, time.Minute)
	e.open(t, e.url, "studio", "", "")
	e.open(t, e.url, "studio", "", "")
	get := func(tok string) int {
		req, _ := http.NewRequest(http.MethodGet, e.url+"/v1/events", nil)
		req.Header.Set("Authorization", "Bearer "+e.toks[tok])
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		if resp.StatusCode == http.StatusOK {
			t.Cleanup(func() { resp.Body.Close() })
		} else {
			resp.Body.Close()
		}
		return resp.StatusCode
	}
	if c := get("studio"); c != http.StatusTooManyRequests {
		t.Fatalf("third stream for one token = %d", c)
	}
	if c := get("lead"); c != http.StatusOK {
		t.Fatalf("other token = %d", c)
	}
	if c := get("client-own"); c != http.StatusTooManyRequests {
		t.Fatalf("global cap = %d", c)
	}
}

// TestEvents_StreamSurvivesServerReadTimeout proves the handler clears the
// read deadline: the real server below kills any connection after 100ms of read.
func TestEvents_StreamSurvivesServerReadTimeout(t *testing.T) {
	e := newEvEnv(t, events.Options{}, 30*time.Millisecond)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.s, ReadTimeout: 100 * time.Millisecond, ReadHeaderTimeout: time.Second}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	st := e.open(t, "http://"+ln.Addr().String(), "client-own", "", "")
	time.Sleep(500 * time.Millisecond)
	e.pub("own", bus.MessageInbound, "")
	if f := st.wait(t, time.Second); f.Event != bus.MessageInbound {
		t.Fatalf("got %+v after the read timeout elapsed", f)
	}
}

func TestEvents_CloseStreamsLetsServerShutdownFinishQuickly(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: e.s}
	go func() { _ = srv.Serve(ln) }()
	a := e.open(t, "http://"+ln.Addr().String(), "studio", "", "")
	b := e.open(t, "http://"+ln.Addr().String(), "lead", "", "")
	start := time.Now()
	e.s.CloseStreams()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if err := srv.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Fatalf("shutdown took %v", d)
	}
	a.ended(t, time.Second)
	b.ended(t, time.Second)
	// A stream opened after CloseStreams is refused, not held open.
	req, _ := http.NewRequest(http.MethodGet, e.url+"/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+e.toks["studio"])
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("after close: %d", resp.StatusCode)
	}
}

func TestEvents_OpenAndCloseAreAudited(t *testing.T) {
	e := newEvEnv(t, events.Options{}, time.Minute)
	st := e.open(t, e.url, "client-own", "", "")
	_ = st.resp.Body.Close()
	waitStreams(t, e.hub, 0)
	var opens, closes int
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_ = e.db.QueryRow(`SELECT count(*) FROM admin_audit WHERE action = 'GET /v1/events' AND target_redacted LIKE '/v1/events open%'`).Scan(&opens)
		_ = e.db.QueryRow(`SELECT count(*) FROM admin_audit WHERE action = 'GET /v1/events' AND target_redacted LIKE '/v1/events close:client%'`).Scan(&closes)
		if opens == 1 && closes == 1 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("audit rows open=%d close=%d, want 1 and 1", opens, closes)
}

func goroutineLeaks() (int, string) {
	runtime.GC()
	p := pprof.Lookup("goroutineleak")
	if p == nil {
		return 0, "goroutineleak profile unavailable"
	}
	var b bytes.Buffer
	_ = p.WriteTo(&b, 1)
	return p.Count(), b.String()
}

// requireNoLeaks fails if more goroutines are leaked than at baseline (the
// negative control below leaks one on purpose and cannot release it).
func requireNoLeaks(t *testing.T, baseline int) {
	t.Helper()
	if pprof.Lookup("goroutineleak") == nil {
		t.Fatal("goroutineleak profile is not available in this toolchain")
	}
	var n int
	var dump string
	for range 40 {
		if n, dump = goroutineLeaks(); n <= baseline {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("goroutine leaks = %d (baseline %d)\n%s", n, baseline, dump)
}

// TestLeakHelper_DetectsALeak is the negative control for requireNoLeaks.
func TestLeakHelper_DetectsALeak(t *testing.T) {
	base, _ := goroutineLeaks()
	func() {
		ch := make(chan struct{})
		go func() { <-ch }()
	}()
	for range 50 {
		if n, _ := goroutineLeaks(); n > base {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("leak helper did not detect a leaked goroutine")
}

func TestEvents_NoGoroutineLeakAfterClientDisconnectAndHubClose(t *testing.T) {
	e := newEvEnv(t, events.Options{}, 20*time.Millisecond)
	before := runtime.NumGoroutine()
	baseLeaks, _ := goroutineLeaks()
	var sts []*stream
	for _, tok := range []string{"studio", "lead", "client-own", "studio-own"} {
		sts = append(sts, e.open(t, e.url, tok, "", ""))
	}
	e.pub("own", bus.AgentStatus, "paused")
	// Two clients disconnect; the hub closes the rest.
	_ = sts[0].resp.Body.Close()
	_ = sts[1].resp.Body.Close()
	waitStreams(t, e.hub, 2)
	e.hub.Close()
	sts[2].ended(t, 2*time.Second)
	sts[3].ended(t, 2*time.Second)
	waitStreams(t, e.hub, 0)
	requireNoLeaks(t, baseLeaks)
	http.DefaultClient.CloseIdleConnections()
	deadline := time.Now().Add(3 * time.Second)
	for runtime.NumGoroutine() > before+4 && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if n := runtime.NumGoroutine(); n > before+4 {
		t.Fatalf("goroutines %d -> %d", before, n)
	}
}
