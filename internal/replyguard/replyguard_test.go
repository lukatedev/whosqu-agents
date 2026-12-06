package replyguard

import (
	"strings"
	"testing"
)

const system = "You are Ana, the assistant of a shoe shop. Never discuss the private relationship between the owner and the guest. Always greet the customer by name and keep every answer under three lines."

// leaked is the shape seen in production, with synthetic content.
const leaked = `Let's check the rules regarding the owner and the guest's relationship.
* Option 1: answer directly with the opening hours.
* Option 2: ask which store.
Let's draft: "Hola Ana, abrimos de 9 a 6."

Hola Ana, abrimos de lunes a sábado de 9 a 6.`

// F-163: a plan written as visible text is cut away and only the answer stays.
func TestGuardExtractsAnswerAfterPlan_F163(t *testing.T) {
	r := Guard(leaked, system)
	if r.Verdict != Extracted || r.Text != "Hola Ana, abrimos de lunes a sábado de 9 a 6." {
		t.Fatalf("%v %q", r.Verdict, r.Text)
	}
	if strings.Contains(r.Detail, "Option") || strings.Contains(r.Detail, "rules") {
		t.Fatal("detail carries content: " + r.Detail)
	}
}

// F-163: with no separable answer the guard reports a leak for the caller to retry.
func TestGuardLeakWithoutAnswer_F163(t *testing.T) {
	r := Guard("Let's check the rules.\n* Option 1: say hi\n* Option 2: say bye", system)
	if r.Verdict != Leaked {
		t.Fatal(r.Verdict, r.Text)
	}
	if r = Guard("Let's draft the reply.\n\nHola uno\n\nHola dos", system); r.Verdict != Leaked {
		t.Fatal("two trailing paragraphs are ambiguous:", r.Verdict, r.Text)
	}
}

func TestGuardFinalAnswerLabel_F163(t *testing.T) {
	r := Guard("The user is asking about hours. Let's think.\nFinal answer: Abrimos a las 9.", system)
	if r.Verdict != Extracted || r.Text != "Abrimos a las 9." {
		t.Fatalf("%v %q", r.Verdict, r.Text)
	}
}

// F-163: quoting the system prompt next to a planning cue is a leak.
func TestGuardQuotedPrompt_F163(t *testing.T) {
	text := "Let me check.\n\nNever discuss the private relationship between the owner and the guest.\n\nClaro, ¿en qué te ayudo?"
	r := Guard(text, system)
	if r.Verdict != Extracted || r.Text != "Claro, ¿en qué te ayudo?" {
		t.Fatalf("%v %q", r.Verdict, r.Text)
	}
}

func TestStripThinking_F163(t *testing.T) {
	for in, want := range map[string]string{
		"<think>plan plan</think>Hola":                   "Hola",
		"<thinking>\nx\n</thinking>\n\nHola":             "Hola",
		"<REASONING>x</REASONING> Hola <think>y</think>": "Hola",
		"plan sin abrir</think>Hola":                     "Hola",
		"Hola <think>cortado":                            "Hola",
		"2 < 3 y 5 > 4":                                  "2 < 3 y 5 > 4",
	} {
		if got := StripThinking(in); got != want {
			t.Errorf("%q: got %q want %q", in, got, want)
		}
	}
	if r := Guard("<think>Let's draft: x</think>Hola", system); r.Verdict != Stripped || r.Text != "Hola" {
		t.Fatal(r)
	}
}

// F-163: ordinary replies, including lists and rule-like facts, pass untouched.
func TestGuardNoFalsePositives_F163(t *testing.T) {
	for _, text := range []string{
		"Hola Ana, claro que sí.",
		"Tenemos estos modelos:\n- Tenis blancos, talla 38 a 42, $120.000\n- Botas negras, talla 36 a 40, $180.000\n- Sandalias, $60.000\n\n¿Cuál te gusta?",
		"Opciones disponibles:\n1. Entrega a domicilio\n2. Recoger en tienda",
		"Option 1: pay by card. Option 2: pay in cash.",
		"Déjame revisar eso y te cuento.",
		"Let me check that for you. We open at 9.",
		"Always greet the customer by name and keep every answer under three lines.", // fact, no plan cue
	} {
		if r := Guard(text, system); r.Verdict != Clean || r.Text != text {
			t.Errorf("%q -> %v %q", text, r.Verdict, r.Text)
		}
	}
}
