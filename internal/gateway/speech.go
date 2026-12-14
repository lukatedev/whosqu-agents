package gateway

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// MaxSpeechText caps the bytes read aloud; a longer reply goes as text.
const MaxSpeechText = 1500

// speechOutputTokens bounds the reservation. Gemini bills about 25 audio
// tokens per second, far more seconds than MaxSpeechText takes to read.
const speechOutputTokens = 16384

// ErrSpeechText reports text that is empty or longer than MaxSpeechText.
var ErrSpeechText = errors.New("speech text is empty or too long")

// SpeechRequest asks a speech model (provider/model) to read Text aloud with
// a prebuilt Voice for Identity.
type SpeechRequest struct {
	Identity core.Identity
	Model    string
	Voice    string
	Text     string
	Timeout  time.Duration
}

// Speech is synthesized audio with the MIME type the provider reported.
type Speech struct {
	Audio []byte
	MIME  string
}

// speaker is implemented by providers that synthesize speech (Gemini only).
type speaker interface {
	Speak(ctx context.Context, model, voice, text string) ([]byte, string, core.Usage, error)
}

// Speak synthesizes speech with the same guards as Generate: identity,
// price (a model without a price is refused before any provider call), model
// hooks, the plan AI quota and a reserve-then-settle budget charge.
func (s *Service) Speak(ctx context.Context, req SpeechRequest) (Speech, error) {
	id := req.Identity
	profile, err := s.profile(id)
	if err != nil {
		return Speech{}, err
	}
	if strings.TrimSpace(req.Text) == "" || len(req.Text) > MaxSpeechText {
		return Speech{}, ErrSpeechText
	}
	name, model, ok := splitModel(req.Model)
	if !ok {
		return Speech{}, core.ErrPermissionDenied
	}
	price, ok := s.prices[req.Model]
	if !ok || price.Input <= 0 || price.Output <= 0 {
		return Speech{}, fmt.Errorf("%w: %s", ErrPrice, req.Model)
	}
	modelReq := ext.ModelRequest{Identity: id, Purpose: "speech", Models: []string{req.Model}, MaxOutputTokens: speechOutputTokens,
		Timeout: req.Timeout, Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: req.Text}}}}}
	event := ext.Event{Stage: ext.StagePreModel, Identity: id, Profile: profile, ModelReq: &modelReq}
	taint, err := s.checkHooks(ctx, event)
	if err != nil {
		return Speech{}, err
	}
	provider, err := s.provider(ctx, id, name)
	if err != nil {
		return Speech{}, err
	}
	backend, ok := provider.(speaker)
	if !ok {
		return Speech{}, errors.New("provider does not support speech")
	}
	release, err := s.acquire(ctx, id, req.Timeout)
	if err != nil {
		return Speech{}, err
	}
	defer release()
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	// Bytes bound the input tokens; the fixed part covers the voice config.
	estimate := core.Usage{InputTokens: len(req.Text) + 64, OutputTokens: speechOutputTokens}
	t := s.tenants[id.Tenant]
	r, err := reserve(ctx, t, profile, id, req.Model, "speech", price, estimate, 0, req.Timeout)
	if err != nil {
		return Speech{}, err
	}
	if err := t.Plan.ConsumeAI(ctx, id); err != nil {
		_, ferr := finish(ctx, r, core.Usage{}, price, 0, &ext.ProviderError{NeverSent: true})
		return Speech{}, errors.Join(err, ferr)
	}
	audio, mime, usage, callErr := backend.Speak(ctx, model, req.Voice, req.Text)
	released, err := s.account(ctx, id, r, usage, price, 0, callErr)
	if released {
		s.refund(ctx, t, id)
	}
	if err != nil {
		return Speech{}, err
	}
	if callErr != nil {
		return Speech{}, callErr
	}
	event.Stage, event.Tainted = ext.StagePostModel, taint
	event.ModelRes = &ext.ModelResponse{Model: req.Model, Usage: usage}
	if _, err := s.checkHooks(ctx, event); err != nil {
		return Speech{}, err
	}
	return Speech{Audio: audio, MIME: mime}, nil
}
