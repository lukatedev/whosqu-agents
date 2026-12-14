package config

import "testing"

func TestCatalogAutotag_OffByDefault(t *testing.T) {
	a, err := ParseAgent("shop", []byte(bareAgent))
	if err != nil || a.CatalogAutotag.Enabled {
		t.Fatalf("default: %+v %v", a.CatalogAutotag, err)
	}
	a, err = ParseAgent("shop", []byte("catalog_autotag:\n  enabled: false\n"+bareAgent))
	if err != nil || a.CatalogAutotag.Enabled {
		t.Fatalf("explicit off: %+v %v", a.CatalogAutotag, err)
	}
	a, err = ParseAgent("shop", []byte("catalog_autotag:\n  enabled: true\n"+bareAgent))
	if err != nil || !a.CatalogAutotag.Enabled {
		t.Fatalf("enabled: %+v %v", a.CatalogAutotag, err)
	}
	if _, err := ParseAgent("shop", []byte("catalog_autotag:\n  enabled: true\n  model: x\n"+bareAgent)); err == nil {
		t.Error("unknown catalog_autotag key accepted")
	}
}
