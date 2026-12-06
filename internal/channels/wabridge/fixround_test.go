package wabridge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// sfh #5: a failed store is logged with its cause, account and seq.
func TestDeliver_StoreFailureIsLogged(t *testing.T) {
	b := newBridge(t, 0o600)
	e := newEnv(t, b.path)
	c, _ := New(t.Context(), e.cfg, e.deps)
	c.retry = channels.Backoff{Min: 5 * time.Millisecond, Max: 10 * time.Millisecond}
	var mu sync.Mutex
	var logs []string
	c.log = func(msg string, args ...any) { mu.Lock(); logs = append(logs, msg+fmt.Sprint(args...)); mu.Unlock() }
	stop := runChannel(t, c, func(context.Context, core.InboundMessage) error { return errors.New("database is full") })
	defer stop()
	waitFor(t, b.attached)
	waitSession(t, c)
	b.push("inbound", inboundEvent{Account: "main", Seq: 41, Message: core.InboundMessage{PlatformID: "p", ChatID: "5@s.whatsapp.net", Text: "x"}})
	if a := <-b.acks; a.OK {
		t.Fatal("must nack")
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(logs, "\n")
	if !strings.Contains(all, "did not store") || !strings.Contains(all, "database is full") || !strings.Contains(all, "41") || !strings.Contains(all, "main") {
		t.Fatal(all)
	}
}

// go #7, sfh #11: a duplicate reply id cannot block the reader, malformed lines
// are logged and the end of the connection keeps its cause.
func TestSession_DuplicateReplyDoesNotBlockAndCauseIsKept(t *testing.T) {
	client, server := net.Pipe()
	events := make(chan string, 4)
	var mu sync.Mutex
	var warns []string
	s := &session{nc: client, enc: json.NewEncoder(client), calls: map[int64]chan message{7: make(chan message, 1)},
		done: make(chan struct{}), onEvent: func(m message) { events <- m.Event },
		warn: func(msg string, _ ...any) { mu.Lock(); warns = append(warns, msg); mu.Unlock() }}
	go s.read()
	io.WriteString(server, `{"id":7,"result":{}}`+"\n"+`{"id":7,"result":{}}`+"\n"+"not json\n"+`{"event":"ping"}`+"\n")
	select {
	case ev := <-events:
		if ev != "ping" {
			t.Fatal(ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("reader blocked on a duplicate reply")
	}
	server.Close()
	<-s.done
	if !errors.Is(s.cause(), io.EOF) {
		t.Fatal(s.cause())
	}
	mu.Lock()
	defer mu.Unlock()
	all := strings.Join(warns, "|")
	if !strings.Contains(all, "duplicate reply") || !strings.Contains(all, "malformed line") {
		t.Fatal(all)
	}
}
