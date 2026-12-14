package config

import (
	"strings"
	"testing"
)

const bareAgent = "name: Shop\nprofiles:\n  public:\n    kind: public\n"

func TestBriefing_DisabledByDefaultAndTimeValidated(t *testing.T) {
	a, err := ParseAgent("shop", []byte(bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if a.Briefing.Enabled || a.Reviews.Enabled {
		t.Fatal("briefing and reviews must be off by default")
	}
	a, err = ParseAgent("shop", []byte("briefing:\n  enabled: true\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	h, m, err := a.Briefing.Clock()
	if err != nil || !a.Briefing.Enabled || h != 8 || m != 0 {
		t.Fatalf("default briefing: %+v %d:%d %v", a.Briefing, h, m, err)
	}
	a, err = ParseAgent("shop", []byte("briefing:\n  enabled: true\n  time: \"17:45\"\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if h, m, _ := a.Briefing.Clock(); h != 17 || m != 45 {
		t.Fatalf("time = %d:%d", h, m)
	}
	for _, bad := range []string{"8:00", "24:00", "12:60", "noon", "12-30"} {
		if _, err := ParseAgent("shop", []byte("briefing:\n  enabled: true\n  time: \""+bad+"\"\n"+bareAgent)); err == nil {
			t.Errorf("time %q accepted", bad)
		}
	}
	if _, err := ParseAgent("shop", []byte("briefing:\n  enabled: true\n  extra: 1\n"+bareAgent)); err == nil {
		t.Error("unknown briefing key accepted")
	}
}

func TestReviews_ConfigDefaultsAndBounds(t *testing.T) {
	a, err := ParseAgent("shop", []byte("reviews:\n  enabled: true\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if !a.Reviews.Enabled || a.Reviews.DelayHours != 48 || a.Reviews.EffectiveText() != DefaultReviewText {
		t.Fatalf("defaults: %+v", a.Reviews)
	}
	if strings.Contains(strings.ToLower(DefaultReviewText), "usted") {
		t.Fatal("default copy must not use usted")
	}
	a, err = ParseAgent("shop", []byte("reviews:\n  enabled: true\n  delay_hours: 24\n  text: Hola\n  template: resena_pedido\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if a.Reviews.DelayHours != 24 || a.Reviews.Template != "resena_pedido" || a.Reviews.TemplateLanguage != "es_CO" {
		t.Fatalf("overrides: %+v", a.Reviews)
	}
	for _, bad := range []string{"delay_hours: 0", "delay_hours: 721", "template: Bad-Name", "template_language: xx_yy"} {
		if _, err := ParseAgent("shop", []byte("reviews:\n  enabled: true\n  "+bad+"\n"+bareAgent)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
