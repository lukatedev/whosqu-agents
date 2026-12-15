package config

import (
	"errors"
	"regexp"
	"strings"
)

var voiceName = regexp.MustCompile(`^[A-Za-z][A-Za-z-]{1,31}$`)

// Google TTS is the default speech backend (owner decision 2026-12-14); the
// model has a dated entry in gateway.DefaultPrices.
const (
	DefaultSpeechModel = "gemini/gemini-3.8-flash-tts"
	DefaultSpeechVoice = "Kore"
)

type voiceRepliesFile struct {
	Enabled *bool  `yaml:"enabled"`
	Model   string `yaml:"model"`
	Voice   string `yaml:"voice"`
}

// VoiceReplies makes the agent answer a voice note with a voice note. It is
// on by default with Google TTS; `enabled: false` opts out. Only Gemini speech
// models are supported, and the model needs a price entry or the gateway
// refuses every call.
type VoiceReplies struct {
	Enabled bool
	Model   string
	Voice   string
}

func buildVoiceReplies(f *voiceRepliesFile) (VoiceReplies, error) {
	vr := VoiceReplies{Enabled: true, Model: DefaultSpeechModel, Voice: DefaultSpeechVoice}
	if f == nil {
		return vr, nil
	}
	if f.Enabled != nil {
		vr.Enabled = *f.Enabled
	}
	if f.Model != "" {
		vr.Model = f.Model
	}
	if f.Voice != "" {
		vr.Voice = f.Voice
	}
	if !modelRef.MatchString(vr.Model) || !strings.HasPrefix(vr.Model, "gemini/") {
		return VoiceReplies{}, errors.New("model must be a gemini/<model> reference")
	}
	if !voiceName.MatchString(vr.Voice) {
		return VoiceReplies{}, errors.New("voice must be a prebuilt voice name such as Kore")
	}
	return vr, nil
}
