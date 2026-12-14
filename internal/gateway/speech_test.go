package gateway

import (
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/budget"
	"github.com/lukatedev/whosqu-agents/internal/plan"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type speechFixture struct {
	s     *Service
	store fixtureStore
	id    core.Identity
	calls *atomic.Int32
}

func newSpeechFixture(t *testing.T, prices map[string]Price, hooks ...ext.Hook) speechFixture {
	t.Helper()
	var calls atomic.Int32
	pcm := base64.StdEncoding.EncodeToString([]byte{1, 0, 2, 0})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/v1beta/models/tts-fixture:generateContent" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"candidates":[{"content":{"parts":[{"inlineData":{"mimeType":"audio/L16;codec=pcm;rate=24000","data":"`+
			pcm+`"}}]}}],"usageMetadata":{"promptTokenCount":10,"candidatesTokenCount":100}}`)
	}))
	t.Cleanup(server.Close)
	store := makeStore(t, "sample")
	tenant := fixtureTenant(t, store, "sample", budget.Config{HostDailyMicroUSD: 1_000_000_000},
		ext.PlanSpec{Name: "fixture", DailyAIRequests: 100, DailyCostMicroUSD: 1_000_000_000}, plan.Config{})
	profile, id := identity(t, "sample", "customer", core.ProfilePublic, core.TrustCustomer)
	profile.Models = []string{"gemini/chat-fixture"}
	tenant.Profiles = []core.Profile{profile}
	tenant.Providers = map[string]ProviderSpec{"gemini": {Kind: "gemini", SecretRef: "g", BaseURL: server.URL + "/v1beta"}}
	resolver := extfake.NewTenantSecretResolver()
	resolver.SetTenantSecret("sample", "g", "synthetic-key")
	s, err := New(Config{Tenants: map[core.TenantID]TenantConfig{"sample": tenant}, Secrets: resolver, Prices: prices,
		Hooks: hooks, AllowLoopbackEndpoints: true})
	if err != nil {
		t.Fatal(err)
	}
	return speechFixture{s: s, store: store, id: id, calls: &calls}
}

func (f speechFixture) count(t *testing.T, q string) int {
	t.Helper()
	var n int
	if err := f.store.tenants["sample"].QueryRow(q).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestVoiceReplies_SpeakRefusedWithoutPriceAndNeverCallsProvider(t *testing.T) {
	for _, ref := range []string{"gemini/tts-fixture", "gemini/flash-tts", "gemini/pro-tts"} {
		if _, ok := DefaultPrices()[ref]; ok {
			t.Fatalf("baseline catalog must not price speech model %s", ref)
		}
	}
	for ref := range DefaultPrices() {
		if strings.Contains(ref, "tts") {
			t.Fatalf("baseline catalog prices a speech model: %s", ref)
		}
	}
	f := newSpeechFixture(t, map[string]Price{"gemini/chat-fixture": cheapSpeech})
	_, err := f.s.Speak(t.Context(), SpeechRequest{Identity: f.id, Model: "gemini/tts-fixture", Voice: "Kore", Text: "hola"})
	if !errors.Is(err, ErrPrice) {
		t.Fatalf("unpriced speech model not refused: %v", err)
	}
	if f.calls.Load() != 0 || f.count(t, "SELECT count(*) FROM budget_reservations") != 0 ||
		f.count(t, "SELECT coalesce(sum(count),0) FROM plan_counters") != 0 {
		t.Fatal("unpriced speech reached the provider, budget or plan")
	}
	priced := newSpeechFixture(t, map[string]Price{"gemini/tts-fixture": cheapSpeech})
	for _, text := range []string{"", "   ", strings.Repeat("a", MaxSpeechText+1)} {
		if _, err := priced.s.Speak(t.Context(), SpeechRequest{Identity: priced.id, Model: "gemini/tts-fixture", Voice: "Kore", Text: text}); !errors.Is(err, ErrSpeechText) {
			t.Fatalf("text of %d bytes not refused: %v", len(text), err)
		}
	}
	if _, err := priced.s.Speak(t.Context(), SpeechRequest{Model: "gemini/tts-fixture", Voice: "Kore", Text: "hola"}); err == nil {
		t.Fatal("speech without identity accepted")
	}
	if priced.calls.Load() != 0 {
		t.Fatal("refused speech reached the provider")
	}
}

var cheapSpeech = Price{Date: "2026-11-27", Input: 1_000_000, Output: 1_000_000}

func TestVoiceReplies_SpeakReservesAndSettlesBudget(t *testing.T) {
	f := newSpeechFixture(t, map[string]Price{"gemini/tts-fixture": cheapSpeech})
	speech, err := f.s.Speak(t.Context(), SpeechRequest{Identity: f.id, Model: "gemini/tts-fixture", Voice: "Kore", Text: "hola"})
	if err != nil || string(speech.Audio) != "\x01\x00\x02\x00" || speech.MIME != "audio/L16;codec=pcm;rate=24000" {
		t.Fatalf("speech: %+v %v", speech, err)
	}
	if f.calls.Load() != 1 {
		t.Fatalf("provider calls = %d", f.calls.Load())
	}
	// 10 input + 100 output tokens at 1 USD per million each = 110 micro-USD.
	if n := f.count(t, "SELECT count(*) FROM budget_reservations WHERE state = 'settled' AND purpose = 'speech' AND model = 'gemini/tts-fixture'"); n != 1 {
		t.Fatalf("settled speech reservations = %d", n)
	}
	if n := f.count(t, "SELECT count(*) FROM usage WHERE purpose = 'speech' AND input_tokens = 10 AND output_tokens = 100 AND cost_micro_usd = 110"); n != 1 {
		t.Fatalf("speech usage rows = %d", n)
	}
	if n := f.count(t, "SELECT coalesce(sum(count),0) FROM plan_counters WHERE kind = 'ai_requests'"); n != 1 {
		t.Fatalf("plan AI requests = %d", n)
	}

	deny := newSpeechFixture(t, map[string]Price{"gemini/tts-fixture": cheapSpeech}, extfake.NewHook("deny", ext.StagePreModel))
	if _, err := deny.s.Speak(t.Context(), SpeechRequest{Identity: deny.id, Model: "gemini/tts-fixture", Voice: "Kore", Text: "hola"}); !errors.Is(err, core.ErrPermissionDenied) || deny.calls.Load() != 0 {
		t.Fatalf("pre-model hook denial ignored: %v", err)
	}
}
