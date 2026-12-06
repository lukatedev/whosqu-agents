package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net"
	"strings"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types/events"
)

// sfh #4: a connect failure that is a ban, logout or outdated client is held for
// the fatal delay; the reason is kept in the state; other reasons back off.
func TestConnectFailureReasonDecidesTheHold(t *testing.T) {
	for _, tc := range []struct {
		reason events.ConnectFailureReason
		fatal  bool
	}{
		{events.ConnectFailureLoggedOut, true}, {events.ConnectFailureTempBanned, true}, {events.ConnectFailureMainDeviceGone, true},
		{events.ConnectFailureUnknownLogout, true}, {events.ConnectFailureClientOutdated, true},
		{events.ConnectFailureGeneric, false}, {events.ConnectFailureServiceUnavailable, false}, {events.ConnectFailureInternalServerError, false},
	} {
		f := newFake()
		c, _ := buildAcct(t, f)
		c.fatal = time.Hour
		done := make(chan struct{})
		var hold time.Duration
		go func() { hold, _ = c.run(t.Context()); close(done) }()
		<-f.ready
		f.emit(&events.ConnectFailure{Reason: tc.reason})
		<-done
		if (hold == time.Hour) != tc.fatal || (!tc.fatal && hold != 0) {
			t.Fatalf("reason %d: hold %v", tc.reason, hold)
		}
		if st := c.getState(); !strings.Contains(st, tc.reason.NumberString()) {
			t.Fatalf("reason %d not in state %q", tc.reason, st)
		}
	}
}

func TestRetryDelayGrowsAndIsBounded(t *testing.T) {
	r := retryDelay{}
	want := []time.Duration{5 * time.Second, 10 * time.Second, 20 * time.Second, 40 * time.Second, 80 * time.Second, 160 * time.Second, 300 * time.Second, 300 * time.Second}
	for i, w := range want {
		if got := r.next(); got != w {
			t.Fatalf("step %d: %v want %v", i, got, w)
		}
	}
	r.reset()
	if r.next() != 5*time.Second {
		t.Fatal("reset")
	}
}

// sfh #17: a peer that is not a Unix socket cannot be verified and is refused.
func TestCheckPeerFailsClosedForNonUnixConn(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	if err := checkPeer(a); err == nil {
		t.Fatal("accepted a connection whose peer cannot be checked")
	}
}

// sfh #5: an inbound message that is not acknowledged is logged with account and seq.
func TestDeliverLogsWhyItReturnsFalse(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)
	closed := make(chan struct{})
	close(closed)
	nc, peer := net.Pipe()
	defer nc.Close()
	defer peer.Close()
	c := &conn{nc: nc, enc: json.NewEncoder(io.Discard), closed: closed, pending: map[int64]chan bool{}}
	if c.deliver(context.Background(), "main", Inbound{}) {
		t.Fatal("must not acknowledge")
	}
	if out := buf.String(); !strings.Contains(out, "closed before acknowledging") || !strings.Contains(out, "account=main") || !strings.Contains(out, "seq=1") {
		t.Fatal(out)
	}
}
