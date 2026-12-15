package wabridge

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const tenant core.TenantID = "tenant-a"

// fakeBridge speaks the bridge protocol on a real 0600 Unix socket. It stands in
// for cmd/whosqu-wa-bridge (a separate module with its own tests).
type fakeBridge struct {
	t    *testing.T
	ln   net.Listener
	path string

	mu       sync.Mutex
	conns    []net.Conn
	calls    []map[string]any
	methods  []string
	failSend map[int]error // piece -> error answered once
	acks     chan ackParams
	attached chan struct{}
}

func newBridge(t *testing.T, perm os.FileMode) *fakeBridge {
	t.Helper()
	dir := t.TempDir()
	os.Chmod(dir, 0o700)
	path := filepath.Join(dir, "b.sock")
	ln, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	os.Chmod(path, perm)
	b := &fakeBridge{t: t, ln: ln, path: path, failSend: map[int]error{}, acks: make(chan ackParams, 16), attached: make(chan struct{}, 16)}
	t.Cleanup(func() { ln.Close(); b.dropAll() })
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			b.mu.Lock()
			b.conns = append(b.conns, nc)
			b.mu.Unlock()
			go b.serve(nc)
		}
	}()
	return b
}

func (b *fakeBridge) dropAll() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.conns {
		c.Close()
	}
	b.conns = nil
}

func (b *fakeBridge) push(event string, v any) {
	raw, _ := json.Marshal(v)
	line, _ := json.Marshal(message{Event: event, Params: raw})
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, c := range b.conns {
		c.Write(append(line, '\n'))
	}
}

func (b *fakeBridge) serve(nc net.Conn) {
	var wmu sync.Mutex
	reply := func(m message) {
		line, _ := json.Marshal(m)
		wmu.Lock()
		nc.Write(append(line, '\n'))
		wmu.Unlock()
	}
	sc := bufio.NewScanner(nc)
	sc.Buffer(make([]byte, 64<<10), maxLine)
	for sc.Scan() {
		var req request
		if json.Unmarshal(sc.Bytes(), &req) != nil {
			continue
		}
		var params map[string]any
		_ = json.Unmarshal(req.Params, &params)
		b.mu.Lock()
		b.methods = append(b.methods, req.Method)
		b.calls = append(b.calls, params)
		b.mu.Unlock()
		res := json.RawMessage("{}")
		switch req.Method {
		case "attach":
			if params["risk_acceptance"] != Acceptance {
				reply(message{ID: req.ID, Error: &rpcError{Message: "no opt-in", Permanent: true}})
				continue
			}
			res = json.RawMessage(`{"state":"connected"}`)
			b.attached <- struct{}{}
		case "ack":
			var a ackParams
			_ = json.Unmarshal(req.Params, &a)
			b.acks <- a
		case "send":
			piece := int(params["piece"].(float64))
			b.mu.Lock()
			err := b.failSend[piece]
			delete(b.failSend, piece)
			b.mu.Unlock()
			if err != nil {
				perm := errors.Is(err, channels.ErrPermanent)
				reply(message{ID: req.ID, Error: &rpcError{Message: err.Error(), Permanent: perm}})
				continue
			}
			res = json.RawMessage(`{"platform_id":"wa-` + string(rune('0'+piece)) + `"}`)
		case "status":
			res = json.RawMessage(`{"state":"connected","connected":true}`)
		case "fetch":
			res = json.RawMessage(`{"data":"aGVsbG8="}`)
		case "pair":
			b.push("qr", map[string]string{"account": "main", "code": "2@qr"})
			time.Sleep(20 * time.Millisecond)
		}
		reply(message{ID: req.ID, Result: res})
	}
}

func (b *fakeBridge) methodCount(m string) (n int) {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, x := range b.methods {
		if x == m {
			n++
		}
	}
	return n
}

func (b *fakeBridge) sendCalls() []map[string]any {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []map[string]any
	for i, m := range b.methods {
		if m == "send" {
			out = append(out, b.calls[i])
		}
	}
	return out
}

type env struct {
	deps  channels.Deps
	cfg   ext.ChannelConfig
	prog  *extfake.OutboxProgress
	guard channels.OutboundGuard
}

func newEnv(t *testing.T, socket string) env {
	t.Helper()
	root := t.TempDir()
	guard := channels.OutboundGuard{Root: root, Key: bytes.Repeat([]byte{3}, 32), Tenant: tenant}
	prog := extfake.NewOutboxProgress()
	return env{prog: prog, guard: guard,
		deps: channels.Deps{Outbound: guard, Progress: prog},
		cfg: ext.ChannelConfig{Name: Kind, Account: "main", Tenant: tenant, Options: map[string]any{
			"risk_acceptance": Acceptance, "socket": socket}}}
}

func runChannel(t *testing.T, c *Channel, h ext.Handler) (stop func()) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { c.Run(ctx, h); close(done) }()
	return func() { cancel(); <-done }
}

func waitSession(t *testing.T, c *Channel) {
	t.Helper()
	for deadline := time.Now().Add(3 * time.Second); c.current() == nil || c.State() != "connected"; {
		if time.Now().After(deadline) {
			t.Fatal("not connected")
		}
		time.Sleep(time.Millisecond)
	}
}

func waitFor(t *testing.T, ch chan struct{}) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout")
	}
}

func TestNewRequiresOptInAndValidOptions(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	for name, mut := range map[string]func(o map[string]any){
		"no acceptance":   func(o map[string]any) { delete(o, "risk_acceptance") },
		"wrong sentence":  func(o map[string]any) { o["risk_acceptance"] = "yes" },
		"no socket":       func(o map[string]any) { delete(o, "socket") },
		"unknown option":  func(o map[string]any) { o["token_env"] = "X" },
		"bad group":       func(o map[string]any) { o["group_trigger"] = "some" },
		"secrets refused": func(o map[string]any) { o["secrets"] = map[string]any{"x": "y"} },
	} {
		cfg := e.cfg
		cfg.Options = map[string]any{}
		for k, v := range e.cfg.Options {
			cfg.Options[k] = v
		}
		mut(cfg.Options)
		if _, err := New(t.Context(), cfg, e.deps); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	bad := e.cfg
	bad.Account = "../x"
	if _, err := New(t.Context(), bad, e.deps); err == nil {
		t.Error("account with path traversal accepted")
	}
	if _, err := New(t.Context(), e.cfg, e.deps); err != nil {
		t.Fatal(err)
	}
}

// The socket must be private: a 0644 socket is refused before any byte is sent.
func TestSocketMustBePrivate(t *testing.T) {
	b := newBridge(t, 0o666)
	e := newEnv(t, b.path)
	c, _ := New(t.Context(), e.cfg, e.deps)
	ctx, cancel := context.WithTimeout(t.Context(), 300*time.Millisecond)
	defer cancel()
	if _, err := c.Send(ctx, core.OutboundMessage{TenantID: tenant, Channel: Kind, Account: "main", ChatID: "1@s.whatsapp.net", Text: "x"}); err == nil {
		t.Fatal("sent")
	}
	if err := c.Pair(ctx, func(string) {}); err == nil {
		t.Fatal("paired over an open socket")
	}
	if n := b.methodCount("attach") + b.methodCount("send") + b.methodCount("pair"); n != 0 {
		t.Fatalf("%d calls reached an unsafe socket", n)
	}
}

// Inbound messages are acknowledged to the bridge only when the engine stored them;
// the channel reconnects and re-attaches after the bridge connection drops.
func TestInboundAckReconnectAndReporter(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	e.deps.Allow = []string{"+573000000010"}
	c, _ := New(t.Context(), e.cfg, e.deps)
	c.retry = channels.Backoff{Min: 5 * time.Millisecond, Max: 10 * time.Millisecond}
	var mu sync.Mutex
	var got []core.InboundMessage
	fail := true
	stop := runChannel(t, c, func(_ context.Context, m core.InboundMessage) error {
		mu.Lock()
		defer mu.Unlock()
		if fail {
			fail = false
			return errors.New("db down")
		}
		got = append(got, m)
		return nil
	})
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	if st := c.Status(t.Context()); !st.Connected {
		t.Fatalf("%+v", st)
	}
	b.mu.Lock()
	attach := b.calls[0]
	b.mu.Unlock()
	if attach["account"] != "main" || attach["risk_acceptance"] != Acceptance || attach["allow"].([]any)[0] != "+573000000010" {
		t.Fatalf("attach params %+v", attach)
	}
	b.push("inbound", inboundEvent{Account: "main", Seq: 1, Message: core.InboundMessage{PlatformID: "p1", ChatID: "5@s.whatsapp.net", Text: "uno"}})
	if a := <-b.acks; a.Seq != 1 || a.OK {
		t.Fatalf("a failed store must nack: %+v", a)
	}
	b.push("inbound", inboundEvent{Account: "main", Seq: 2, Message: core.InboundMessage{PlatformID: "p2", ChatID: "5@s.whatsapp.net", Text: "dos"}})
	if a := <-b.acks; a.Seq != 2 || !a.OK {
		t.Fatalf("stored message must ack: %+v", a)
	}
	mu.Lock()
	if len(got) != 1 || got[0].Channel != Kind || got[0].Account != "main" || got[0].Text != "dos" {
		t.Fatalf("%+v", got)
	}
	mu.Unlock()
	b.push("inbound", inboundEvent{Account: "other", Seq: 3, Message: core.InboundMessage{PlatformID: "x"}})
	select {
	case a := <-b.acks:
		t.Fatalf("foreign account event acknowledged %+v", a)
	case <-time.After(100 * time.Millisecond):
	}
	b.dropAll() // the bridge connection drops (bridge or core restart)
	waitFor(t, b.attached)
	waitSession(t, c)
	if st := c.State(); st != "connected" {
		t.Fatalf("state %q", st)
	}
}

// Sends are split into pieces with durable progress; a failure mid-way resumes
// without repeating delivered pieces, even in a new channel (restart); files
// are read through the guard and never reach the bridge as paths.
type sideRec struct {
	mu       sync.Mutex
	echoes   []core.InboundMessage
	degraded []string
	reads    []string
	audits   []string
}

func (s *sideRec) Echo(_ context.Context, m core.InboundMessage) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.echoes = append(s.echoes, m)
	return nil
}
func (s *sideRec) Read(_ context.Context, ch, acct string, ids []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.reads = append(s.reads, ch+":"+acct+":"+strings.Join(ids, ","))
	return nil
}
func (s *sideRec) Degraded(_ context.Context, ch, acct, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.degraded = append(s.degraded, ch+":"+acct+":"+reason)
}

func TestEcho_BridgeEchoAndDegradedStateAreReported(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	rec := &sideRec{}
	e.deps.Observer = rec
	e.deps.Audit = func(_ context.Context, stage, decision, reason string) {
		rec.mu.Lock()
		rec.audits = append(rec.audits, stage+"/"+decision+"/"+reason)
		rec.mu.Unlock()
	}
	c, _ := New(t.Context(), e.cfg, e.deps)
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error {
		t.Error("an echo must not reach the inbound handler")
		return nil
	})
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	b.push("echo", core.InboundMessage{Account: "main", PlatformID: "e1", ChatID: "573001112233@s.whatsapp.net", Text: "hola"})
	b.push("state", stateEvent{Account: "main", State: "degraded", Reason: "undecryptable_burst"})
	b.push("state", stateEvent{Account: "main", State: "degraded", Reason: "undecryptable_burst"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		n, d := len(rec.echoes), len(rec.degraded)
		rec.mu.Unlock()
		if n == 1 && d == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("echoes=%d degraded=%d", n, d)
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if m := rec.echoes[0]; m.Channel != Kind || m.Account != "main" || m.PlatformID != "e1" {
		t.Fatalf("echo=%+v", m)
	}
	if rec.degraded[0] != "wa-bridge:main:undecryptable_burst" {
		t.Fatalf("degraded=%v", rec.degraded)
	}
	if len(rec.audits) != 1 || strings.Contains(rec.audits[0], "hola") {
		t.Fatalf("audits=%v", rec.audits)
	}
}

func TestSendResumesAndGuardsAttachments(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	c, _ := New(t.Context(), e.cfg, e.deps)
	c.retry = channels.Backoff{Min: time.Millisecond, Max: 2 * time.Millisecond}
	attached := make(chan struct{})
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	go func() { waitFor(t, b.attached); close(attached) }()
	waitFor(t, attached)
	for deadline := time.Now().Add(2 * time.Second); c.current() == nil && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}

	path := filepath.Join(e.guard.Root, "r.pdf")
	os.WriteFile(path, []byte("%PDF-1.4 report"), 0o600)
	att := core.Attachment{Path: path, MIME: "application/pdf", Name: "r.pdf"}
	att.HandleToken, _ = e.guard.Sign(att)
	msg := core.OutboundMessage{TenantID: tenant, Channel: Kind, Account: "main", ChatID: "573000000010@s.whatsapp.net",
		IdempotencyKey: "k1", Text: "informe", Attachments: []core.Attachment{att}}
	ctx := channels.WithOutboxID(t.Context(), 5)
	b.failSend[1] = errors.New("bridge hiccup")
	if _, err := c.Send(ctx, msg); err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("want temporary failure, got %v", err)
	}
	// A restarted channel with the same durable store resumes at piece 1.
	c2, _ := New(t.Context(), e.cfg, e.deps)
	c2.setSession(c.current())
	id, err := c2.Send(ctx, msg)
	if err != nil || id != "wa-0" {
		t.Fatalf("resume: %q %v", id, err)
	}
	calls := b.sendCalls()
	if len(calls) != 3 || calls[0]["piece"].(float64) != 0 || calls[1]["piece"].(float64) != 1 || calls[2]["piece"].(float64) != 1 {
		t.Fatalf("pieces sent: %+v", calls)
	}
	a := calls[2]["attachment"].(map[string]any)
	if a["Path"] != nil && a["Path"] != "" || a["HandleToken"] != nil || calls[2]["data"] == nil {
		t.Fatalf("attachment leaked a path or token, or carries no data: %+v", a)
	}
	if calls[0]["approved"] != nil {
		t.Fatal("unapproved message marked approved")
	}

	before := len(b.sendCalls())
	link := filepath.Join(e.guard.Root, "l.pdf")
	os.Symlink(path, link)
	bad := core.Attachment{Path: link, MIME: "application/pdf", HandleToken: att.HandleToken}
	m2 := msg
	m2.IdempotencyKey, m2.Text, m2.Attachments = "k2", "", []core.Attachment{bad}
	if _, err := c.Send(t.Context(), m2); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal("symlink attachment:", err)
	}
	m3 := msg
	m3.TenantID = "tenant-b"
	if _, err := c.Send(t.Context(), m3); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal("foreign tenant:", err)
	}
	if len(b.sendCalls()) != before {
		t.Fatal("a refused message reached the bridge")
	}
	// A permanent bridge answer (reply-only) stays permanent.
	b.failSend[0] = errors.Join(channels.ErrPermanent, errors.New("reply-only"))
	m4 := msg
	m4.IdempotencyKey, m4.Attachments = "k4", nil
	if _, err := c.Send(t.Context(), m4); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal("reply-only refusal:", err)
	}
	// No bridge connection: temporary.
	cold, _ := New(t.Context(), e.cfg, e.deps)
	if _, err := cold.Send(t.Context(), msg); err == nil || errors.Is(err, channels.ErrPermanent) {
		t.Fatal("unreachable bridge must be temporary:", err)
	}
}

func TestFetchTypingAndPair(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	c, _ := New(t.Context(), e.cfg, e.deps)
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	waitFor(t, b.attached)
	for deadline := time.Now().Add(2 * time.Second); c.current() == nil && time.Now().Before(deadline); {
		time.Sleep(time.Millisecond)
	}
	rc, err := c.Fetch(t.Context(), core.Attachment{Ref: "r"})
	if err != nil {
		t.Fatal(err)
	}
	if data, _ := io.ReadAll(rc); string(data) != "hello" {
		t.Fatalf("%q", data)
	}
	if err := c.Typing(t.Context(), "5@s.whatsapp.net", true); err != nil {
		t.Fatal(err)
	}
	var codes []string
	if err := c.Pair(t.Context(), func(code string) { codes = append(codes, code) }); err != nil || len(codes) != 1 || codes[0] != "2@qr" {
		t.Fatalf("%v %v", codes, err)
	}
}

// Ley 1581: erasing a contact asks the bridge to forget every WhatsApp address
// of that contact, and nothing else.
func TestSubjectEraseForgetsContactAddresses(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	c, _ := New(t.Context(), e.cfg, e.deps)
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `INSERT INTO contacts (id, created_at) VALUES ('c1', 1), ('c2', 1)`)
	mustExec(t, db, `INSERT INTO contact_identities (platform, kind, value, contact_id) VALUES
		('whatsapp','lid','555','c1'), ('whatsapp','phone','+573000000001','c1'), ('whatsapp','jid','9@s.whatsapp.net','c1'),
		('whatsapp','phone','573000000002','c2'), ('cloudapi','phone','573000000003','c1')`)
	h := c.Subject()
	if h.Name() != "wa-bridge:main" {
		t.Fatal(h.Name())
	}
	if err := h.Erase(t.Context(), "tenant-b", db, "c1"); !errors.Is(err, channels.ErrPermanent) {
		t.Fatal("foreign tenant erase:", err)
	}
	if err := h.Erase(t.Context(), tenant, db, "c1"); err != nil {
		t.Fatal(err)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var forget map[string]any
	for i, m := range b.methods {
		if m == "forget" {
			forget = b.calls[i]
		}
	}
	list, _ := forget["jids"].([]any)
	if forget["account"] != "main" || len(list) != 3 {
		t.Fatalf("%+v", forget)
	}
	want := map[string]bool{"555@lid": true, "573000000001@s.whatsapp.net": true, "9@s.whatsapp.net": true}
	for _, j := range list {
		if !want[j.(string)] {
			t.Fatalf("unexpected address %v", j)
		}
	}
}

func mustExec(t *testing.T, db *sql.DB, q string) {
	t.Helper()
	if _, err := db.Exec(q); err != nil {
		t.Fatal(err)
	}
}

func TestEcho_BridgeEventWithoutAccountRejected(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	rec := &sideRec{}
	e.deps.Observer = rec
	c, _ := New(t.Context(), e.cfg, e.deps)
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	b.push("echo", core.InboundMessage{PlatformID: "noacct", ChatID: "573001112233@s.whatsapp.net", Text: "x"})
	b.push("echo", core.InboundMessage{Account: "other", PlatformID: "other", ChatID: "573001112233@s.whatsapp.net", Text: "x"})
	b.push("state", stateEvent{State: "degraded", Reason: "logged_out"})
	b.push("echo", core.InboundMessage{Account: "main", PlatformID: "good", ChatID: "573001112233@s.whatsapp.net", Text: "x"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.echoes)
		rec.mu.Unlock()
		if n >= 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the valid echo never arrived")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(50 * time.Millisecond)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if len(rec.echoes) != 1 || rec.echoes[0].PlatformID != "good" || len(rec.degraded) != 0 {
		t.Fatalf("echoes=%+v degraded=%v", rec.echoes, rec.degraded)
	}
}

func TestRead_BridgeReadReachesTheObserver(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	rec := &sideRec{}
	e.deps.Observer = rec
	c, _ := New(t.Context(), e.cfg, e.deps)
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	b.push("read", readEvent{Account: "other", MessageIDs: []string{"x"}})
	b.push("read", readEvent{Account: "main", MessageIDs: []string{"a", "b"}})
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		got := slices.Clone(rec.reads)
		rec.mu.Unlock()
		if slices.Equal(got, []string{"wa-bridge:main:a,b"}) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("reads = %v", got)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestEcho_BridgeDegradedReasonAllowlisted(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	rec := &sideRec{}
	e.deps.Observer = rec
	e.deps.Audit = func(_ context.Context, stage, decision, reason string) {
		rec.mu.Lock()
		rec.audits = append(rec.audits, stage+"/"+decision+"/"+reason)
		rec.mu.Unlock()
	}
	c, _ := New(t.Context(), e.cfg, e.deps)
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return nil })
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	b.push("state", stateEvent{Account: "main", State: "degraded", Reason: "573001112233 secret-token"})
	deadline := time.Now().Add(3 * time.Second)
	for {
		rec.mu.Lock()
		n := len(rec.degraded)
		rec.mu.Unlock()
		if n == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("degraded never reported")
		}
		time.Sleep(5 * time.Millisecond)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	if rec.degraded[0] != "wa-bridge:main:unknown" {
		t.Fatalf("degraded=%v", rec.degraded)
	}
	for _, a := range rec.audits {
		if strings.Contains(a, "secret") || strings.Contains(a, "5730") {
			t.Fatalf("audit leaked the reason: %v", rec.audits)
		}
	}
}

// slowRec holds the first read until release is closed.
type slowRec struct {
	sideRec
	release chan struct{}
	order   chan string
}

func (s *slowRec) Read(_ context.Context, _, _ string, ids []string) error {
	if ids[0] == "first" {
		<-s.release
		return nil
	}
	s.order <- "read"
	return nil
}

func TestRead_QueuedReadIsHandledBeforeALaterMessage(t *testing.T) {
	for range 10 { // an unordered select would pass a single round half of the time
		b := newBridge(t, 0o600)
		e := newEnv(t, b.path)
		rec := &slowRec{release: make(chan struct{}), order: make(chan string, 2)}
		e.deps.Observer = rec
		c, _ := New(t.Context(), e.cfg, e.deps)
		stop := runChannel(t, c, func(context.Context, core.InboundMessage) error {
			rec.order <- "message"
			return nil
		})
		waitFor(t, b.attached)
		waitSession(t, c)
		b.push("read", readEvent{Account: "main", MessageIDs: []string{"first"}})
		b.push("read", readEvent{Account: "main", MessageIDs: []string{"second"}})
		b.push("inbound", inboundEvent{Account: "main", Seq: 1, Message: core.InboundMessage{PlatformID: "m", ChatID: "573001112233@s.whatsapp.net", Text: "x"}})
		time.Sleep(50 * time.Millisecond) // both are queued behind the first read
		close(rec.release)
		if a, b := <-rec.order, <-rec.order; a != "read" || b != "message" {
			t.Fatalf("order = %s, %s", a, b)
		}
		stop()
	}
}
