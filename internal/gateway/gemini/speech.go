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

type speechContent struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	Data     string `json:"data,omitempty"`
	MIMEType string `json:"mime_type,omitempty"`
}

type interaction struct {
	Steps []struct {
		Type    string          `json:"type"`
		Content []speechContent `json:"content"`
	} `json:"steps"`
	Usage struct {
		Input   int `json:"total_input_tokens"`
		Cached  int `json:"total_cached_tokens"`
		Output  int `json:"total_output_tokens"`
		Thought int `json:"total_thought_tokens"`
	} `json:"usage"`
}

// Speak reads text aloud with a prebuilt voice through the Interactions API,
// as documented on 2026-12-14:
//   - https://aistudio.google.com/docs/speech-generation (request shape;
//     speech_config is a v1beta generation_config field, an array for one
//     speaker; unary answers are audio/wav, 24 kHz mono 16-bit)
//   - https://aistudio.google.com/api-reference/interactions-api (steps,
//     AudioContent data/mime_type, usage total_*_tokens)
//
// store is false so Google keeps no retrievable copy of the customer's text.
// It returns the last model_output audio with its MIME type and the usage,
// which is returned with an error too so the gateway can settle it.
func (p *Provider) Speak(ctx context.Context, model, voice, text string) ([]byte, string, core.Usage, error) {
	model = strings.TrimPrefix(model, "models/")
	if !modelPattern.MatchString(model) {
		return nil, "", core.Usage{}, &ext.ProviderError{Provider: p.Name(), NeverSent: true, Err: errors.New("invalid Gemini model")}
	}
	body := map[string]any{
		"model":             model,
		"input":             []map[string]any{{"type": "user_input", "content": []speechContent{{Type: "text", Text: text}}}},
		"response_format":   map[string]string{"type": "audio"},
		"generation_config": map[string]any{"speech_config": []map[string]string{{"voice": voice}}},
		"store":             false,
	}
	var wire interaction
	if err := p.client.Post(ctx, "/interactions", body, &wire); err != nil {
		return nil, "", core.Usage{}, err
	}
	u := wire.Usage
	usage := httpx.Usage(u.Input, u.Cached, u.Output, u.Thought)
	fail := func(msg string) ([]byte, string, core.Usage, error) {
		return nil, "", usage, &ext.ProviderError{Provider: p.Name(), Err: errors.New(msg)}
	}
	var last *speechContent
	for i := range wire.Steps {
		if wire.Steps[i].Type != "model_output" {
			continue
		}
		for j := range wire.Steps[i].Content {
			if c := &wire.Steps[i].Content[j]; c.Type == "audio" {
				last = c
			}
		}
	}
	if last == nil {
		return fail("Gemini returned no audio")
	}
	if base64.StdEncoding.DecodedLen(len(last.Data)) > MaxSpeechBytes {
		return fail("Gemini speech exceeds the size limit")
	}
	audio, err := base64.StdEncoding.DecodeString(last.Data)
	if err != nil || len(audio) == 0 {
		return fail("Gemini returned invalid speech audio")
	}
	mime := last.MIMEType
	if mime == "" {
		mime = "audio/wav" // the documented unary default
	}
	if !strings.HasPrefix(strings.ToLower(mime), "audio/") {
		return fail("Gemini returned no audio")
	}
	return audio, mime, usage, nil
}
