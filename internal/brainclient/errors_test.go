package brainclient

import (
	"bytes"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// fakeBrain serves h on a private Unix socket and returns a client for it.
func fakeBrain(t *testing.T, timeout time.Duration, h http.HandlerFunc) *UnixClient {
	t.Helper()
	dir, err := os.MkdirTemp("", "brain-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.Chmod(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, "brain.sock")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0o600); err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: h}
	go func() { _ = srv.Serve(l) }()
	t.Cleanup(func() { _ = srv.Close() })
	gateway := extfake.NewGateway()
	callbacks, err := NewCallbacks(gateway, []string{"synthetic/model"})
	if err != nil {
		t.Fatal(err)
	}
	c, err := New(Config{Socket: path, Key: bytes.Repeat([]byte{'K'}, 32), Callbacks: callbacks, Timeout: timeout})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.http.CloseIdleConnections)
	return c
}

func TestBrainClient_StatusesAreTypedErrors(t *testing.T) {
	status := 0
	c := fakeBrain(t, 5*time.Second, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(`{"error":"synthetic reason"}`))
	})
	id := testIdentity(t)
	for _, tc := range []struct {
		status    int
		want      error
		retryable bool
	}{
		{http.StatusBadRequest, ErrBadRequest, false},
		{http.StatusUnauthorized, ErrUnauthorized, false},
		{http.StatusForbidden, ErrForbidden, false},
		{http.StatusRequestEntityTooLarge, ErrTooLarge, false},
		{http.StatusServiceUnavailable, ErrUnavailable, true},
	} {
		status = tc.status
		_, err := c.Chunk(t.Context(), ChunkRequest{Call: Call{Identity: id}, Markdown: "text", Strategy: "paragraph", MaxTokens: 100})
		var statusErr *StatusError
		if !errors.Is(err, tc.want) || !errors.As(err, &statusErr) || statusErr.Status != tc.status || statusErr.Message != "synthetic reason" {
			t.Errorf("HTTP %d: err = %v, want %v with the status and reason", tc.status, err, tc.want)
		}
		if Retryable(err) != tc.retryable {
			t.Errorf("HTTP %d: Retryable = %v", tc.status, !tc.retryable)
		}
		for _, other := range []error{ErrBadRequest, ErrUnauthorized, ErrForbidden, ErrTooLarge, ErrUnavailable} {
			if other != tc.want && errors.Is(err, other) {
				t.Errorf("HTTP %d also matches %v", tc.status, other)
			}
		}
	}
	status = http.StatusInternalServerError
	if _, err := c.Chunk(t.Context(), ChunkRequest{Call: Call{Identity: id}, Markdown: "text", Strategy: "paragraph", MaxTokens: 100}); err == nil || errors.Is(err, ErrBadRequest) || Retryable(err) {
		t.Errorf("HTTP 500 = %v", err)
	}
}

func TestBrainClient_SetupGetsTwiceTheTimeoutOfOtherCalls(t *testing.T) {
	const timeout = 300 * time.Millisecond
	c := fakeBrain(t, timeout, func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(timeout * 3 / 2) // longer than one timeout, shorter than two
		_, _ = w.Write([]byte(`{}`))
	})
	id := testIdentity(t)
	if _, err := c.Setup(t.Context(), SetupRequest{Call: Call{Identity: id}, Markdown: "text"}); err != nil {
		t.Fatalf("Setup with two sequential model calls: %v", err)
	}
	if _, err := c.Chunk(t.Context(), ChunkRequest{Call: Call{Identity: id}, Markdown: "text", Strategy: "paragraph", MaxTokens: 100}); err == nil {
		t.Fatal("a call slower than the timeout succeeded")
	}
}
