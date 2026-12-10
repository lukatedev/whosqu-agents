package main

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	wm "go.mau.fi/whatsmeow"
	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

// rpcClient is a minimal core: it speaks the newline-delimited JSON protocol.
type rpcClient struct {
	t      *testing.T
	nc     net.Conn
	mu     sync.Mutex
	nextID int64
	calls  map[int64]chan Message
	events chan Message
}

func dialBridge(t *testing.T, sock string) *rpcClient {
	t.Helper()
	nc, err := net.Dial("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	return newRPCClient(t, nc)
}

func newRPCClient(t *testing.T, nc net.Conn) *rpcClient {
	t.Helper()
	c := &rpcClient{t: t, nc: nc, calls: map[int64]chan Message{}, events: make(chan Message, 32)}
	go func() {
		sc := bufio.NewScanner(nc)
		sc.Buffer(make([]byte, 64<<10), maxLine)
		for sc.Scan() {
			var m Message
			if json.Unmarshal(sc.Bytes(), &m) != nil {
				continue
			}
			if m.Event != "" {
				c.events <- m
				continue
			}
			c.mu.Lock()
			ch := c.calls[m.ID]
			c.mu.Unlock()
			if ch != nil {
				ch <- m
			}
		}
	}()
	t.Cleanup(func() { nc.Close() })
	return c
}

func (c *rpcClient) call(method string, params any) Message {
	c.t.Helper()
	c.mu.Lock()
	c.nextID++
	id := c.nextID
	ch := make(chan Message, 1)
	c.calls[id] = ch
	c.mu.Unlock()
	raw, _ := json.Marshal(params)
	b, _ := json.Marshal(Request{ID: id, Method: method, Params: raw})
	if _, err := c.nc.Write(append(b, '\n')); err != nil {
		c.t.Fatal(err)
	}
	select {
	case m := <-ch:
		return m
	case <-time.After(10 * time.Second):
		c.t.Fatalf("%s: no response", method)
	}
	return Message{}
}

func (c *rpcClient) event(name string) Message {
	c.t.Helper()
	select {
	case m := <-c.events:
		if m.Event != name {
			c.t.Fatalf("event %q, want %q", m.Event, name)
		}
		return m
	case <-time.After(10 * time.Second):
		c.t.Fatalf("no %s event", name)
	}
	return Message{}
}

func ok(t *testing.T, m Message) {
	t.Helper()
	if m.Error != nil {
		t.Fatalf("rpc error: %+v", m.Error)
	}
}

func startServer(t *testing.T, fakes map[string]*fakeClient) (*server, string, string) {
	t.Helper()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	sock := filepath.Join(dir, "bridge.sock")
	ln, err := listen(sock)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	s := newServer(ctx, state)
	s.open = func(account string) *acct {
		a := newAcct(state, account)
		f := fakes[account]
		a.open = func(context.Context, *sql.DB) (client, error) { return f, nil }
		a.gap, a.fatal, a.settle = time.Millisecond, time.Millisecond, time.Second
		return a
	}
	go s.serve(ln)
	t.Cleanup(func() { cancel(); ln.Close(); s.wg.Wait() })
	return s, sock, state
}

// Acceptance (P5): the bridge listens on a 0600 Unix socket, keeps one session
// database per account, delivers inbound messages only once the core stored
// them, sends reply-only, pairs with QR events, forgets per account (Ley 1581)
// and keeps the WhatsApp session when the core restarts.
func TestWABridge_UnixSocketInboundOutboundPairAndForgetPerAccount(t *testing.T) {
	main, other, fresh := newFake(), newFake(), newFake()
	fresh.paired = false
	_, sock, state := startServer(t, map[string]*fakeClient{"main": main, "other": other, "fresh": fresh})

	if info, err := os.Lstat(sock); err != nil || info.Mode().Perm() != 0o600 || info.Mode().Type() != os.ModeSocket {
		t.Fatalf("socket %v %v", info.Mode(), err)
	}
	core := dialBridge(t, sock)
	ok(t, core.call("hello", struct{}{}))

	// Opt-in and account names are validated.
	if m := core.call("attach", AttachParams{Account: "main"}); m.Error == nil || !m.Error.Permanent {
		t.Fatal("attach without risk acceptance", m)
	}
	if m := core.call("attach", AttachParams{Account: "../evil", RiskAcceptance: Acceptance}); m.Error == nil {
		t.Fatal("path traversal in account name")
	}

	// Two accounts, two session databases, mode 0600.
	for _, a := range []string{"main", "other"} {
		ok(t, core.call("attach", AttachParams{Account: a, RiskAcceptance: Acceptance}))
	}
	<-main.ready
	<-other.ready
	for _, a := range []string{"main", "other"} {
		p := filepath.Join(state, "wa-session-"+a+".db")
		if info, err := os.Stat(p); err != nil || info.Mode().Perm() != 0o600 {
			t.Fatalf("session %s: %v", p, err)
		}
	}
	if _, err := os.Stat(filepath.Join(state, "wa-session.db")); err == nil {
		t.Fatal("hardcoded session database name")
	}

	// Inbound: the WhatsApp message is acknowledged only after the core acks.
	chat := jid("573000000001", types.DefaultUserServer)
	acked := make(chan bool, 1)
	go func() { acked <- main.emit(message(chat, chat, types.EmptyJID, "W1", text("hola"))) }()
	ev := core.event("inbound")
	var in InboundEvent
	if err := json.Unmarshal(ev.Params, &in); err != nil || in.Account != "main" || in.Message.Text != "hola" || in.Message.PlatformID != chat.String()+"|W1" {
		t.Fatalf("%+v %v", in, err)
	}
	select {
	case <-acked:
		t.Fatal("acknowledged before the core stored it")
	case <-time.After(50 * time.Millisecond):
	}
	ok(t, core.call("ack", AckParams{Account: "main", Seq: in.Seq, OK: true}))
	if !<-acked {
		t.Fatal("not acknowledged after the core ack")
	}
	// A refused message stays unacknowledged.
	go func() { acked <- main.emit(message(chat, chat, types.EmptyJID, "W2", text("again"))) }()
	in2 := InboundEvent{}
	_ = json.Unmarshal(core.event("inbound").Params, &in2)
	ok(t, core.call("ack", AckParams{Account: "main", Seq: in2.Seq, OK: false}))
	if <-acked {
		t.Fatal("acknowledged a message the core refused")
	}

	// Outbound: reply-only per account.
	send := func(account, to string) Message {
		return core.call("send", SendParams{Account: account, ChatID: to, IdempotencyKey: "k", Text: "ok"})
	}
	if m := send("main", chat.String()); m.Error != nil {
		t.Fatalf("reply refused: %+v", m.Error)
	}
	if m := send("other", chat.String()); m.Error == nil || !m.Error.Permanent {
		t.Fatalf("account other never saw this chat: %+v", m)
	}
	if m := send("main", "999@s.whatsapp.net"); m.Error == nil || !m.Error.Permanent {
		t.Fatal("proactive send allowed")
	}

	// Core restart: the connection dies, the WhatsApp session stays up and
	// unstored messages are not acknowledged while no core is attached.
	core.nc.Close()
	time.Sleep(50 * time.Millisecond)
	if !main.Connected() {
		t.Fatal("bridge dropped the WhatsApp session when the core disconnected")
	}
	if main.emit(message(chat, chat, types.EmptyJID, "W3", text("while down"))) {
		t.Fatal("acknowledged with no core attached")
	}
	core2 := dialBridge(t, sock)
	ok(t, core2.call("attach", AttachParams{Account: "main", RiskAcceptance: Acceptance}))
	main.mu.Lock()
	connects := main.connects
	main.mu.Unlock()
	if connects != 1 {
		t.Fatalf("reconnected to WhatsApp %d times", connects)
	}
	var st StatusResult
	m := core2.call("status", AccountParams{Account: "main"})
	_ = json.Unmarshal(m.Result, &st)
	if !st.Connected || st.State != "connected" {
		t.Fatalf("status %+v", st)
	}
	go func() { acked <- main.emit(message(chat, chat, types.EmptyJID, "W4", text("after"))) }()
	_ = json.Unmarshal(core2.event("inbound").Params, &in2)
	ok(t, core2.call("ack", AckParams{Account: "main", Seq: in2.Seq, OK: true}))
	if !<-acked {
		t.Fatal("not delivered after the core came back")
	}

	// Forget erases the person from one account only.
	go func() { acked <- other.emit(message(chat, chat, types.EmptyJID, "O1", text("hi"))) }()
	ok(t, core2.call("attach", AttachParams{Account: "other", RiskAcceptance: Acceptance}))
	// attach re-pointed the sink: deliver to the new core connection.
	deadline := time.After(5 * time.Second)
	var got bool
	for !got {
		select {
		case e := <-core2.events:
			var oe InboundEvent
			_ = json.Unmarshal(e.Params, &oe)
			if e.Event == "inbound" && oe.Account == "other" {
				ok(t, core2.call("ack", AckParams{Account: "other", Seq: oe.Seq, OK: true}))
				got = true
			} else if e.Event == "inbound" {
				ok(t, core2.call("ack", AckParams{Account: oe.Account, Seq: oe.Seq, OK: true}))
			}
		case <-deadline:
			t.Fatal("no inbound for other")
		}
	}
	<-acked
	ok(t, core2.call("forget", ForgetParams{Account: "main", JIDs: []string{chat.String()}}))
	if m := core2.call("send", SendParams{Account: "main", ChatID: chat.String(), IdempotencyKey: "z", Text: "x"}); m.Error == nil {
		t.Fatal("main still knows the erased chat")
	}
	if m := core2.call("send", SendParams{Account: "other", ChatID: chat.String(), IdempotencyKey: "z", Text: "x"}); m.Error != nil {
		t.Fatalf("forget on main erased other: %+v", m.Error)
	}

	// Pairing streams QR codes and ends when the phone links the device.
	fresh.codes <- wm.QRChannelItem{Event: wm.QRChannelEventCode, Code: "2@abc"}
	fresh.codes <- wm.QRChannelSuccess
	done := make(chan Message, 1)
	go func() { done <- core2.call("pair", AccountParams{Account: "fresh"}) }()
	var qr QREvent
	deadline = time.After(5 * time.Second)
	for qr.Code == "" {
		select {
		case e := <-core2.events:
			if e.Event == "qr" {
				_ = json.Unmarshal(e.Params, &qr)
			}
		case <-deadline:
			t.Fatal("no qr event")
		}
	}
	if qr.Account != "fresh" || qr.Code != "2@abc" {
		t.Fatalf("%+v", qr)
	}
	ok(t, <-done)
	if _, err := os.Stat(filepath.Join(state, "wa-session-fresh.db")); err != nil {
		t.Fatal("pairing did not create its own session database", err)
	}
}

func attachedFake(t *testing.T, allow ...string) (*fakeClient, *rpcClient) {
	t.Helper()
	f := newFake()
	a, _ := buildAcct(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	s := newServer(ctx, a.dir)
	s.open = func(string) *acct { return a }
	serverConn, coreConn := net.Pipe()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.handle(serverConn)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
		s.wg.Wait()
	})
	core := newRPCClient(t, coreConn)
	ok(t, core.call("attach", AttachParams{Account: "main", RiskAcceptance: Acceptance, Allow: allow}))
	select {
	case <-f.ready:
	case <-time.After(5 * time.Second):
		t.Fatal("not connected")
	}
	return f, core
}

func TestEcho_FromLinkedDeviceEmitsEcho(t *testing.T) {
	for _, tc := range []struct {
		name string
		chat types.JID
		body *waE2E.Message
		edit bool
		echo bool
	}{
		{"direct", jid("200", types.DefaultUserServer), text("linked"), false, true},
		{"group", jid("200", types.GroupServer), text("linked"), false, false},
		{"edit", jid("200", types.DefaultUserServer), text("linked"), true, false},
		{"protocol", jid("200", types.DefaultUserServer), &waE2E.Message{ProtocolMessage: &waE2E.ProtocolMessage{}}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, core := attachedFake(t)
			self, lid := f.Self()
			e := message(tc.chat, lid, self, tc.name, tc.body)
			e.Info.IsFromMe, e.IsEdit = true, tc.edit
			if !f.emit(e) {
				t.Fatal("echo handling must complete without an ack")
			}
			// Follow with a valid echo to detect any unexpected event in order.
			if !tc.echo {
				e = message(jid("200", types.DefaultUserServer), lid, self, tc.name+"-marker", text("linked"))
				e.Info.IsFromMe = true
				f.emit(e)
			}
			wire := core.event("echo")
			var got Inbound
			if err := json.Unmarshal(wire.Params, &got); err != nil {
				t.Fatal(err)
			}
			if wire.ID != 0 || got.PlatformID != e.Info.Chat.String()+"|"+e.Info.ID ||
				got.SenderID != self.ToNonAD().String() || got.Account != "main" ||
				got.Channel != kind || got.ChatID != e.Info.Chat.String() || got.Text != "linked" {
				t.Fatalf("unexpected echo: %+v", got)
			}
		})
	}
}

func TestEcho_OwnSendNotEchoed(t *testing.T) {
	chat := jid("200", types.DefaultUserServer)
	f, core := attachedFake(t, chat.String())
	self, _ := f.Self()
	f.mu.Lock()
	f.onSend = func(sent sentMessage) {
		e := message(chat, self, types.EmptyJID, sent.id, sent.msg)
		e.Info.IsFromMe = true
		f.emit(e)
	}
	f.mu.Unlock()
	for _, key := range []string{"stable", ""} {
		res := core.call("send", SendParams{Account: "main", ChatID: chat.String(), Text: "sent", IdempotencyKey: key})
		ok(t, res)
		f.mu.Lock()
		sent := f.sent[len(f.sent)-1]
		f.mu.Unlock()
		var result SendResult
		if err := json.Unmarshal(res.Result, &result); err != nil {
			t.Fatal(err)
		}
		if sent.id == "" || result.PlatformID != chat.String()+"|"+sent.id {
			t.Fatalf("send used an untracked message ID: %+v", result)
		}
		e := message(chat, self, types.EmptyJID, sent.id, sent.msg)
		e.Info.IsFromMe = true
		if !f.emit(e) {
			t.Fatal("own send was not consumed")
		}
	}
	e := message(chat, self, types.EmptyJID, "linked", text("marker"))
	e.Info.IsFromMe = true
	f.emit(e)
	var got Inbound
	if err := json.Unmarshal(core.event("echo").Params, &got); err != nil || got.Text != "marker" {
		t.Fatalf("own send leaked as echo: %+v, %v", got, err)
	}
}

func expectDegraded(t *testing.T, core *rpcClient, reason string) {
	t.Helper()
	var got map[string]string
	if err := json.Unmarshal(core.event("state").Params, &got); err != nil {
		t.Fatal(err)
	}
	if len(got) != 3 || got["account"] != "main" || got["state"] != "degraded" || got["reason"] != reason {
		t.Fatalf("unexpected state event: %+v", got)
	}
}

func TestCoexistence_UndecryptableBurstOpensBreaker(t *testing.T) {
	f, core := attachedFake(t)
	for i, user := range []string{"200", "200", "201", "200", "200", "201", "201"} {
		chat := jid(user, types.DefaultUserServer)
		if !f.emit(&events.UndecryptableMessage{Info: types.MessageInfo{
			MessageSource: types.MessageSource{Chat: chat, Sender: chat},
		}}) {
			t.Errorf("failure %d was not acknowledged", i)
		}
	}
	expectDegraded(t, core, "undecryptable_burst")
	f.emit(&events.LoggedOut{})
	expectDegraded(t, core, "logged_out")
}

func TestCoexistence_HostedLIDDegrades(t *testing.T) {
	f, core := attachedFake(t)
	direct := jid("200", types.DefaultUserServer)
	hosted := jid("900", "hosted.lid")
	for i, e := range []*events.Message{
		message(hosted, direct, types.EmptyJID, "chat", text("stale")),
		message(direct, hosted, types.EmptyJID, "sender", text("stale")),
		message(direct, direct, hosted, "alias", text("stale")),
	} {
		if !f.emit(e) {
			t.Fatal("stale decrypted message was not consumed")
		}
		if i == 0 {
			expectDegraded(t, core, "hosted_lid_session")
		}
	}
	if !f.emit(&events.UndecryptableMessage{Info: types.MessageInfo{
		MessageSource: types.MessageSource{Chat: direct, Sender: hosted},
	}}) {
		t.Fatal("stale undecryptable message was not consumed")
	}
	// The next event proves that no hosted message or duplicate state reached the core.
	f.emit(&events.LoggedOut{})
	expectDegraded(t, core, "logged_out")
}

func TestCoexistence_LoggedOutDegrades(t *testing.T) {
	for _, tc := range []struct {
		name  string
		event *events.LoggedOut
	}{
		{"companion unlink", &events.LoggedOut{}},
		{"on connect", &events.LoggedOut{OnConnect: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, core := attachedFake(t)
			f.emit(tc.event)
			expectDegraded(t, core, "logged_out")
		})
	}
}
