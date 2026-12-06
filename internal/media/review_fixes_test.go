package media

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func fixtureProcessor(t *testing.T, cfg Config) (*Processor, core.Identity, *bytes.Buffer) {
	t.Helper()
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "public", TenantID: "media-test", Kind: core.ProfilePublic}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "customer", core.TrustCustomer, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	logs := &bytes.Buffer{}
	cfg.Home, cfg.Tenant = home, p.TenantID
	cfg.Log = slog.New(slog.NewTextHandler(logs, nil))
	proc, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	return proc, id, logs
}

func audio() (io.ReadCloser, error) {
	return io.NopCloser(strings.NewReader("OggS synthetic OpusHead")), nil
}

// Review sfh #7 and #11: a failing transcription degrades to the stored
// attachment instead of failing the message, and the cause is logged.
func TestPrepare_TranscriptionFailureDegradesAndLogsClass(t *testing.T) {
	for name, fail := range map[string]struct {
		err   error
		class string
	}{
		"transient failure":  {&ext.ProviderError{Provider: "fake", Status: 503, Retryable: true, Err: errors.New("overloaded")}, "transient"},
		"revoked key":        {&ext.ProviderError{Provider: "fake", Status: 401, Err: errors.New("key revoked")}, "permanent"},
		"permission refused": {core.ErrPermissionDenied, "permanent"},
	} {
		t.Run(name, func(t *testing.T) {
			g := extfake.NewGateway()
			g.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
				return ext.ModelResponse{}, fail.err
			}
			proc, id, logs := fixtureProcessor(t, Config{Gateway: g,
				Fetch: func(context.Context, core.InboundMessage, core.Attachment) (io.ReadCloser, error) { return audio() }})
			parts, err := proc.Prepare(t.Context(), id, core.InboundMessage{Attachments: []core.Attachment{{Ref: "audio"}}})
			if err != nil || len(parts) != 1 || parts[0].Attachment == nil {
				t.Fatalf("the voice note was not passed through as an attachment: %+v %v", parts, err)
			}
			if !strings.Contains(logs.String(), "class="+fail.class) {
				t.Fatalf("the cause was not logged with class %s: %s", fail.class, logs.String())
			}
		})
	}
}

func TestPrepare_CancelledTranscriptionStillFails(t *testing.T) {
	g := extfake.NewGateway()
	ctx, cancel := context.WithCancel(t.Context())
	g.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		cancel()
		return ext.ModelResponse{}, context.Canceled
	}
	proc, id, _ := fixtureProcessor(t, Config{Gateway: g,
		Fetch: func(context.Context, core.InboundMessage, core.Attachment) (io.ReadCloser, error) { return audio() }})
	if _, err := proc.Prepare(ctx, id, core.InboundMessage{Attachments: []core.Attachment{{Ref: "audio"}}}); err == nil {
		t.Fatal("a cancelled turn must not be hidden")
	}
}

// Review sfh #10: a stalled download is bounded and refused with a logged cause.
func TestPrepare_StalledDownloadIsBoundedAndLogged(t *testing.T) {
	old := downloadTimeout
	downloadTimeout = 100 * time.Millisecond
	defer func() { downloadTimeout = old }()
	proc, id, logs := fixtureProcessor(t, Config{
		Fetch: func(ctx context.Context, _ core.InboundMessage, _ core.Attachment) (io.ReadCloser, error) {
			r, w := io.Pipe()
			go func() { <-ctx.Done(); w.CloseWithError(ctx.Err()) }()
			return r, nil
		}})
	start := time.Now()
	parts, err := proc.Prepare(t.Context(), id, core.InboundMessage{Attachments: []core.Attachment{{Ref: "slow"}}})
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Fatalf("the download was not bounded: %v", elapsed)
	}
	if err != nil || len(parts) != 1 || !strings.Contains(parts[0].Text, "could not be stored") {
		t.Fatalf("a stalled download must degrade to a note: %+v %v", parts, err)
	}
	if !strings.Contains(logs.String(), "timed out") {
		t.Fatalf("the cause was not logged: %s", logs.String())
	}
}
