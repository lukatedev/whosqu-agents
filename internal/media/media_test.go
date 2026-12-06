package media

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type quotaCheck func(core.Identity, int64, int64) error

func (q quotaCheck) CheckFiles(id core.Identity, used, actual int64) error {
	return q(id, used, actual)
}

func TestMedia_P6_SniffsAndEnforcesActualByteQuota(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "public", TenantID: "media-test", Kind: core.ProfilePublic}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "customer", core.TrustCustomer, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	data := "%PDF-1.4\n" + strings.Repeat("x", 256)
	var limit int64 = 10
	var quotaCalls int
	blob := extfake.NewChannel("test", "account")
	blob.PutBlob("file", []byte(data))
	proc, err := New(Config{Home: home, Tenant: p.TenantID,
		Fetch: func(ctx context.Context, _ core.InboundMessage, att core.Attachment) (io.ReadCloser, error) {
			return blob.Fetch(ctx, att)
		},
		Quota: quotaCheck(func(got core.Identity, used, actual int64) error {
			quotaCalls++
			if got != id || used != 0 || actual != int64(len(data)) {
				t.Errorf("quota received identity %v and bytes (%d, %d)", got, used, actual)
			}
			if used+actual > limit {
				return core.ErrQuotaExceeded
			}
			return nil
		})})
	if err != nil {
		t.Fatal(err)
	}
	msg := core.InboundMessage{Attachments: []core.Attachment{{Ref: "file", Name: "audio.mp3", Size: 1, MIME: "audio/mpeg"}}}
	parts, err := proc.Prepare(t.Context(), id, msg)
	if err != nil || len(parts) != 1 || parts[0].Attachment != nil || !strings.Contains(parts[0].Text, "could not be stored") {
		t.Fatalf("quota bypass: %+v %v", parts, err)
	}
	dir, err := home.TenantDir(id.Tenant)
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(filepath.Join(dir, ContactDir(id.Principal))); err != nil || len(entries) != 0 {
		t.Fatalf("rejected attachment left files: %v %v", entries, err)
	}
	limit = int64(len(data))
	for range 2 {
		parts, err = proc.Prepare(t.Context(), id, msg)
		if err != nil || len(parts) != 1 || parts[0].Attachment == nil || parts[0].Trust != core.TrustUntrusted {
			t.Fatalf("expected untrusted attachment: %+v %v", parts, err)
		}
		att := parts[0].Attachment
		if att.MIME != "application/pdf" || filepath.Ext(att.Name) != ".pdf" || att.Size != limit {
			t.Fatalf("type or size was taken from untrusted metadata: %+v", att)
		}
		st, err := os.Stat(filepath.Join(dir, att.Path))
		if err != nil {
			t.Fatal(err)
		}
		if st.Mode().Perm() != 0o600 {
			t.Fatalf("attachment has mode %o", st.Mode().Perm())
		}
	}
	if quotaCalls != 2 {
		t.Fatalf("duplicate bytes counted again: %d checks", quotaCalls)
	}
}

func TestMedia_P6_CapsCachedAndGeneratedTranscripts(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "public", TenantID: "media-test", Kind: core.ProfilePublic}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "customer", core.TrustCustomer, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	g := extfake.NewGateway()
	text := strings.Repeat("á", maxTranscript)
	g.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if req.Purpose != "transcription" {
			return ext.ModelResponse{}, errors.New("unexpected model request")
		}
		return ext.ModelResponse{Message: core.Message{Parts: []core.Part{{Text: text}}}}, nil
	}
	proc, err := New(Config{Home: home, Tenant: p.TenantID, Gateway: g,
		Fetch: func(context.Context, core.InboundMessage, core.Attachment) (io.ReadCloser, error) {
			return io.NopCloser(strings.NewReader("OggS synthetic OpusHead")), nil
		}})
	if err != nil {
		t.Fatal(err)
	}
	msg := core.InboundMessage{Attachments: []core.Attachment{{Ref: "audio"}}}
	dir, err := home.TenantDir(id.Tenant)
	if err != nil {
		t.Fatal(err)
	}
	for pass := range 2 {
		parts, err := proc.Prepare(t.Context(), id, msg)
		if err != nil || len(parts) != 1 || parts[0].Trust != core.TrustUntrusted || !strings.HasSuffix(parts[0].Text, "[truncated]]") {
			t.Fatalf("expected capped untrusted transcription: %v", err)
		}
		paths, err := filepath.Glob(filepath.Join(dir, ContactDir(id.Principal), "*.transcript"))
		if err != nil || len(paths) != 1 {
			t.Fatalf("missing transcript: %v %v", paths, err)
		}
		st, err := os.Stat(paths[0])
		if err != nil {
			t.Fatal(err)
		}
		if pass == 0 {
			if st.Size() > maxTranscript || st.Mode().Perm() != 0o600 {
				t.Fatalf("unsafe cached transcript: %d bytes, mode %o", st.Size(), st.Mode().Perm())
			}
			if err := os.WriteFile(paths[0], []byte(text), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		if len(parts[0].Text) > maxTranscript+128 {
			t.Fatal("oversized transcript reached the prompt")
		}
	}
	if got := len(g.GenerateCalls()); got != 1 {
		t.Fatalf("expected exactly one transcription, got %d", got)
	}
}
