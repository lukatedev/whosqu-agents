package webrelay

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func runUntil(t *testing.T, c *Channel, cond func() bool) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Run(ctx, func(context.Context, core.InboundMessage) error { return nil })
	}()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	ok := cond()
	cancel()
	<-done
	if !ok {
		t.Fatal("condition not met")
	}
}

// sfh #1: a rejected token is reported as its own state and logged at Error.
func TestRun_RevokedTokenIsVisible(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "no", http.StatusUnauthorized) }))
	defer server.Close()
	var logs syncBuf
	deps, _ := testDeps(t)
	deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := New(context.Background(), cfg(server.URL), deps)
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, c, func() bool { return c.State() == "unauthorized" })
	if !strings.Contains(logs.String(), "level=ERROR") || !strings.Contains(logs.String(), "HTTP 401") {
		t.Fatal(logs.String())
	}
}

// sfh #1: a transport failure keeps its cause and is logged.
func TestRun_TransportErrorKeepsCauseAndIsLogged(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	url := server.URL
	server.Close()
	var logs syncBuf
	deps, _ := testDeps(t)
	deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := New(context.Background(), cfg(url), deps)
	if err != nil {
		t.Fatal(err)
	}
	runUntil(t, c, func() bool { return strings.Contains(logs.String(), "poll failed") })
	if !strings.Contains(logs.String(), "connection refused") {
		t.Fatal(logs.String())
	}
}
