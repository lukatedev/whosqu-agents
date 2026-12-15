package engine

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/gateway"
	"github.com/lukatedev/whosqu-agents/internal/media"
	"github.com/lukatedev/whosqu-agents/internal/ownermedia"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type speakingGateway struct {
	*extfake.Gateway
	calls atomic.Int32
	last  gateway.SpeechRequest
	err   error
}

func (g *speakingGateway) Speak(_ context.Context, req gateway.SpeechRequest) (gateway.Speech, error) {
	g.calls.Add(1)
	g.last = req
	if g.err != nil {
		return gateway.Speech{}, g.err
	}
	return gateway.Speech{Audio: []byte{1, 0, 2, 0}, MIME: "audio/L16;codec=pcm;rate=24000"}, nil
}

const voiceAgentYAML = `name: Voice Shop
timezone: UTC
plan: starter
voice_replies:
  enabled: %s
  model: gemini/tts-fixture
  voice: Kore
profiles:
  owner:
    kind: owner
    channels: [fake]
    models: [fake/test]
`

const voiceRuntimeYAML = `channels:
  - type: fake
    account: main
routes:
  - match: default
    profile: owner
owners:
  - platform: fake
    id: owner-1
`

// voiceTurn runs one inbound message through the pipeline and returns what
// reached PreOutbound.
func voiceTurn(t *testing.T, enabled string, gw *speakingGateway, attachments []core.Attachment) []core.OutboundMessage {
	t.Helper()
	home, tid := setupEngineFixture(t, strings.Replace(voiceAgentYAML, "%s", enabled, 1), voiceRuntimeYAML)
	gw.Gateway = &extfake.Gateway{GenerateFn: func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{Model: "fake/test",
			Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "Claro, con gusto te ayudo con eso.", Trust: core.TrustSystem}}}}, nil
	}}
	hook := &captureOutboundHook{}
	eng, err := New(t.Context(), Options{Home: home, Gateway: gw, Hooks: []ext.Hook{hook},
		ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}}, Tick: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	rt, rel, err := eng.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	msg := core.InboundMessage{PlatformID: "p-1", Channel: "fake", Account: "main", ChatID: "owner-1", SenderID: "owner-1",
		Text: "", Attachments: attachments, SentAt: time.Now().UTC()}
	if len(attachments) == 0 {
		msg.Text = "hola"
	}
	if err := rt.receive(t.Context(), msg); err != nil {
		t.Fatal(err)
	}
	items, err := rt.inbox.Claim(t.Context(), 1, time.Minute)
	if err != nil || len(items) != 1 {
		t.Fatalf("claim: %d %v", len(items), err)
	}
	if _, err := rt.handle(t.Context(), items[0]); err != nil {
		t.Fatal(err)
	}
	hook.mu.Lock()
	defer hook.mu.Unlock()
	return append([]core.OutboundMessage(nil), hook.seen...)
}

var voiceNoteIn = []core.Attachment{{Ref: "synthetic-ref", MIME: "audio/ogg; codecs=opus", Size: 100}}

func fakePrepareVoice(t *testing.T, fail error) {
	t.Helper()
	prev := prepareVoice
	prepareVoice = func(_ context.Context, path, workDir string) (ownermedia.Prepared, error) {
		if fail != nil {
			return ownermedia.Prepared{}, fail
		}
		wav, err := os.ReadFile(path)
		if err != nil || !strings.HasPrefix(string(wav), "RIFF") {
			t.Errorf("converter got no WAV: %v", err)
		}
		out := filepath.Join(workDir, "converted-fixture")
		if err := os.WriteFile(out, []byte("OggS\x00\x02synthetic OpusHead"), 0o644); err != nil {
			return ownermedia.Prepared{}, err
		}
		return ownermedia.Prepared{Path: out, MIME: "audio/ogg", Transcoded: true, Seconds: 1}, nil
	}
	t.Cleanup(func() { prepareVoice = prev })
}

func TestVoiceReplies_SendsSealedOggWhenEnabledAndInboundIsAudio(t *testing.T) {
	fakePrepareVoice(t, nil)
	gw := &speakingGateway{}
	seen := voiceTurn(t, "true", gw, voiceNoteIn)
	if gw.calls.Load() != 1 || gw.last.Model != "gemini/tts-fixture" || gw.last.Voice != "Kore" || gw.last.Text != "Claro, con gusto te ayudo con eso." ||
		gw.last.Identity.Turn == "" || gw.last.Identity.Tenant != "shop" {
		t.Fatalf("speech request: %d %+v", gw.calls.Load(), gw.last)
	}
	if len(seen) != 1 {
		t.Fatalf("outbound messages = %d", len(seen))
	}
	m := seen[0]
	if m.Text != "" || len(m.Attachments) != 1 || !strings.HasPrefix(m.IdempotencyKey, "reply:") {
		t.Fatalf("voice reply: %+v", m)
	}
	a := m.Attachments[0]
	if a.MIME != "audio/ogg" || a.HandleToken == "" || a.Seconds != 1 {
		t.Fatalf("voice attachment: %+v", a)
	}
	if st, err := os.Stat(a.Path); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("spooled voice note: %v", err)
	}
	// Erasure and retention remove files/in/<contact>, so the voice note lives there.
	if want := filepath.FromSlash(media.ContactDir(gw.last.Identity.Principal)); filepath.Base(filepath.Dir(a.Path)) != filepath.Base(want) ||
		!strings.Contains(a.Path, filepath.Join("files", "in")) {
		t.Fatalf("voice note outside the contact directory: %s", a.Path)
	}
	if leftovers, _ := filepath.Glob(filepath.Join(filepath.Dir(a.Path), "voice-*.wav")); len(leftovers) != 0 {
		t.Fatalf("staged WAV left behind: %v", leftovers)
	}
}

func TestVoiceReplies_FallsBackToTextOnAnyFailure(t *testing.T) {
	cases := map[string]struct {
		enabled  string
		in       []core.Attachment
		speakErr error
		prepErr  error
		speaks   int32
	}{
		"speech refused (no price)": {"true", voiceNoteIn, gateway.ErrPrice, nil, 1},
		"converter unavailable":     {"true", voiceNoteIn, nil, errors.New("sandbox unavailable"), 1},
		"inbound was text":          {"true", nil, nil, nil, 0},
		"disabled":                  {"false", voiceNoteIn, nil, nil, 0},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			fakePrepareVoice(t, c.prepErr)
			gw := &speakingGateway{err: c.speakErr}
			seen := voiceTurn(t, c.enabled, gw, c.in)
			if gw.calls.Load() != c.speaks {
				t.Fatalf("speak calls = %d, want %d", gw.calls.Load(), c.speaks)
			}
			if len(seen) != 1 || seen[0].Text != "Claro, con gusto te ayudo con eso." || len(seen[0].Attachments) != 0 ||
				!strings.HasPrefix(seen[0].IdempotencyKey, "reply:") {
				t.Fatalf("text reply: %+v", seen)
			}
		})
	}
}

func TestVoiceReplies_PolicyAllowsTheSpeechModelOnlyWhenEnabled(t *testing.T) {
	for _, enabled := range []string{"true", "false"} {
		home, tid := setupEngineFixture(t, strings.Replace(voiceAgentYAML, "%s", enabled, 1), voiceRuntimeYAML)
		eng, err := New(t.Context(), Options{Home: home, Gateway: &extfake.Gateway{},
			ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}}, Tick: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		rt, rel, err := eng.acquireRuntime(t.Context(), tid)
		if err != nil {
			t.Fatal(err)
		}
		id := rt.systemIdentity()
		v, err := rt.policy.Check(t.Context(), ext.Event{Stage: ext.StagePreModel, Identity: id,
			ModelReq: &ext.ModelRequest{Identity: id, Purpose: "speech", Models: []string{"gemini/tts-fixture"}}})
		allowed := err == nil && v.Decision == core.Allow
		if allowed != (enabled == "true") {
			t.Fatalf("enabled=%s: speech model allowed=%v (%+v %v)", enabled, allowed, v, err)
		}
		rel()
		eng.Close()
	}
}

func TestVoiceReplies_ReloadAppliesLanguageAndVoiceRepliesWithoutRestart(t *testing.T) {
	home, tid := setupEngineFixture(t, "language: es-CO\n"+strings.Replace(voiceAgentYAML, "%s", "false", 1), voiceRuntimeYAML)
	eng, err := New(t.Context(), Options{Home: home, Gateway: &extfake.Gateway{},
		ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}}, Tick: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { eng.Close() })
	check := func(lang string, voice bool) {
		t.Helper()
		rt, rel, err := eng.acquireRuntime(t.Context(), tid)
		if err != nil {
			t.Fatal(err)
		}
		defer rel()
		id := rt.systemIdentity()
		v, err := rt.policy.Check(t.Context(), ext.Event{Stage: ext.StagePreModel, Identity: id,
			ModelReq: &ext.ModelRequest{Identity: id, Purpose: "speech", Models: []string{"gemini/tts-fixture"}}})
		allowed := err == nil && v.Decision == core.Allow
		if rt.tCfg.Language != lang || rt.tCfg.VoiceReplies.Enabled != voice || allowed != voice {
			t.Fatalf("language=%q voice=%v speech allowed=%v, want %q %v", rt.tCfg.Language, rt.tCfg.VoiceReplies.Enabled, allowed, lang, voice)
		}
	}
	check("es-CO", false)
	dir, _ := home.TenantDir(tid)
	updated := "language: en\n" + strings.Replace(voiceAgentYAML, "%s", "true", 1)
	if err := os.WriteFile(filepath.Join(dir, "agent.yaml"), []byte(updated), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := eng.Reload(t.Context(), tid); err != nil {
		t.Fatal(err)
	}
	check("en", true)
}

func TestVoiceReplies_SimulatorPolicyMirrorsRuntimeSpeechModel(t *testing.T) {
	for _, enabled := range []string{"true", "false"} {
		home, tid := setupEngineFixture(t, strings.Replace(voiceAgentYAML, "%s", enabled, 1), voiceRuntimeYAML)
		eng, err := New(t.Context(), Options{Home: home, Gateway: &extfake.Gateway{},
			ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}}, Tick: 20 * time.Millisecond})
		if err != nil {
			t.Fatal(err)
		}
		rt, rel, err := eng.acquireRuntime(t.Context(), tid)
		if err != nil {
			t.Fatal(err)
		}
		db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "sim.db"), migrations.KindAgent)
		if err != nil {
			t.Fatal(err)
		}
		sb, err := rt.newSandbox(t.Context(), db, false)
		if err != nil {
			t.Fatal(err)
		}
		id := rt.systemIdentity()
		v := sb.hooks.Run(t.Context(), ext.Event{Stage: ext.StagePreModel, Identity: id,
			ModelReq: &ext.ModelRequest{Identity: id, Purpose: "speech", Models: []string{"gemini/tts-fixture"}}})
		if allowed := v.Decision == core.Allow; allowed != (enabled == "true") {
			t.Fatalf("enabled=%s: simulator speech model allowed=%v (%+v)", enabled, allowed, v)
		}
		_ = db.Close()
		rel()
		eng.Close()
	}
}
