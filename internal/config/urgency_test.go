package config

import "testing"

func TestUrgent_DefaultKeywordsAreDeterministic(t *testing.T) {
	var u Urgency
	for _, text := range []string{
		"Quiero hacer un RECLAMO", "esto es una estafa!", "voy a ir a la Superintendencia", "les pondré una queja",
		"necesito la devolucion de mi dinero", "Es URGENTE", "voy a poner una demanda", "escribiré a la SIC", "tengo dos quejas",
	} {
		if !u.Detect(text) {
			t.Errorf("%q not detected", text)
		}
	}
	for _, text := range []string{"hola, ¿tienen pizza?", "el sicario de la novela", "demandante", "", "gracias por su atención"} {
		if u.Detect(text) {
			t.Errorf("%q wrongly detected", text)
		}
	}
}

func TestUrgent_AgentConfigReplacesDefaults(t *testing.T) {
	a, err := ParseAgent("shop", []byte("name: Shop\nurgency:\n  keywords: [garantía, mal estado]\nprofiles:\n  public:\n    kind: public\n"))
	if err != nil {
		t.Fatal(err)
	}
	if !a.Urgency.Detect("el producto llegó en MAL ESTADO") || !a.Urgency.Detect("quiero la garantia") {
		t.Fatal("configured keywords not detected")
	}
	if a.Urgency.Detect("esto es una estafa") {
		t.Fatal("defaults must be replaced when keywords are configured")
	}
	if _, err := ParseAgent("shop", []byte("name: Shop\nurgency:\n  keywords: ['', x]\nprofiles:\n  public:\n    kind: public\n")); err == nil {
		t.Fatal("empty keyword accepted")
	}
}
