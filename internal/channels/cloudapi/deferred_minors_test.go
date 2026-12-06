package cloudapi

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func TestAuthFailureAlertsOncePerMinute(t *testing.T) {
	var logs bytes.Buffer
	p := testParams(t, "")
	p.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1750000000, 0)
	c.now = func() time.Time { return now }
	fail := func() {
		t.Helper()
		err := c.apiError(t.Context(), http.StatusUnauthorized, []byte(`{"error":{"code":190}}`))
		if !errors.Is(err, errAuth) || !errors.Is(err, errRetry) || errors.Is(err, channels.ErrPermanent) {
			t.Fatalf("auth error should remain retryable: %v", err)
		}
	}
	assertAlerts := func(want int) {
		t.Helper()
		if rows, entries := p.Audits.count("cloudapi_auth", "deny"), strings.Count(logs.String(), "level=ERROR"); rows != want || entries != want {
			t.Fatalf("auth audit rows = %d, Error logs = %d, want %d each", rows, entries, want)
		}
	}
	fail()
	for range 5 {
		fail()
	}
	now = now.Add(59 * time.Second)
	fail()
	assertAlerts(1)
	now = now.Add(time.Second)
	fail()
	assertAlerts(2)
}

func TestUploadMissingOutboundRootIsRetryable(t *testing.T) {
	p := testParams(t, "")
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	root := p.Guard.Root
	if err := os.Remove(root); err != nil {
		t.Fatal(err)
	}
	att := core.Attachment{Path: filepath.Join(root, "example.pdf"), MIME: "application/pdf"}
	if _, err := c.uploadMedia(t.Context(), att); !errors.Is(err, os.ErrNotExist) || errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("missing root should be retryable: %v", err)
	}
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := c.uploadMedia(t.Context(), att); !errors.Is(err, os.ErrNotExist) || !errors.Is(err, channels.ErrPermanent) {
		t.Fatalf("missing file under existing root should be permanent: %v", err)
	}
}

func TestWebhookRetriesWhenInboundWindowCannotBeStored(t *testing.T) {
	var logs bytes.Buffer
	p := testParams(t, "")
	p.Deps.Log = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := newCh(t.Context(), p)
	if err != nil {
		t.Fatal(err)
	}
	deliveries := 0
	c.handle = func(context.Context, core.InboundMessage) error {
		deliveries++
		return nil
	}
	c.now = func() time.Time { return time.Unix(1750000000, 0) }
	db, release, err := p.Deps.OpenAgentDB(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	if _, err := db.ExecContext(t.Context(), `CREATE TRIGGER reject_window BEFORE INSERT ON cloudapi_windows
		BEGIN SELECT RAISE(ABORT, 'fixture window write failed'); END`); err != nil {
		t.Fatal(err)
	}
	body := inboundBody(c.phoneNumberID)
	if code := postSigned(c, body); code != http.StatusInternalServerError || deliveries != 0 {
		t.Fatalf("response = %d and deliveries = %d", code, deliveries)
	}
	if !strings.Contains(logs.String(), "could not record inbound service window") {
		t.Fatal(logs.String())
	}
	if _, err := db.ExecContext(t.Context(), `DROP TRIGGER reject_window`); err != nil {
		t.Fatal(err)
	}
	if code := postSigned(c, body); code != http.StatusOK || deliveries != 1 {
		t.Fatalf("retry response = %d and deliveries = %d", code, deliveries)
	}
	if err := c.checkWindow(t.Context(), "15550001111"); err != nil {
		t.Fatalf("service window after retry: %v", err)
	}
}
