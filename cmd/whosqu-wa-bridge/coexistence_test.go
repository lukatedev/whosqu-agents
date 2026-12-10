package main

import (
	"strconv"
	"testing"
	"time"

	"go.mau.fi/whatsmeow/types"
	"go.mau.fi/whatsmeow/types/events"
)

type stateRecorder struct {
	recordingSink
	states []StateEvent
}

func (r *stateRecorder) event(_ string, v any) error {
	r.states = append(r.states, v.(StateEvent))
	return nil
}

func TestCoexistence_BreakerTripsOnThirdAndRecovers(t *testing.T) {
	c := newAcct(t.TempDir(), "main")
	chat := jid("200", types.DefaultUserServer)
	start := time.Now()
	for i, offset := range []time.Duration{0, time.Minute, 2 * time.Minute, 31 * time.Minute, 32 * time.Minute} {
		want := i < 2 || i == 4
		if got := c.allowDecryptRetry(chat, start.Add(offset)); got != want {
			t.Errorf("retry at %s = %v, want %v", offset, got, want)
		}
	}
}

func TestCoexistence_DegradedRateLimited(t *testing.T) {
	c := newAcct(t.TempDir(), "main")
	s := &stateRecorder{}
	c.setSink(s)
	start := time.Now()
	c.degraded("hosted_lid_session", start)
	c.degraded("hosted_lid_session", start.Add(10*time.Minute-time.Second))
	c.degraded("logged_out", start)
	c.degraded("logged_out", start.Add(time.Minute))
	c.degraded("hosted_lid_session", start.Add(10*time.Minute))
	if len(s.states) != 3 || s.states[0].Reason != "hosted_lid_session" ||
		s.states[1].Reason != "logged_out" || s.states[2].Reason != "hosted_lid_session" {
		t.Fatalf("unexpected state events: %+v", s.states)
	}
}

func TestCoexistence_RecoveredStateEmitted(t *testing.T) {
	f := newFake()
	c, _ := buildAcct(t, f)
	s := &stateRecorder{}
	c.setSink(s)
	defer startAcct(t, c, f)()

	for _, user := range []string{"200", "201"} {
		chat := jid(user, types.DefaultUserServer)
		e := message(chat, chat, types.EmptyJID, "message", text("hello"))
		for range 3 {
			f.emit(&events.UndecryptableMessage{Info: e.Info})
		}
	}
	first := jid("200", types.DefaultUserServer)
	f.emit(message(first, first, types.EmptyJID, "first", text("hello")))
	if len(s.states) != 1 || s.states[0].State != "degraded" {
		t.Fatalf("premature recovery: %+v", s.states)
	}
	second := jid("201", types.DefaultUserServer)
	f.emit(message(second, second, types.EmptyJID, "second", text("hello")))
	f.emit(message(second, second, types.EmptyJID, "third", text("hello")))
	if got := c.suppressed.Load(); got != 2 {
		t.Errorf("suppressed failures = %d, want 2", got)
	}
	want := StateEvent{Account: "main", State: "connected", Reason: "recovered"}
	if len(s.states) != 2 || s.states[1] != want {
		t.Fatalf("missing or repeated recovery: %+v", s.states)
	}

	hosted := jid("900", types.HostedLIDServer)
	f.emit(message(first, first, hosted, "hosted", text("discard")))
	f.emit(message(first, first, types.EmptyJID, "healthy", text("hello")))
	if len(s.states) != 4 || s.states[2].Reason != "hosted_lid_session" || s.states[3] != want {
		t.Fatalf("missing hosted LID recovery: %+v", s.states)
	}
}

func TestEcho_SentIDCacheTTL24h(t *testing.T) {
	c := newAcct(t.TempDir(), "main")
	start := time.Now()
	c.trackSend("sent", start)
	if !c.sentByBridge("sent", start.Add(24*time.Hour-time.Second)) {
		t.Error("sent ID expired before 24 hours")
	}
	if c.sentByBridge("sent", start.Add(24*time.Hour)) {
		t.Error("sent ID still tracked at 24 hours")
	}
}

func TestCoexistence_HostedLIDAckedBothPaths(t *testing.T) {
	f := newFake()
	c, s := buildAcct(t, f)
	defer startAcct(t, c, f)()
	direct := jid("200", types.DefaultUserServer)
	hosted := jid("900", types.HostedLIDServer)
	e := message(direct, direct, hosted, "hosted", text("discard"))
	if !f.emit(e) {
		t.Error("decrypted hosted LID was not acknowledged")
	}
	if !f.emit(&events.UndecryptableMessage{Info: e.Info}) {
		t.Error("undecryptable hosted LID was not acknowledged")
	}
	if got := s.messages(); len(got) != 0 {
		t.Fatalf("hosted LID delivered: %+v", got)
	}
}

func TestEcho_SentIDCacheEvictsExpiredAndOldest(t *testing.T) {
	c := newAcct(t.TempDir(), "main")
	start := time.Now()
	c.trackSend("expired", start)
	for i := range maxSentIDs - 1 {
		c.trackSend(strconv.Itoa(i), start.Add(time.Minute))
	}
	now := start.Add(24 * time.Hour)
	c.trackSend("new", now)
	if _, found := c.sentIDs["expired"]; found || !c.sentByBridge("0", now) {
		t.Fatal("expired ID was not removed before live IDs")
	}
	c.trackSend("newer", now)
	if len(c.sentIDs) != 4096 || c.sentByBridge("0", now) || !c.sentByBridge("1", now) {
		t.Fatal("full cache did not evict exactly the oldest ID")
	}
}

func TestCoexistence_BreakerCapEvictsOldest(t *testing.T) {
	c := newAcct(t.TempDir(), "main")
	start := time.Now()
	for i := range maxBreakers + 1 {
		c.allowDecryptRetry(jid(strconv.Itoa(i), types.DefaultUserServer), start.Add(time.Duration(i)*time.Millisecond))
	}
	if _, found := c.breakers[jid("0", types.DefaultUserServer)]; found || len(c.breakers) != 4096 {
		t.Fatal("full breaker map did not evict the oldest chat")
	}
}
