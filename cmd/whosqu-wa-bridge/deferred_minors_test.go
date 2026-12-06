package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/proto/waE2E"
	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type blockingSendClient struct {
	*fakeClient
	sending chan struct{}
}

func (c blockingSendClient) Send(ctx context.Context, _ types.JID, _ *waE2E.Message, _ types.MessageID) error {
	close(c.sending)
	<-ctx.Done()
	return ctx.Err()
}

func TestCoreDisconnectCancelsPairAndSend(t *testing.T) {
	root, cancel := context.WithCancel(t.Context())
	defer cancel()
	dir := t.TempDir()
	s := newServer(root, dir)
	pair := newFake()
	pair.paired = false
	pairAccount := newAcct(dir, "pair")
	pairAccount.open = func(context.Context, *sql.DB) (client, error) { return pair, nil }
	send := blockingSendClient{fakeClient: newFake(), sending: make(chan struct{})}
	send.connected = true
	sendAccount := newAcct(dir, "send")
	sendAccount.cli = send
	var err error
	sendAccount.db, err = openSession(root, sendAccount.path)
	if err != nil {
		t.Fatal(err)
	}
	defer sendAccount.db.Close()
	s.accts["pair"], s.accts["send"] = pairAccount, sendAccount
	core, bridge := net.Pipe()
	defer core.Close()
	done := make(chan struct{})
	go func() {
		s.handle(bridge)
		close(done)
	}()
	if err := core.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	enc := json.NewEncoder(core)
	if err := enc.Encode(Request{ID: 1, Method: "pair", Params: json.RawMessage(`{"account":"pair"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := enc.Encode(Request{ID: 2, Method: "send", Params: json.RawMessage(`{"account":"send","chat_id":"123@s.whatsapp.net","approved":true,"text":"test"}`)}); err != nil {
		t.Fatal(err)
	}
	for _, ready := range []<-chan struct{}{pair.ready, send.sending} {
		select {
		case <-ready:
		case <-time.After(time.Second):
			t.Fatal("RPC did not start")
		}
	}
	_ = core.Close()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("bridge waited on RPCs after the core disconnected")
	}
	if pair.Connected() || root.Err() != nil {
		t.Fatal("pair did not disconnect independently of the bridge")
	}
}

func TestForgetRollsBackEarlierDeletesOnFailure(t *testing.T) {
	dir := t.TempDir()
	ctx := t.Context()
	db, err := openSession(ctx, sessionPath(dir, "main"))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	const jid = "123@s.whatsapp.net"
	if err := remember(ctx, db, jid); err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, `CREATE TABLE whatsmeow_contacts (their_jid TEXT);
		INSERT INTO whatsmeow_contacts VALUES ('123@s.whatsapp.net');
		CREATE TRIGGER reject_contact_delete BEFORE DELETE ON whatsmeow_contacts
		BEGIN SELECT RAISE(ABORT, 'fixture delete failure'); END;`); err != nil {
		t.Fatal(err)
	}
	if err := forget(ctx, dir, "main", []string{jid}); err == nil || !strings.Contains(err.Error(), "fixture delete failure") {
		t.Fatalf("forget returned %v", err)
	}
	if known, err := knows(ctx, db, jid); err != nil || !known {
		t.Fatalf("earlier delete was not rolled back: known = %t, %v", known, err)
	}
}

type failingTypingClient struct{ *fakeClient }

func (c failingTypingClient) Typing(context.Context, types.JID, bool) error {
	return errors.New("fixture typing failure")
}

func TestTypingRPCLogsFailure(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	ctx := t.Context()
	dir := t.TempDir()
	s := newServer(ctx, dir)
	a := newAcct(dir, "main")
	s.accts["main"] = a
	a.cli = failingTypingClient{newFake()}
	db, err := openSession(ctx, a.path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	a.db = db
	if err := remember(ctx, db, "123@s.whatsapp.net"); err != nil {
		t.Fatal(err)
	}
	_, err = s.dispatch(ctx, nil, Request{Method: "typing", Params: json.RawMessage(`{"account":"main","chat_id":"123@s.whatsapp.net","active":true}`)})
	if err == nil || !strings.Contains(logs.String(), "sending typing indicator failed") ||
		!strings.Contains(logs.String(), "fixture typing failure") {
		t.Fatalf("typing error = %v, logs = %s", err, &logs)
	}
}

func TestWhatsAppKeepaliveEventsAreLogged(t *testing.T) {
	var logs bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	fake := newFake()
	a, _ := buildAcct(t, fake)
	stop := startAcct(t, a, fake)
	fake.emit(&events.KeepAliveTimeout{ErrorCount: 2, LastSuccess: time.Now()})
	fake.emit(&events.KeepAliveRestored{})
	stop()
	got := logs.String()
	if !strings.Contains(got, "WhatsApp keepalive timed out") || !strings.Contains(got, "consecutive_failures=2") ||
		!strings.Contains(got, "WhatsApp keepalive recovered") {
		t.Fatal(got)
	}
}
