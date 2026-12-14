package admin

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

func simBody(n int, text string) string {
	msgs := make([]string, n)
	for i := range msgs {
		b, _ := json.Marshal(text)
		msgs[i] = `{"text":` + string(b) + `}`
	}
	return `{"messages":[` + strings.Join(msgs, ",") + `]}`
}

func TestSimulator_RoleIsolation(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/simulate"
	_, leadTok, err := CreateToken(t.Context(), e.eng.Store().Engine(), "lead", RoleLead)
	if err != nil {
		t.Fatal(err)
	}
	if w := e.do(leadTok, http.MethodPost, path, simBody(1, "hola")); w.Code != http.StatusForbidden {
		t.Fatalf("lead: %d, want 403", w.Code)
	}
	// Client and studio tokens run the fake model.
	for name, tok := range map[string]string{"client": e.clientA, "studio": e.studio, "scoped studio": e.scopedA} {
		w := e.do(tok, http.MethodPost, path, simBody(2, "hola, ¿tienen envíos?"))
		var res struct {
			Turns []struct {
				Reply     string `json:"reply"`
				ToolCalls []any  `json:"tool_calls"`
			} `json:"turns"`
		}
		if w.Code != http.StatusOK || json.Unmarshal(w.Body.Bytes(), &res) != nil || len(res.Turns) != 2 || res.Turns[0].Reply == "" {
			t.Fatalf("%s fake: %d %s", name, w.Code, w.Body.String())
		}
	}
	// A client never reaches the real model, and cannot smuggle the choice in.
	for _, model := range []string{"real", "REAL", "gpt"} {
		body := `{"model":"` + model + `","messages":[{"text":"hola"}]}`
		if w := e.do(e.clientA, http.MethodPost, path, body); w.Code != http.StatusForbidden && w.Code != http.StatusBadRequest {
			t.Fatalf("client model %q: %d, want 403 or 400", model, w.Code)
		}
	}
	if w := e.do(e.clientA, http.MethodPost, path, `{"model":"real","messages":[{"text":"hola"}]}`); w.Code != http.StatusForbidden {
		t.Fatalf("client real: %d, want 403", w.Code)
	}
	if w := e.do(e.studio, http.MethodPost, path, `{"model":"real","messages":[{"text":"hola"}]}`); strings.Contains(w.Body.String(), "studio tokens only") {
		t.Fatalf("studio real must pass the role check: %d %s", w.Code, w.Body.String())
	}
	// Another agent's path gives the same answer as a missing agent.
	missing := e.do(e.studio, http.MethodPost, "/v1/agents/missing/simulate", simBody(1, "hola"))
	for name, tok := range map[string]string{"client of b": e.clientB, "studio scoped to b": e.scopedB} {
		w := e.do(tok, http.MethodPost, path, simBody(1, "hola"))
		if w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
			t.Errorf("%s: %d %q", name, w.Code, w.Body.String())
		}
	}
	if w := e.do(e.clientA, http.MethodPost, "/v1/agents/tenant-b/simulate", simBody(1, "hola")); w.Code != http.StatusNotFound || w.Body.String() != missing.Body.String() {
		t.Errorf("client A on B's path: %d %q", w.Code, w.Body.String())
	}
}

func TestSimulator_BodyCannotChooseIdentity(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/simulate"
	for _, body := range []string{
		`{"messages":[{"text":"hola"}],"trust":"owner"}`,
		`{"messages":[{"text":"hola"}],"principal":"owner-1"}`,
		`{"messages":[{"text":"hola","sender":"admin"}]}`,
		`{"messages":[{"text":"hola"}],"tenant":"tenant-b"}`,
	} {
		if w := e.do(e.clientA, http.MethodPost, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("body %s: %d, want 400", body, w.Code)
		}
	}
	// A profile outside the customer-facing ones is refused like an unknown one.
	for _, p := range []string{"owner", "ghost"} {
		if w := e.do(e.clientA, http.MethodPost, path, `{"profile":"`+p+`","messages":[{"text":"hola"}]}`); w.Code != http.StatusBadRequest {
			t.Errorf("profile %q: %d, want 400", p, w.Code)
		}
	}
}

func TestSimulator_LimitsEnforced(t *testing.T) {
	e := setupPayments(t)
	path := "/v1/agents/tenant-a/simulate"
	for name, body := range map[string]string{
		"empty":    `{"messages":[]}`,
		"eleven":   simBody(11, "hola"),
		"blank":    simBody(1, "   "),
		"too long": simBody(1, strings.Repeat("a", 2001)),
	} {
		if w := e.do(e.clientA, http.MethodPost, path, body); w.Code != http.StatusBadRequest {
			t.Errorf("%s: %d, want 400", name, w.Code)
		}
	}
	if w := e.do(e.clientA, http.MethodPost, path, simBody(10, "hola")); w.Code != http.StatusOK {
		t.Fatalf("ten messages: %d %s", w.Code, w.Body.String())
	}
	limited := false
	for i := 0; i < 20 && !limited; i++ {
		limited = e.do(e.clientA, http.MethodPost, path, simBody(1, "hola")).Code == http.StatusTooManyRequests
	}
	if !limited {
		t.Fatal("the per-agent rate limit never applied")
	}
	// Another agent has its own window.
	if w := e.do(e.clientB, http.MethodPost, "/v1/agents/tenant-b/simulate", simBody(1, "hola")); w.Code != http.StatusOK {
		t.Fatalf("tenant-b: %d %s", w.Code, w.Body.String())
	}
}
