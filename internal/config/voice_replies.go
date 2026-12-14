package config

import (
	"errors"
	"regexp"
	"strings"
)

var voiceName = regexp.MustCompile(`^[A-Za-z][A-Za-z-]{1,31}$`)

type voiceRepliesFile struct {
	Enabled bool   `yaml:"enabled"`
	Model   string `yaml:"model"`
	Voice   string `yaml:"voice"`
}

// VoiceReplies makes the agent answer a voice note with a voice note. The zero
// value is disabled. Only Gemini speech models are supported, and the model
// needs a price entry or the gateway refuses every call.
type VoiceReplies struct {
	Enabled bool
	Model   string
	Voice   string
}

func buildVoiceReplies(f *voiceRepliesFile) (VoiceReplies, error) {
	if f == nil {
		return VoiceReplies{}, nil
	}
	if f.Enabled || f.Model != "" {
		if !modelRef.MatchString(f.Model) || !strings.HasPrefix(f.Model, "gemini/") {
			return VoiceReplies{}, errors.New("model must be a gemini/<model> reference")
		}
	}
	if (f.Enabled || f.Voice != "") && !voiceName.MatchString(f.Voice) {
		return VoiceReplies{}, errors.New("voice must be a prebuilt voice name such as Kore")
	}
	return VoiceReplies{Enabled: f.Enabled, Model: f.Model, Voice: f.Voice}, nil
}
