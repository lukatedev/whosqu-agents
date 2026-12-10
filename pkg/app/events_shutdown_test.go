package app

import (
	"bufio"
	"context"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/config"
)

// TestShutdown_OpenEventStreamDoesNotDelayStop proves an open GET /v1/events
// does not hold http.Server.Shutdown until its 5s timeout.
func TestShutdown_OpenEventStreamDoesNotDelayStop(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	home := config.Home(t.TempDir())
	i, err := New(WithHome(home), WithAdminAddr(addr), WithPanelAddr("off")).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	_, tok, err := admin.CreateToken(t.Context(), i.Store().Engine(), "ops", admin.RoleStudio)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- i.Run(ctx) }()

	var resp *http.Response
	for range 100 {
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+addr+"/v1/events", nil)
		req.Header.Set("Authorization", "Bearer "+tok)
		if resp, err = http.DefaultClient.Do(req); err == nil {
			break
		}
		select {
		case runErr := <-done:
			t.Fatalf("Run ended early: %v", runErr)
		case <-time.After(20 * time.Millisecond):
		}
	}
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
	line, err := bufio.NewReader(resp.Body).ReadString('\n')
	if err != nil || !strings.HasPrefix(line, "retry:") {
		t.Fatalf("first line %q, %v", line, err)
	}

	start := time.Now()
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Run: %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Run did not return")
	}
	if d := time.Since(start); d > 3*time.Second {
		t.Fatalf("shutdown with an open stream took %v", d)
	}
}
