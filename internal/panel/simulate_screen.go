package panel

import (
	"encoding/json"
	"net/http"
	"strings"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/admin"
)

const (
	simMaxMessages = 10
	simMaxChars    = 2000
)

type simToolView struct {
	Name, Effect, Outcome string
}

type simTurnView struct {
	Message, Reply, Status string
	Tools                  []simToolView
}

type simulateView struct {
	Profiles []selOpt
	Input    string
	Real     bool
	CanReal  bool
	Turns    []simTurnView
	Model    string
	Error    string
}

var simOutcomeLabel = map[string]string{
	"simulated": "Simulada: no se ejecutó",
	"blocked":   "Bloqueada por las reglas del agente",
	"ran":       "Consulta ejecutada",
}

func canUseSimulate(se *sessionEntry) bool {
	return se.role == admin.RoleStudio || se.role == admin.RoleClient
}

func (s *Server) simulateShell(se *sessionEntry, agent string, v *simulateView) cfgPage {
	page := s.newPage(se, "Prueba tu agente", "Conversa con el agente antes de publicarlo. Nada se envía a clientes ni se guarda.", agent, "agents", "simulate")
	page.Simulate = v
	return page
}

// loadSimulate builds the form: only customer-facing profiles can be tried.
func (s *Server) loadSimulate(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent, selected string) (*simulateView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/profiles", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var res struct {
		Profiles []struct {
			ID   string `json:"id"`
			Kind string `json:"kind"`
		} `json:"profiles"`
	}
	if json.Unmarshal(data, &res) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	v := &simulateView{CanReal: se.role == admin.RoleStudio}
	for _, p := range res.Profiles {
		if (p.Kind == "public" || p.Kind == "customer") && ValidID(p.ID) {
			v.Profiles = append(v.Profiles, selOpt{Value: p.ID, Label: p.ID, Selected: p.ID == selected})
		}
	}
	return v, true
}

func (s *Server) simulatePage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !canUseSimulate(se) {
		http.Error(w, "La prueba del agente no está disponible para este rol.", http.StatusForbidden)
		return
	}
	v, ok := s.loadSimulate(w, r, se, agent, "")
	if !ok {
		return
	}
	s.renderCfg(w, http.StatusOK, s.simulateShell(se, agent, v))
}

// simulateLines splits the input: one message per non-empty line.
func simulateLines(input string) []string {
	var out []string
	for _, l := range strings.Split(strings.ReplaceAll(input, "\r\n", "\n"), "\n") {
		if l = strings.TrimSpace(l); l != "" {
			out = append(out, l)
		}
	}
	return out
}

func (s *Server) simulateSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !canUseSimulate(se) {
		http.Error(w, "La prueba del agente no está disponible para este rol.", http.StatusForbidden)
		return
	}
	profile := r.PostFormValue("profile")
	v, ok := s.loadSimulate(w, r, se, agent, profile)
	if !ok {
		return
	}
	v.Input = r.PostFormValue("messages")
	v.Real = v.CanReal && r.PostFormValue("model") == "real"
	lines := simulateLines(v.Input)
	fail := func(status int, msg string) {
		v.Error = msg
		s.renderCfg(w, status, s.simulateShell(se, agent, v))
	}
	switch {
	case len(lines) == 0:
		fail(http.StatusBadRequest, "Escribe al menos un mensaje.")
		return
	case len(lines) > simMaxMessages:
		fail(http.StatusBadRequest, "Máximo 10 mensajes por prueba, uno por línea.")
		return
	}
	for _, l := range lines {
		if utf8.RuneCountInString(l) > simMaxChars {
			fail(http.StatusBadRequest, "Cada mensaje admite hasta 2000 caracteres.")
			return
		}
	}
	type msg struct {
		Text string `json:"text"`
	}
	body := struct {
		Messages []msg  `json:"messages"`
		Profile  string `json:"profile,omitempty"`
		Model    string `json:"model"`
	}{Profile: profile, Model: "fake"}
	if v.Real {
		body.Model = "real"
	}
	for _, l := range lines {
		body.Messages = append(body.Messages, msg{Text: l})
	}
	code, data := s.adminCall(r, se, http.MethodPost, "/v1/agents/"+agent+"/simulate", body)
	if !okCode(code) {
		fail(failStatus(code), failText(code, data))
		return
	}
	var res struct {
		Model string `json:"model"`
		Turns []struct {
			Message   string `json:"message"`
			Reply     string `json:"reply"`
			Status    string `json:"status"`
			ToolCalls []struct {
				Name    string `json:"name"`
				Effect  string `json:"effect"`
				Outcome string `json:"outcome"`
			} `json:"tool_calls"`
		} `json:"turns"`
	}
	if json.Unmarshal(data, &res) != nil {
		fail(http.StatusBadGateway, genericAPIFailure)
		return
	}
	v.Model = res.Model
	for _, t := range res.Turns {
		tv := simTurnView{Message: t.Message, Reply: t.Reply, Status: t.Status}
		for _, c := range t.ToolCalls {
			label := simOutcomeLabel[c.Outcome]
			if label == "" {
				label = "Bloqueada por las reglas del agente"
			}
			tv.Tools = append(tv.Tools, simToolView{Name: c.Name, Effect: c.Effect, Outcome: label})
		}
		v.Turns = append(v.Turns, tv)
	}
	s.renderCfg(w, http.StatusOK, s.simulateShell(se, agent, v))
}

const simulateTemplates = `
{{define "cfg-simulate"}}{{with .Simulate}}
<section class="cfg-section" aria-labelledby="sim-h" lang="es">
  <h2 id="sim-h">Prueba tu agente</h2>
  <p class="hint">La conversación es de ensayo: no se envía nada por WhatsApp, no se guarda en los chats ni en los contactos, y las acciones que cambian algo solo se simulan.</p>
  {{if .Error}}<p class="field-error" role="alert" id="sim-error">{{.Error}}</p>{{end}}
  {{if .Profiles}}
  <form method="post" action="/panel/agents/{{$.AgentID}}/simulate" class="row-form">
    <input type="hidden" name="csrf" value="{{$.CSRF}}">
    <div class="grow">
      <label for="sim-profile">Perfil</label>
      <select id="sim-profile" name="profile">{{range .Profiles}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    </div>
    {{if .CanReal}}
    <div class="grow">
      <label for="sim-model">Modelo</label>
      <select id="sim-model" name="model">
        <option value="fake"{{if not .Real}} selected{{end}}>Modelo de prueba (sin costo)</option>
        <option value="real"{{if .Real}} selected{{end}}>Modelo real (descuenta del presupuesto)</option>
      </select>
    </div>
    {{end}}
    <div class="grow">
      <label for="sim-messages">Mensajes del cliente (uno por línea, máximo 10)</label>
      <textarea id="sim-messages" name="messages" rows="5" maxlength="20000" required>{{.Input}}</textarea>
    </div>
    <button type="submit">Probar</button>
  </form>
  {{else}}<p class="hint">Este agente no tiene perfiles de cara al cliente para probar.</p>{{end}}
</section>
{{if .Turns}}
<section class="cfg-section" aria-labelledby="sim-out-h" lang="es">
  <h2 id="sim-out-h">Conversación de ensayo</h2>
  <ol class="rows">
    {{range .Turns}}
    <li class="row-item">
      <p><strong>Cliente:</strong> {{.Message}}</p>
      <p><strong>Agente:</strong> {{.Reply}}</p>
      {{if .Tools}}
      <table class="flat-table">
        <thead><tr><th scope="col">Herramienta</th><th scope="col">Efecto</th><th scope="col">Resultado</th></tr></thead>
        <tbody>{{range .Tools}}<tr><td data-label="Herramienta"><span class="mono">{{.Name}}</span></td><td data-label="Efecto">{{.Effect}}</td><td data-label="Resultado">{{.Outcome}}</td></tr>{{end}}</tbody>
      </table>
      {{end}}
    </li>
    {{end}}
  </ol>
</section>
{{end}}
{{end}}{{end}}
`
