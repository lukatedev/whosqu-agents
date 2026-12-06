package community

import (
	"io/fs"
	"slices"
	"testing"
)

func TestFS_EmbedsAllCommunityTemplates(t *testing.T) {
	want := []string{
		"barberia",
		"cafeteria",
		"distribuidora-pedidos",
		"gimnasio",
		"hotel",
		"mesa-atencion",
		"muebleria",
		"restaurante",
		"salon-belleza",
		"shop-general",
		"veterinaria",
		"zapateria",
	}
	entries, err := fs.ReadDir(FS, ".")
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, e := range entries {
		if e.IsDir() {
			got = append(got, e.Name())
		}
	}
	if !slices.Equal(got, want) {
		t.Fatalf("embedded community templates = %v, want %v", got, want)
	}
	for _, id := range want {
		for _, rel := range []string{"template.yaml", "consent.md", "evals.synthetic.yaml", "profiles/customer/persona.md", "profiles/customer/rules.md"} {
			if _, err := fs.Stat(FS, id+"/"+rel); err != nil {
				t.Errorf("%s missing %s: %v", id, rel, err)
			}
		}
	}
}
