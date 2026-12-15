package gemini

import (
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestVoiceReplies_GeminiSpeechInteractionsRequestShape(t *testing.T) {
	wav := append([]byte("RIFF\x00\x00\x00\x00WAVE"), make([]byte, 32)...)
	reply := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" || r.URL.RawQuery != "" ||
			r.Header.Get("X-Goog-Api-Key") != "synthetic-key" {
			t.Errorf("wrong endpoint or key: %s %s?%s", r.Method, r.URL.Path, r.URL.RawQuery)
		}
		var body struct {
			Model string
			Input []struct {
				Type    string
				Content []struct{ Type, Text string }
			}
			ResponseFormat   struct{ Type string } `json:"response_format"`
			GenerationConfig struct {
				SpeechConfig []struct{ Voice string } `json:"speech_config"`
			} `json:"generation_config"`
			Store *bool
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		in, sc := body.Input, body.GenerationConfig.SpeechConfig
		if body.Model != "tts-fixture" || len(in) != 1 || in[0].Type != "user_input" || len(in[0].Content) != 1 ||
			in[0].Content[0].Type != "text" || in[0].Content[0].Text != "hola" || body.ResponseFormat.Type != "audio" ||
			len(sc) != 1 || sc[0].Voice != "Kore" || body.Store == nil || *body.Store || strings.Contains(string(raw), "tools") {
			t.Errorf("wrong speech request: %s", raw)
		}
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	p := New(server.URL+"/v1beta", "synthetic-key", server.Client())

	reply = `{"status":"completed","steps":[{"type":"user_input","content":[{"type":"audio","data":"AAAA"}]},
		{"type":"model_output","content":[{"type":"audio","mime_type":"audio/wav","data":"` + base64.StdEncoding.EncodeToString(wav) + `"}]}],
		"usage":{"total_input_tokens":5,"total_cached_tokens":0,"total_output_tokens":40,"total_tokens":45}}`
	audio, mime, usage, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola")
	if err != nil || string(audio) != string(wav) || mime != "audio/wav" || usage.InputTokens != 5 || usage.OutputTokens != 40 {
		t.Fatalf("speech: %v %q %+v %v", audio, mime, usage, err)
	}

	reply = `{"steps":[{"type":"model_output","content":[{"type":"text","text":"no audio"}]}],"usage":{"total_input_tokens":5,"total_output_tokens":3}}`
	if _, _, usage, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola"); err == nil || usage.OutputTokens != 3 {
		t.Fatalf("text-only answer accepted or usage lost: %+v %v", usage, err)
	}
	big := base64.StdEncoding.EncodeToString(make([]byte, MaxSpeechBytes+3))
	reply = `{"steps":[{"type":"model_output","content":[{"type":"audio","data":"` + big + `"}]}],"usage":{"total_output_tokens":9}}`
	if _, _, usage, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola"); err == nil || usage.OutputTokens != 9 {
		t.Fatalf("oversized audio accepted or usage lost: %+v %v", usage, err)
	}
	if _, _, _, err := p.Speak(t.Context(), "../x", "Kore", "hola"); err == nil {
		t.Fatal("invalid model accepted")
	}
}

func TestVoiceReplies_GeminiSpeechKeyNeverInURLOrError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.String(), "synthetic-key") {
			t.Errorf("key in URL: %s", r.URL)
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, `{"error":{"message":"bad key synthetic-key"}}`)
	}))
	defer server.Close()
	p := New(server.URL+"/v1beta", "synthetic-key", server.Client())
	if _, _, _, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola"); err == nil || strings.Contains(err.Error(), "synthetic-key") {
		t.Fatalf("error leaks key or is nil: %v", err)
	}
}
