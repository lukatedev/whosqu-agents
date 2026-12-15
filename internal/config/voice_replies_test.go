package config

import "testing"

func TestVoiceReplies_ConfigOnByDefaultWithGoogleTTSAndValidated(t *testing.T) {
	def := VoiceReplies{Enabled: true, Model: DefaultSpeechModel, Voice: DefaultSpeechVoice}
	if def.Model != "gemini/gemini-3.8-flash-tts" || def.Voice != "Kore" {
		t.Fatalf("default speech backend: %+v", def)
	}
	a, err := ParseAgent("shop", []byte(bareAgent))
	if err != nil || a.VoiceReplies != def {
		t.Fatalf("default: %+v %v", a.VoiceReplies, err)
	}
	a, err = ParseAgent("shop", []byte("voice_replies:\n  enabled: false\n"+bareAgent))
	if err != nil || a.VoiceReplies.Enabled {
		t.Fatalf("opt-out: %+v %v", a.VoiceReplies, err)
	}
	a, err = ParseAgent("shop", []byte("voice_replies:\n  voice: Puck\n"+bareAgent))
	if err != nil || a.VoiceReplies != (VoiceReplies{Enabled: true, Model: DefaultSpeechModel, Voice: "Puck"}) {
		t.Fatalf("voice override: %+v %v", a.VoiceReplies, err)
	}
	a, err = ParseAgent("shop", []byte("voice_replies:\n  enabled: true\n  model: gemini/tts-fixture\n  voice: Kore\n"+bareAgent))
	if err != nil || a.VoiceReplies != (VoiceReplies{Enabled: true, Model: "gemini/tts-fixture", Voice: "Kore"}) {
		t.Fatalf("enabled: %+v %v", a.VoiceReplies, err)
	}
	for name, block := range map[string]string{
		"other provider":   "  enabled: true\n  model: openai/tts-fixture\n  voice: Kore\n",
		"bad model":        "  enabled: true\n  model: gemini/../x y\n  voice: Kore\n",
		"bad model off":    "  enabled: false\n  model: openai/x\n",
		"bad voice":        "  enabled: true\n  model: gemini/tts-fixture\n  voice: \"Kore; rm\"\n",
		"bad voice off":    "  enabled: false\n  voice: \"1x\"\n",
		"unknown key":      "  enabled: true\n  model: gemini/tts-fixture\n  voice: Kore\n  speed: 2\n",
		"non-boolean flag": "  enabled: maybe\n",
	} {
		if _, err := ParseAgent("shop", []byte("voice_replies:\n"+block+bareAgent)); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
}

func TestVoiceReplies_ConfigReachesTenantSnapshot(t *testing.T) {
	a, err := ParseAgent("shop", []byte("voice_replies:\n  enabled: true\n  model: gemini/tts-fixture\n  voice: Kore\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if tc := tenantConfigOf(a); tc.VoiceReplies != a.VoiceReplies {
		t.Fatalf("snapshot lost voice_replies: %+v", tc.VoiceReplies)
	}
}
