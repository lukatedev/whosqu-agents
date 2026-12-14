package media

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/gateway/gemini"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// providerGateway runs a real Gemini provider against a fake server, loading
// attachments through the same confined reader the engine wires.
type providerGateway struct {
	p    ext.Provider
	read httpx.AttachmentReader
}

func (g providerGateway) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	return g.p.Generate(httpx.WithAttachmentReader(ctx, g.read), req)
}
func (providerGateway) Embed(context.Context, ext.EmbedRequest) (ext.EmbedResponse, error) {
	return ext.EmbedResponse{}, core.ErrPermissionDenied
}

func TestMedia_TranscriptionSendsAudioBytes(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "public", TenantID: "media-audio", Kind: core.ProfilePublic, Models: []string{"gemini/gemini-test"}}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(p.TenantID, p, "customer", core.TrustCustomer, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	voice := append([]byte("OggS"), []byte("OpusHead synthetic voice note")...)
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"quiero dos pizzas"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()
	blob := extfake.NewChannel("test", "account")
	blob.PutBlob("voice", voice)
	proc, err := New(Config{Home: home, Tenant: p.TenantID,
		Gateway: providerGateway{p: gemini.New(srv.URL, "k", srv.Client()), read: Reader(home)},
		Fetch: func(ctx context.Context, _ core.InboundMessage, att core.Attachment) (io.ReadCloser, error) {
			return blob.Fetch(ctx, att)
		},
		Models: func(core.ProfileID) []string { return p.Models }})
	if err != nil {
		t.Fatal(err)
	}
	msg := core.InboundMessage{Attachments: []core.Attachment{{Ref: "voice", Name: "voice.ogg", MIME: "audio/ogg", Size: 1}}}
	parts, err := proc.Prepare(t.Context(), id, msg)
	if err != nil || len(parts) != 1 || !strings.Contains(parts[0].Text, "transcript: quiero dos pizzas") {
		t.Fatalf("transcription result: %+v %v", parts, err)
	}
	if !strings.Contains(body, `"mimeType":"audio/ogg"`) || !strings.Contains(body, base64.StdEncoding.EncodeToString(voice)) {
		t.Fatalf("audio bytes did not reach the model:\n%s", body)
	}
}

func TestMedia_ReaderConfinesToOwnPrincipalFiles(t *testing.T) {
	home := config.Home(t.TempDir())
	p := core.Profile{ID: "public", TenantID: "media-read", Kind: core.ProfilePublic}
	if err := home.InitTenant(p.TenantID, p.ID); err != nil {
		t.Fatal(err)
	}
	mk := func(principal core.PrincipalID) core.Identity {
		id, err := core.NewIdentity(p.TenantID, p, principal, core.TrustCustomer, core.OriginDirect, "chat", "turn")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	owner, other := mk("customer"), mk("someone-else")
	name := strings.Repeat("a", 64) + ".png"
	dir, err := home.TenantDir(p.TenantID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, ContactDir(owner.Principal)), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ContactDir(owner.Principal), name), []byte("bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	read := Reader(home)
	good := core.Attachment{Path: ContactDir(owner.Principal) + "/" + name}
	if b, err := read(t.Context(), owner, good, 100); err != nil || string(b) != "bytes" {
		t.Fatalf("own file: %q %v", b, err)
	}
	if _, err := read(t.Context(), other, good, 100); err == nil {
		t.Error("another principal read the file")
	}
	for _, bad := range []string{"../../etc/hostname", ContactDir(owner.Principal) + "/../" + name, "agent.yaml", ContactDir(owner.Principal) + "/x.png", "/etc/hostname"} {
		if _, err := read(t.Context(), owner, core.Attachment{Path: bad}, 100); err == nil {
			t.Errorf("path %q was readable", bad)
		}
	}
	if _, err := read(t.Context(), owner, good, 2); err == nil {
		t.Error("size limit ignored")
	}
}
