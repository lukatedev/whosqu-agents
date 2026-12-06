package wabridge

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestControlCallsBoundBlockedWrites(t *testing.T) {
	for _, method := range []string{"attach", "forget"} {
		t.Run(method, func(t *testing.T) {
			client, peer := net.Pipe()
			defer peer.Close()
			s := &session{nc: client, enc: json.NewEncoder(client), calls: make(map[int64]chan message)}
			defer s.close()
			ctx, cancel := context.WithTimeout(t.Context(), 25*time.Millisecond)
			defer cancel()
			err := s.control(ctx, method, nil, nil)
			if !errors.Is(err, os.ErrDeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("%s returned %v, want deadline exceeded", method, err)
			}
		})
	}
}

func TestKeepaliveDetectsBridgeFailure(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	client, peer := net.Pipe()
	defer peer.Close()
	s := &session{nc: client, enc: json.NewEncoder(client), calls: make(map[int64]chan message), done: make(chan struct{})}
	defer s.close()
	go s.read()
	done := make(chan error, 1)
	c := &Channel{}
	go func() { done <- c.receive(ctx, s, nil, nil, time.Millisecond) }()
	if err := peer.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var req request
	if err := json.NewDecoder(peer).Decode(&req); err != nil || req.Method != "hello" {
		t.Fatalf("keepalive request = %+v, %v", req, err)
	}
	_ = peer.Close()
	select {
	case err := <-done:
		if !errors.Is(err, errBridgeDown) {
			t.Fatalf("keepalive loop returned %v", err)
		}
	case <-ctx.Done():
		t.Fatal("keepalive loop did not notice the disconnected bridge")
	}
}

func TestEraseLogsContactWithNoWhatsAppAddresses(t *testing.T) {
	e := newEnv(t, filepath.Join(t.TempDir(), "missing.sock"))
	c, err := New(t.Context(), e.cfg, e.deps)
	if err != nil {
		t.Fatal(err)
	}
	var log string
	c.log = func(msg string, _ ...any) { log += msg }
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	mustExec(t, db, `INSERT INTO contacts (id, created_at) VALUES ('contact-a', 1)`)
	if err := c.Subject().Erase(t.Context(), tenant, db, "contact-a"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(log, "contact erasure found no WhatsApp addresses") {
		t.Fatalf("erase without a WhatsApp address logged %q", log)
	}
}
