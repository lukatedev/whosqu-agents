package config

import "testing"

func TestSalesAnalyst_ConfigDisabledByDefaultAndTimeValidated(t *testing.T) {
	a, err := ParseAgent("shop", []byte(bareAgent))
	if err != nil || a.Analyst.Enabled {
		t.Fatalf("default: %+v %v", a.Analyst, err)
	}
	a, err = ParseAgent("shop", []byte("analyst:\n  enabled: true\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if h, m, err := a.Analyst.Clock(); err != nil || !a.Analyst.Enabled || h != 23 || m != 55 {
		t.Fatalf("default time: %+v %d:%d %v", a.Analyst, h, m, err)
	}
	a, err = ParseAgent("shop", []byte("analyst:\n  enabled: true\n  time: \"21:10\"\n"+bareAgent))
	if err != nil {
		t.Fatal(err)
	}
	if h, m, _ := a.Analyst.Clock(); h != 21 || m != 10 {
		t.Fatalf("time = %d:%d", h, m)
	}
	for _, bad := range []string{"9:00", "24:00", "noon"} {
		if _, err := ParseAgent("shop", []byte("analyst:\n  enabled: true\n  time: \""+bad+"\"\n"+bareAgent)); err == nil {
			t.Errorf("time %q accepted", bad)
		}
	}
	if _, err := ParseAgent("shop", []byte("analyst:\n  enabled: true\n  model: x\n"+bareAgent)); err == nil {
		t.Error("unknown analyst key accepted")
	}
}
