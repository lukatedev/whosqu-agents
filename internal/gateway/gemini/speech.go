package gemini

import (
	"context"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// MaxSpeechBytes caps decoded speech audio: about five minutes of 24 kHz PCM.
const MaxSpeechBytes = 15 << 20

// Speak reads text aloud with a prebuilt voice through generateContent with
// the AUDIO response modality. It returns the audio with its MIME type (raw
// PCM such as audio/L16;codec=pcm;rate=24000, or audio/wav) and the usage,
// which is returned with an error too so the gateway can settle it.
func (p *Provider) Speak(ctx context.Context, model, voice, text string) ([]byte, string, core.Usage, error) {
	path, err := endpoint(model, "generateContent")
	if err != nil {
		return nil, "", core.Usage{}, err
	}
	body := map[string]any{
		"contents": []content{{Parts: []part{{Text: text}}}},
		"generationConfig": map[string]any{
			"responseModalities": []string{"AUDIO"},
			"speechConfig": map[string]any{"voiceConfig": map[string]any{
				"prebuiltVoiceConfig": map[string]any{"voiceName": voice}}},
		},
	}
	var wire generation
	if err := p.client.Post(ctx, path, body, &wire); err != nil {
		return nil, "", core.Usage{}, err
	}
	u := wire.UsageMetadata
	usage := httpx.Usage(u.PromptTokenCount, u.CachedContentTokenCount, u.CandidatesTokenCount, u.ThoughtsTokenCount)
	fail := func(msg string) ([]byte, string, core.Usage, error) {
		return nil, "", usage, &ext.ProviderError{Provider: p.Name(), Err: errors.New(msg)}
	}
	if len(wire.Candidates) == 0 {
		return fail("Gemini returned no candidate")
	}
	for _, w := range wire.Candidates[0].Content.Parts {
		d := w.InlineData
		if d == nil || !strings.HasPrefix(strings.ToLower(d.MIMEType), "audio/") {
			continue
		}
		if base64.StdEncoding.DecodedLen(len(d.Data)) > MaxSpeechBytes {
			return fail("Gemini speech exceeds the size limit")
		}
		audio, err := base64.StdEncoding.DecodeString(d.Data)
		if err != nil || len(audio) == 0 {
			return fail("Gemini returned invalid speech audio")
		}
		return audio, d.MIMEType, usage, nil
	}
	return fail("Gemini returned no audio")
}
