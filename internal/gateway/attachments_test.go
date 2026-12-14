package gateway

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/gateway/anthropic"
	"github.com/lukatedev/whosqu-agents/internal/gateway/gemini"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/gateway/openai"
	"github.com/lukatedev/whosqu-agents/internal/gateway/responses"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

var (
	pngBytes  = append([]byte("\x89PNG\r\n\x1a\n"), []byte("synthetic-image")...)
	oggBytes  = []byte("OggSsynthetic-voice-note")
	wavBytes  = []byte("RIFFsynthetic-wave")
	mp4Bytes  = []byte("synthetic-video-bytes")
	pdfBytes  = []byte("%PDF-1.4 synthetic")
	attBlobs  = map[string][]byte{"img.png": pngBytes, "voice.ogg": oggBytes, "clip.wav": wavBytes, "clip.mp4": mp4Bytes, "doc.pdf": pdfBytes, "fake.png": []byte("not an image at all")}
	attachmts = []core.Attachment{
		{Name: "img.png", Path: "img.png", MIME: "image/png", Size: int64(len(pngBytes))},
		{Name: "voice.ogg", Path: "voice.ogg", MIME: "audio/ogg", Size: int64(len(oggBytes))},
		{Name: "clip.wav", Path: "clip.wav", MIME: "audio/wav", Size: int64(len(wavBytes))},
		{Name: "clip.mp4", Path: "clip.mp4", MIME: "video/mp4", Size: int64(len(mp4Bytes))},
		{Name: "doc.pdf", Path: "doc.pdf", MIME: "application/pdf", Size: int64(len(pdfBytes))},
		{Name: "fake.png", Path: "fake.png", MIME: "image/png", Size: 19},
	}
)

func b64(b []byte) string { return base64.StdEncoding.EncodeToString(b) }

// attachmentRequest sends one user message with every fixture attachment and
// returns the raw provider request body.
func attachmentRequest(t *testing.T, kind, reply string, model string) string {
	t.Helper()
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(reply))
	}))
	t.Cleanup(srv.Close)
	var p ext.Provider
	switch kind {
	case "gemini":
		p = gemini.New(srv.URL, "k", srv.Client())
	case "openai":
		p = openai.New(srv.URL, "k", srv.Client())
	case "responses":
		p = responses.New(srv.URL, "k", srv.Client())
	case "anthropic":
		p = anthropic.New(srv.URL, "k", srv.Client())
	}
	parts := []core.Part{{Text: "mira esto", Trust: core.TrustCustomer}}
	for i := range attachmts {
		parts = append(parts, core.Part{Attachment: &attachmts[i], Trust: core.TrustUntrusted})
	}
	reader := func(_ context.Context, _ core.Identity, att core.Attachment, limit int64) ([]byte, error) {
		b, ok := attBlobs[att.Path]
		if !ok || int64(len(b)) > limit {
			return nil, core.ErrNotFound
		}
		return b, nil
	}
	ctx := httpx.WithAttachmentReader(t.Context(), reader)
	_, err := p.Generate(ctx, ext.ModelRequest{Models: []string{kind + "/" + model}, MaxOutputTokens: 16,
		Messages: []core.Message{{Role: core.RoleUser, Parts: parts}}})
	if err != nil {
		t.Fatalf("%s: %v", kind, err)
	}
	return body
}

func wantAll(t *testing.T, body string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("request lacks %q:\n%s", w, body)
		}
	}
}

func wantNone(t *testing.T, body string, bad ...string) {
	t.Helper()
	for _, w := range bad {
		if strings.Contains(body, w) {
			t.Errorf("request must not contain %q:\n%s", w, body)
		}
	}
}

// failClosed checks what every provider must do with a type it cannot send
// and with an image whose bytes disagree with the declared type.
func failClosed(t *testing.T, body string) {
	wantAll(t, body, "[attachment omitted: unsupported type]", "[image omitted]")
	wantNone(t, body, b64(mp4Bytes), b64(attBlobs["fake.png"]), string(mp4Bytes), "not an image at all")
}

func TestGateway_SerializesAudioAndImageAttachments_gemini(t *testing.T) {
	body := attachmentRequest(t, "gemini", `{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`, "gemini-test")
	wantAll(t, body, `"inlineData"`, `"mimeType":"image/png"`, b64(pngBytes), `"mimeType":"audio/ogg"`, b64(oggBytes),
		`"mimeType":"audio/wav"`, b64(wavBytes), `"mimeType":"application/pdf"`, b64(pdfBytes))
	failClosed(t, body)
}

func TestGateway_SerializesAudioAndImageAttachments_openai(t *testing.T) {
	body := attachmentRequest(t, "openai", `{"choices":[{"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`, "gpt-test")
	wantAll(t, body, `"type":"image_url"`, "data:image/png;base64,"+b64(pngBytes),
		`"type":"input_audio"`, `"format":"wav"`, b64(wavBytes), "[audio omitted]", "[pdf omitted]", `"text":"mira esto"`)
	wantNone(t, body, b64(oggBytes), b64(pdfBytes))
	failClosed(t, body)
}

func TestGateway_SerializesAudioAndImageAttachments_responses(t *testing.T) {
	body := attachmentRequest(t, "responses", `{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}]}`, "gpt-test")
	wantAll(t, body, `"type":"input_image"`, "data:image/png;base64,"+b64(pngBytes),
		`"type":"input_file"`, "data:application/pdf;base64,"+b64(pdfBytes), "[audio omitted]")
	wantNone(t, body, b64(oggBytes), b64(wavBytes))
	failClosed(t, body)
}

func TestGateway_SerializesAudioAndImageAttachments_anthropic(t *testing.T) {
	body := attachmentRequest(t, "anthropic", `{"content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn"}`, "claude-test")
	wantAll(t, body, `"type":"image"`, `"media_type":"image/png"`, b64(pngBytes), `"type":"document"`, b64(pdfBytes), "[audio omitted]")
	wantNone(t, body, b64(oggBytes), b64(wavBytes))
	failClosed(t, body)
}

func TestGateway_AttachmentsWithoutReaderBecomeNotes(t *testing.T) {
	var body string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		_, _ = w.Write([]byte(`{"candidates":[{"content":{"parts":[{"text":"ok"}]},"finishReason":"STOP"}]}`))
	}))
	defer srv.Close()
	p := gemini.New(srv.URL, "k", srv.Client())
	_, err := p.Generate(t.Context(), ext.ModelRequest{Models: []string{"gemini/gemini-test"}, Messages: []core.Message{{Role: core.RoleUser,
		Parts: []core.Part{{Attachment: &attachmts[0]}}}}})
	if err != nil {
		t.Fatal(err)
	}
	wantAll(t, body, "[image omitted]")
	wantNone(t, body, "inlineData", b64(pngBytes))
}
