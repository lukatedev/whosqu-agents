package app

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"

	"github.com/lukatedev/whosqu-agents/internal/devices"
	"github.com/lukatedev/whosqu-agents/internal/push"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
)

func TestPushMasterFailureLogsAtErrorRateLimitedWithoutSecrets(t *testing.T) {
	var buf bytes.Buffer
	l := slog.New(slog.NewTextHandler(&buf, nil))
	m := &masterFailureLog{}
	err := errors.New("vault says https://secret.example/token")
	for range 20 {
		m.log(l, "dev1", "webhook", "acme", err)
	}
	out := buf.String()
	if n := strings.Count(out, "level=ERROR"); n != 1 {
		t.Fatalf("error lines = %d, want 1 (rate limited): %s", n, out)
	}
	for _, want := range []string{"device=dev1", "kind=webhook", "agent=acme", "class=other"} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q: %s", want, out)
		}
	}
	if strings.Contains(out, "secret.example") {
		t.Errorf("log leaks the error text: %s", out)
	}
}

func TestPushDispatcher_TargetLookupFailureIsLogged(t *testing.T) {
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "engine.db"), migrations.KindEngine)
	if err != nil {
		t.Fatal(err)
	}
	devs, err := devices.New(db, devices.Options{})
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close() // every lookup now fails
	synctest.Test(t, func(t *testing.T) {
		var buf bytes.Buffer
		d := newPushDispatcher(devs, &pushMaster{}, nil, slog.New(slog.NewTextHandler(&buf, nil)), nil)
		ctx, cancel := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { d.Run(ctx); close(done) }()
		d.Enqueue(push.Event{Kind: "approval.pending", Agent: "acme"})
		synctest.Wait()
		cancel()
		<-done
		if out := buf.String(); !strings.Contains(out, "push target lookup failed") || !strings.Contains(out, "agent=acme") {
			t.Fatalf("lookup failure not logged: %q", out)
		}
	})
}
