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

func TestVoiceReplies_GeminiSpeechRequestShape(t *testing.T) {
	pcm := []byte{1, 0, 2, 0}
	reply := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/models/tts-fixture:generateContent" || r.Header.Get("X-Goog-Api-Key") != "synthetic-key" {
			t.Errorf("wrong endpoint or key: %s", r.URL.Path)
		}
		var body struct {
			Contents []struct {
				Parts []struct{ Text string }
			}
			GenerationConfig struct {
				ResponseModalities []string
				SpeechConfig       struct {
					VoiceConfig struct {
						PrebuiltVoiceConfig struct{ VoiceName string }
					}
				}
			}
		}
		raw, _ := io.ReadAll(r.Body)
		if err := json.Unmarshal(raw, &body); err != nil {
			t.Error(err)
		}
		g := body.GenerationConfig
		if len(body.Contents) != 1 || len(body.Contents[0].Parts) != 1 || body.Contents[0].Parts[0].Text != "hola" ||
			len(g.ResponseModalities) != 1 || g.ResponseModalities[0] != "AUDIO" ||
			g.SpeechConfig.VoiceConfig.PrebuiltVoiceConfig.VoiceName != "Kore" || strings.Contains(string(raw), "tools") {
			t.Errorf("wrong speech request: %s", raw)
		}
		_, _ = io.WriteString(w, reply)
	}))
	defer server.Close()
	p := New(server.URL+"/v1beta", "synthetic-key", server.Client())

	reply = `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"` +
		base64.StdEncoding.EncodeToString(pcm) + `"}}]},"finishReason":"STOP"}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":40}}`
	audio, mime, usage, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola")
	if err != nil || string(audio) != string(pcm) || mime != "audio/L16;codec=pcm;rate=24000" ||
		usage.InputTokens != 5 || usage.OutputTokens != 40 {
		t.Fatalf("speech: %v %q %+v %v", audio, mime, usage, err)
	}

	reply = `{"candidates":[{"content":{"parts":[{"text":"no audio"}]}}],"usageMetadata":{"promptTokenCount":5,"candidatesTokenCount":3}}`
	if _, _, usage, err := p.Speak(t.Context(), "tts-fixture", "Kore", "hola"); err == nil || usage.OutputTokens != 3 {
		t.Fatalf("text-only answer accepted or usage lost: %+v %v", usage, err)
	}
	if _, _, _, err := p.Speak(t.Context(), "../x", "Kore", "hola"); err == nil {
		t.Fatal("invalid model accepted")
	}
}
