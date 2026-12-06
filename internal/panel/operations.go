package panel

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"regexp"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/admin"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
)

var operationID = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

type panelContact struct {
	ID          string `json:"id"`
	DisplayName string `json:"display_name"`
	Trust       string `json:"trust"`
	ConsentAt   *int64 `json:"consent_at"`
	OptOutAt    *int64 `json:"opt_out_at"`
}

type panelLog struct {
	At       int64  `json:"at"`
	Stage    string `json:"stage"`
	Decision string `json:"decision"`
	Reason   string `json:"reason"`
	Error    string `json:"error"`
}

type operationsData struct {
	Brand, Accent, CSRF, AgentID, Screen, Title string
	Token                                       string
	Contacts                                    []panelContact  `json:"contacts"`
	Keys                                        []string        `json:"keys"`
	Approvals                                   []hitl.Approval `json:"approvals"`
	Logs                                        []panelLog      `json:"logs"`
}

func (s *Server) operationsPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	screen := r.PathValue("screen")
	title := map[string]string{
		"onboarding": "Onboarding", "contacts": "Contacts", "keys": "Provider keys",
		"approvals": "Approvals", "logs": "Logs",
	}[screen]
	if title == "" || (agent == "" && screen != "onboarding") || (agent != "" && !ValidID(agent)) {
		http.NotFound(w, r)
		return
	}
	d := operationsData{
		Brand: s.branding.BrandName(), Accent: s.accent(), CSRF: se.csrf, AgentID: agent,
		Screen: screen, Title: title,
	}
	if screen == "onboarding" {
		if se.role != admin.RoleStudio || se.scope != admin.ScopeUnscoped {
			http.Error(w, "Onboarding requires an unscoped studio token.", http.StatusForbidden)
			return
		}
	} else {
		code, data, err := s.callAdmin(r.Context(), se.token, http.MethodGet, "/v1/agents/"+agent+"/"+screen, nil)
		if !panelAPIOK(w, code, err) {
			return
		}
		if err := json.Unmarshal(data, &d); err != nil {
			http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
			return
		}
	}
	s.renderOperations(w, d)
}

func (s *Server) operationsSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent := r.PathValue("agent")
	screen := r.PathValue("screen")
	if (agent == "" && screen != "onboarding") || (agent != "" && !ValidID(agent)) {
		http.NotFound(w, r)
		return
	}
	base := "/v1/agents/" + agent
	method, path := http.MethodPost, ""
	var body any
	action := r.PostFormValue("action")
	switch screen {
	case "onboarding":
		if se.role != admin.RoleStudio || se.scope != admin.ScopeUnscoped {
			http.Error(w, "Onboarding requires an unscoped studio token.", http.StatusForbidden)
			return
		}
		switch action {
		case "create":
			agent = r.PostFormValue("id")
			if !ValidID(agent) {
				http.Error(w, "Invalid agent ID.", http.StatusBadRequest)
				return
			}
			path = "/v1/agents/onboard"
			body = map[string]string{"id": agent, "name": r.PostFormValue("name"),
				"timezone": r.PostFormValue("timezone"), "plan": r.PostFormValue("plan")}
		case "mint":
			if agent != "" {
				path = base + "/onboarding/client-token"
				body = map[string]string{"name": r.PostFormValue("name")}
			}
		}
	case "contacts":
		if id := r.PostFormValue("id"); operationID.MatchString(id) {
			switch action {
			case "save":
				method, path = http.MethodPatch, base+"/contacts/"+id
				body = map[string]any{"name": r.PostFormValue("name"), "opt_out": r.PostFormValue("opt_out") == "yes"}
			case "erase":
				if r.PostFormValue("confirm") == "yes" {
					method, path = http.MethodDelete, base+"/contacts/"+id
				}
			}
		}
	case "keys":
		provider := r.PostFormValue("provider")
		switch provider {
		case "gemini", "anthropic", "openai", "opencode-go":
			switch action {
			case "save":
				method, path = http.MethodPut, base+"/keys/"+provider
				body = map[string]string{"key": r.PostFormValue("key")}
			case "verify":
				path = base + "/keys/" + provider + "/verify"
			case "delete":
				method, path = http.MethodDelete, base+"/keys/"+provider
			}
		}
	case "approvals":
		if id := r.PostFormValue("id"); operationID.MatchString(id) && (action == "approve" || action == "deny") {
			path = base + "/approvals/" + id
			body = map[string]bool{"approve": action == "approve"}
		}
	}
	if path == "" {
		http.Error(w, "Invalid action or missing confirmation.", http.StatusBadRequest)
		return
	}
	code, data, err := s.callAdmin(r.Context(), se.token, method, path, body)
	if !panelAPIOK(w, code, err) {
		return
	}
	if screen == "onboarding" && action == "mint" {
		var response struct {
			Token string `json:"token"`
		}
		if err := json.Unmarshal(data, &response); err != nil || response.Token == "" {
			http.Error(w, "Invalid client token response.", http.StatusBadGateway)
			return
		}
		s.renderOperations(w, operationsData{
			Brand: s.branding.BrandName(), Accent: s.accent(), CSRF: se.csrf, AgentID: agent,
			Screen: screen, Title: "Client token created", Token: response.Token,
		})
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agent+"/"+screen, http.StatusSeeOther)
}

func (s *Server) contactDownload(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent, contact := r.PathValue("agent"), r.PathValue("contact")
	if !ValidID(agent) || !operationID.MatchString(contact) {
		http.NotFound(w, r)
		return
	}
	path := fmt.Sprintf("/v1/agents/%s/contacts/%s/export", agent, contact)
	code, data, err := s.callAdmin(r.Context(), se.token, http.MethodGet, path, nil)
	if !panelAPIOK(w, code, err) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="contact.json"`)
	_, _ = w.Write(data)
}

func panelAPIOK(w http.ResponseWriter, code int, err error) bool {
	if err != nil || code >= 500 || code < 200 {
		http.Error(w, "Admin API could not complete the request.", http.StatusBadGateway)
		return false
	}
	if code >= 300 {
		http.Error(w, "Admin API refused the request.", code)
		return false
	}
	return true
}

func (s *Server) renderOperations(w http.ResponseWriter, d operationsData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = operationsTmpl.Execute(w, d)
}

var operationsTmpl = template.Must(template.New("operations").Funcs(template.FuncMap{
	"logTime": func(at int64) time.Time { return time.UnixMilli(at).UTC() },
}).Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} — {{.Brand}}</title><style>` + baseCSS + `</style></head>
<body><a class="skip" href="#main">Skip to content</a>
<header><div class="bar"><a class="brand" href="/panel">{{.Brand}}</a>
<nav aria-label="Primary"><a class="btn secondary" href="/panel">All agents</a>{{if .AgentID}}<a class="btn secondary" href="/panel/agents/{{.AgentID}}">Agent settings</a>{{end}}</nav></div></header>
<main id="main">
<h1>{{.Title}}</h1>
{{if .AgentID}}<p class="muted">{{.AgentID}}</p>{{end}}
{{if eq .Screen "onboarding"}}
  <section class="card narrow">
    {{if .Token}}
    <p role="status">Copy the client token now. It is shown once.</p>
    <label for="new-token">Client token</label><input id="new-token" value="{{.Token}}" readonly>
    {{else if .AgentID}}
    <h2>Create client token</h2>
    <form method="post" action="/panel/agents/{{.AgentID}}/onboarding">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <label for="token-name">Token name</label><input id="token-name" name="name" autocomplete="off" required>
      <div class="actions"><button name="action" value="mint">Create client token</button></div>
    </form>
    {{else}}
    <form method="post" action="/panel/onboarding">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <label for="agent-id">Agent ID</label><input id="agent-id" name="id" pattern="[a-z0-9\-]+" required>
      <label for="agent-name">Name</label><input id="agent-name" name="name" required>
      <label for="timezone">Time zone</label><input id="timezone" name="timezone" value="UTC" required>
      <label for="plan">Plan</label><input id="plan" name="plan" value="starter" required>
      <div class="actions"><button name="action" value="create">Create agent</button></div>
    </form>
    {{end}}
  </section>
{{else if eq .Screen "contacts"}}
  <div class="grid">{{range .Contacts}}
    <article class="card">
      <h2>{{if .DisplayName}}{{.DisplayName}}{{else}}{{.ID}}{{end}}</h2>
      <p>{{.Trust}} · {{if .ConsentAt}}Consent recorded{{else}}No consent recorded{{end}}</p>
      <form method="post"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="id" value="{{.ID}}">
        <label for="name-{{.ID}}">Display name</label><input id="name-{{.ID}}" name="name" value="{{.DisplayName}}" required>
        <label class="check"><input type="checkbox" name="opt_out" value="yes" {{if .OptOutAt}}checked{{end}}> Opt out of messages</label>
        <div class="actions"><button name="action" value="save">Save contact</button>
          <a class="btn secondary" href="/panel/agents/{{$.AgentID}}/contacts/{{.ID}}/export">Export contact</a></div>
      </form>
      <form method="post"><input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="id" value="{{.ID}}">
        <label class="check"><input type="checkbox" name="confirm" value="yes" required> Confirm permanent erasure</label>
        <button class="secondary" name="action" value="erase">Erase contact</button>
      </form>
    </article>
  {{else}}<p>No contacts.</p>{{end}}</div>
{{else if eq .Screen "keys"}}
  <section class="card narrow">
    <h2>Stored key references</h2>
    {{if .Keys}}<ul>{{range .Keys}}<li>{{.}}</li>{{end}}</ul>{{else}}<p>No provider keys stored.</p>{{end}}
    <form method="post"><input type="hidden" name="csrf" value="{{.CSRF}}">
      <label for="provider">Provider</label><select id="provider" name="provider">
        <option value="gemini">Gemini</option><option value="anthropic">Anthropic</option>
        <option value="openai">OpenAI</option><option value="opencode-go">OpenCode Go</option></select>
      <label for="api-key">New API key</label><input id="api-key" name="key" type="password" autocomplete="new-password">
      <div class="actions">
        <button name="action" value="save">Verify and save</button>
        <button class="secondary" name="action" value="verify">Verify stored key</button>
        <button class="secondary" name="action" value="delete">Delete stored key</button>
      </div>
    </form>
  </section>
{{else if eq .Screen "approvals"}}
  <div class="grid">{{range .Approvals}}
    <article class="card"><h2>{{.Request.Call.Name}}</h2><p>{{.ArgsSummaryRedacted}}</p>
      <p>Expires <time datetime="{{.ExpiresAt.Format "2006-01-02T15:04:05Z07:00"}}">{{.ExpiresAt.UTC.Format "Jan 2, 15:04 UTC"}}</time></p>
      <form method="post" class="actions">
        <input type="hidden" name="csrf" value="{{$.CSRF}}"><input type="hidden" name="id" value="{{.ID}}">
        <button name="action" value="approve">Approve</button><button class="secondary" name="action" value="deny">Deny</button>
      </form>
    </article>
  {{else}}<p>No pending approvals.</p>{{end}}</div>
{{else if eq .Screen "logs"}}
  <ol class="log-list">{{range .Logs}}<li class="card">
    <h2>{{.Stage}} · {{.Decision}}</h2>
    {{with logTime .At}}<time datetime="{{.Format "2006-01-02T15:04:05Z07:00"}}">{{.Format "Jan 2, 2006 15:04 UTC"}}</time>{{end}}
    {{if .Reason}}<p>{{.Reason}}</p>{{end}}{{if .Error}}<p>{{.Error}}</p>{{end}}
  </li>{{else}}<li>No logs.</li>{{end}}</ol>
{{end}}
</main></body></html>`))
