package config

import (
	"testing"
	"time"
)

func TestFollowUp_DisabledByDefault(t *testing.T) {
	a, err := ParseAgent("shop", []byte("name: Shop\nprofiles:\n  public:\n    kind: public\n"))
	if err != nil {
		t.Fatal(err)
	}
	if a.FollowUp.Enabled {
		t.Fatal("follow-up must be disabled by default")
	}
	if err := a.FollowUp.Validate(); err != nil {
		t.Fatalf("default follow-up should validate cleanly: %v", err)
	}
	if got := a.FollowUp.EffectiveText(); got != DefaultFollowUpText {
		t.Fatalf("default text = %q, want %q", got, DefaultFollowUpText)
	}
}

func TestFollowUp_ValidEnabledDefaultsAndOverrides(t *testing.T) {
	a, err := ParseAgent("shop", []byte(`
name: Shop
followup:
  enabled: true
profiles:
  public:
    kind: public
`))
	if err != nil {
		t.Fatal(err)
	}
	if !a.FollowUp.Enabled {
		t.Fatal("expected follow-up enabled")
	}
	if a.FollowUp.After != 20*time.Hour {
		t.Fatalf("default after = %v, want 20h", a.FollowUp.After)
	}
	if a.FollowUp.MaxPerConversation != 1 {
		t.Fatalf("default max_per_conversation = %d, want 1", a.FollowUp.MaxPerConversation)
	}
	if a.FollowUp.EffectiveText() != "¿Le podemos ayudar con algo más? Quedamos atentos." {
		t.Fatalf("unexpected default text %q", a.FollowUp.EffectiveText())
	}

	b, err := ParseAgent("shop", []byte(`
name: Shop
followup:
  enabled: true
  after: 4h
  max_per_conversation: 3
  text: "¿Sigue interesado en el pedido?"
  template: seguimiento_cliente
  template_language: es_CO
profiles:
  public:
    kind: public
`))
	if err != nil {
		t.Fatal(err)
	}
	if b.FollowUp.After != 4*time.Hour || b.FollowUp.MaxPerConversation != 3 ||
		b.FollowUp.Text != "¿Sigue interesado en el pedido?" ||
		b.FollowUp.Template != "seguimiento_cliente" || b.FollowUp.TemplateLanguage != "es_CO" {
		t.Fatalf("unexpected parsed config: %+v", b.FollowUp)
	}
}

func TestFollowUp_InvalidConfigFailsClosed(t *testing.T) {
	cases := []struct {
		name string
		yaml string
	}{
		{"after_too_short", "after: 30m"},
		{"after_too_long", "after: 24h"},
		{"after_negative", "after: -2h"},
		{"after_bad_format", "after: soon"},
		{"max_zero", "max_per_conversation: 0"},
		{"max_negative", "max_per_conversation: -1"},
		{"max_too_high", "max_per_conversation: 4"},
		{"template_invalid_chars", "template: Bad-Template!"},
		{"template_lang_invalid", "template: valid_tpl\n  template_language: spanish"},
		{"text_whitespace_only", "text: '   '"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw := "name: Shop\nfollowup:\n  enabled: true\n  " + tc.yaml + "\nprofiles:\n  public:\n    kind: public\n"
			a, err := ParseAgent("shop", []byte(raw))
			if err == nil {
				t.Fatalf("expected error for %s, got %+v", tc.name, a.FollowUp)
			}
			if a.FollowUp.Enabled {
				t.Fatalf("invalid config must fail closed with Enabled=false")
			}
		})
	}
}
