package panel

import (
	"encoding/json"
	"fmt"
	"html/template"
	"net/http"
	"regexp"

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
	brandTheme
	CSRF, AgentID, Screen, Title, Subtitle string
	ActiveNav, ActiveTab                   string
	Studio, CanOnboard                     bool
	Token                                  string
	Contacts                               []panelContact  `json:"contacts"`
	Keys                                   []string        `json:"keys"`
	Approvals                              []hitl.Approval `json:"approvals"`
	Logs                                   []panelLog      `json:"logs"`
	ConsentCount, OptOutCount              int
	ErrorLogCount, DenyLogCount            int
}

func (s *Server) operationsPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	screen := r.PathValue("screen")
	meta := map[string][2]string{
		"onboarding": {"Onboarding", "Create agents or mint scoped client tokens."},
		"contacts":   {"Contacts", "Manage customer consent, opt-outs, and Ley 1581 exports."},
		"keys":       {"Provider keys", "Verify, store, or remove encrypted model provider keys."},
		"approvals":  {"Approvals", "Review and decide pending human-in-the-loop tool requests."},
		"logs":       {"Logs", "Inspect recent policy decisions and execution audit entries."},
	}[screen]
	title, subtitle := meta[0], meta[1]
	if screen == "onboarding" && agent != "" {
		title = "Client tokens"
		subtitle = "Mint scoped client tokens for this agent."
	}
	if title == "" || (agent == "" && screen != "onboarding") || (agent != "" && !ValidID(agent)) {
		http.NotFound(w, r)
		return
	}
	d := operationsData{
		brandTheme: s.theme(),
		CSRF:       se.csrf,
		AgentID:    agent,
		Screen:     screen,
		Title:      title,
		Subtitle:   subtitle,
		Studio:     se.role == admin.RoleStudio,
		CanOnboard: se.role == admin.RoleStudio && se.scope == admin.ScopeUnscoped,
		ActiveTab:  screen,
	}
	if agent == "" {
		d.ActiveNav = "onboarding"
	} else {
		d.ActiveNav = "agents"
	}
	if screen == "onboarding" {
		if se.role != admin.RoleStudio || se.scope != admin.ScopeUnscoped {
			http.Error(w, "Onboarding requires an unscoped studio token.", http.StatusForbidden)
			return
		}
	} else {
		code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, "/v1/agents/"+agent+"/"+screen, nil)
		if !panelAPIOK(w, code, err) {
			return
		}
		if err := json.Unmarshal(data, &d); err != nil {
			http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
			return
		}
	}
	for _, c := range d.Contacts {
		if c.ConsentAt != nil {
			d.ConsentCount++
		}
		if c.OptOutAt != nil {
			d.OptOutCount++
		}
	}
	for _, l := range d.Logs {
		if l.Error != "" {
			d.ErrorLogCount++
		}
		if l.Decision == "deny" {
			d.DenyLogCount++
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
	code, data, err := s.callAdmin(r.Context(), se.cred(), method, path, body)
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
			brandTheme: s.theme(),
			CSRF:       se.csrf,
			AgentID:    agent,
			Screen:     screen,
			Title:      "Client token created",
			Subtitle:   "Copy this token now. It is only displayed once.",
			ActiveNav:  "agents",
			ActiveTab:  "onboarding",
			Studio:     se.role == admin.RoleStudio,
			CanOnboard: true,
			Token:      response.Token,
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
	code, data, err := s.callAdmin(r.Context(), se.cred(), http.MethodGet, path, nil)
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

var operationsTmpl = template.Must(template.New("operations").Funcs(templateFuncs).Parse(sharedPartials + `<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.Title}} — {{.Brand}}</title>
<link rel="stylesheet" href="/panel/styles.css">
<style>:root{--accent:{{.Accent}};--accent-secondary:{{.SecondaryAccent}};}</style>
<script src="/panel/app.js" defer></script>
</head>
<body>
<a class="skip" href="#main">Skip to content</a>
<div class="shell">
  {{template "sidebar" .}}
  <main id="main" class="main-col">
    {{template "mobilebar" .}}

    <div class="page-head">
      <div>
        <h1 class="page-title">{{.Title}}</h1>
        <p class="page-sub">{{if .AgentID}}<span class="mono">{{.AgentID}}</span> · {{end}}{{.Subtitle}}</p>
      </div>
      <div class="head-actions">
        {{if .AgentID}}<a class="btn secondary" href="/panel/agents/{{.AgentID}}">Overview</a>{{else}}<a class="btn secondary" href="/panel/agents">All agents</a>{{end}}
      </div>
    </div>

    {{if and .AgentID .Studio}}{{template "agenttabs" .}}{{end}}

    {{if eq .Screen "onboarding"}}
      <section class="card narrow">
        {{if .Token}}
        <p class="alert ok" role="status">Copy the client token now. It is shown once.</p>
        <label for="new-token">Client token</label>
        <input id="new-token" class="mono" value="{{.Token}}" readonly>
        {{else if .AgentID}}
        <h2 class="card-title">Create client token</h2>
        <p class="muted">Mint a scoped client token for {{.AgentID}}.</p>
        <form method="post" action="/panel/agents/{{.AgentID}}/onboarding">
          <input type="hidden" name="csrf" value="{{.CSRF}}">
          <label for="token-name">Token name</label>
          <input id="token-name" name="name" autocomplete="off" required>
          <div class="actions"><button name="action" value="mint">Create client token</button></div>
        </form>
        {{else}}
        <h2 class="card-title">Create agent</h2>
        <p class="muted">Provision a new isolated tenant directory and configuration.</p>
        <form method="post" action="/panel/onboarding">
          <input type="hidden" name="csrf" value="{{.CSRF}}">
          <label for="agent-id">Agent ID</label>
          <input id="agent-id" name="id" pattern="[a-z0-9\-]+" placeholder="e.g. acme-shop" required>
          <label for="agent-name">Name</label>
          <input id="agent-name" name="name" required>
          <div class="grid-2">
            <div>
              <label for="timezone">Time zone</label>
              <input id="timezone" name="timezone" value="UTC" required>
            </div>
            <div>
              <label for="plan">Plan</label>
              <input id="plan" name="plan" value="starter" required>
            </div>
          </div>
          <div class="actions"><button name="action" value="create">Create agent</button></div>
        </form>
        {{end}}
      </section>

    {{else if eq .Screen "contacts"}}
      <section class="grid-4" aria-label="Contacts summary">
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Total contacts</span></div><div class="kpi-val">{{len .Contacts}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Consent recorded</span></div><div class="kpi-val">{{.ConsentCount}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Opted out</span></div><div class="kpi-val">{{.OptOutCount}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Agent</span></div><div class="kpi-val mono" style="font-size:1.1rem">{{.AgentID}}</div></article>
      </section>

      <section class="card" data-filter-scope>
        <div class="toolbar">
          <div class="search-wrap">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/></svg>
            <input class="search-input" type="search" data-search placeholder="Search contacts..." aria-label="Search contacts">
          </div>
          <div class="filters">
            <select class="filter-select" data-filter="trust" aria-label="Filter by trust">
              <option value="">All trust levels</option>
              <option value="untrusted">untrusted</option>
              <option value="customer">customer</option>
              <option value="staff">staff</option>
              <option value="owner">owner</option>
            </select>
          </div>
        </div>
        {{if .Contacts}}
        <div class="grid-cards">
          {{range .Contacts}}
          <article class="card" data-row data-text="{{.DisplayName}} {{.ID}} {{.Trust}}" data-trust="{{.Trust}}" style="box-shadow:none;background:var(--surface-2)">
            <div class="card-head" style="margin-bottom:var(--sp-2)">
              <div>
                <h2 class="card-title" style="font-size:var(--text-base)">{{if .DisplayName}}{{.DisplayName}}{{else}}{{.ID}}{{end}}</h2>
                <div class="muted mono" style="font-size:var(--text-xs)">{{.ID}}</div>
              </div>
              <span class="pill neutral">{{.Trust}}</span>
            </div>
            <p class="muted" style="margin:0 0 var(--sp-3);font-size:var(--text-xs)">
              {{if .ConsentAt}}Consent recorded{{else}}No consent recorded{{end}} · {{if .OptOutAt}}Opted out{{else}}Subscribed{{end}}
            </p>
            <form method="post">
              <input type="hidden" name="csrf" value="{{$.CSRF}}">
              <input type="hidden" name="id" value="{{.ID}}">
              <label for="name-{{.ID}}">Display name</label>
              <input id="name-{{.ID}}" name="name" value="{{.DisplayName}}" required>
              <label class="check"><input type="checkbox" name="opt_out" value="yes" {{if .OptOutAt}}checked{{end}}> Opt out of messages</label>
              <div class="actions">
                <button class="sm" name="action" value="save">Save contact</button>
                <a class="btn secondary sm" href="/panel/agents/{{$.AgentID}}/contacts/{{.ID}}/export">Export contact</a>
              </div>
            </form>
            <form method="post" style="margin-top:var(--sp-3);padding-top:var(--sp-3);border-top:1px solid var(--border)">
              <input type="hidden" name="csrf" value="{{$.CSRF}}">
              <input type="hidden" name="id" value="{{.ID}}">
              <label class="check"><input type="checkbox" name="confirm" value="yes" required> Confirm permanent erasure</label>
              <button class="danger sm" name="action" value="erase">Erase contact</button>
            </form>
          </article>
          {{end}}
        </div>
        {{else}}
        <p class="empty-state">No contacts.</p>
        {{end}}
      </section>

    {{else if eq .Screen "keys"}}
      <div class="grid-2">
        <section class="card">
          <div class="card-head">
            <h2 class="card-title">Stored key references</h2>
            <span class="pill neutral">{{len .Keys}} stored</span>
          </div>
          {{if .Keys}}
          <ul class="clean-list">
            {{range .Keys}}
            <li class="list-row">
              <span class="mono" style="font-weight:600;font-size:var(--text-sm)">{{.}}</span>
              <span class="pill ok">Configured</span>
            </li>
            {{end}}
          </ul>
          {{else}}
          <p class="empty-state">No provider keys stored.</p>
          {{end}}
        </section>

        <section class="card">
          <div class="card-head"><h2 class="card-title">Manage provider key</h2></div>
          <form method="post">
            <input type="hidden" name="csrf" value="{{.CSRF}}">
            <label for="provider">Provider</label>
            <select id="provider" name="provider">
              <option value="gemini">Gemini</option>
              <option value="anthropic">Anthropic</option>
              <option value="openai">OpenAI</option>
              <option value="opencode-go">OpenCode Go</option>
            </select>
            <label for="api-key">New API key</label>
            <input id="api-key" name="key" type="password" autocomplete="new-password">
            <div class="actions">
              <button name="action" value="save">Verify and save</button>
              <button class="secondary" name="action" value="verify">Verify stored key</button>
              <button class="danger" name="action" value="delete">Delete stored key</button>
            </div>
          </form>
        </section>
      </div>

    {{else if eq .Screen "approvals"}}
      <section class="card">
        <div class="card-head">
          <h2 class="card-title">Pending approvals</h2>
          <span class="pill{{if gt (len .Approvals) 0}} warn{{else}} neutral{{end}}">{{len .Approvals}} pending</span>
        </div>
        {{if .Approvals}}
        <div class="grid-cards">
          {{range .Approvals}}
          <article class="card" style="box-shadow:none;background:var(--surface-2)">
            <div class="card-head" style="margin-bottom:var(--sp-2)">
              <h3 class="card-title" style="font-size:var(--text-base)">{{.Request.Call.Name}}</h3>
              <span class="pill warn">Pending</span>
            </div>
            <p class="mono" style="font-size:var(--text-xs);margin:0 0 var(--sp-2)">{{.ArgsSummaryRedacted}}</p>
            <p class="muted" style="font-size:var(--text-xs);margin:0">
              Expires <time datetime="{{.ExpiresAt.Format "2006-01-02T15:04:05Z07:00"}}">{{.ExpiresAt.UTC.Format "Jan 2, 15:04 UTC"}}</time>
            </p>
            <form method="post" class="actions">
              <input type="hidden" name="csrf" value="{{$.CSRF}}">
              <input type="hidden" name="id" value="{{.ID}}">
              <button class="sm" name="action" value="approve">Approve</button>
              <button class="danger sm" name="action" value="deny">Deny</button>
            </form>
          </article>
          {{end}}
        </div>
        {{else}}
        <div class="empty-state">
          <span class="empty-icon" aria-hidden="true">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round"><path d="M9 11l3 3L22 4"/><path d="M21 12v7a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h11"/></svg>
          </span>
          <span class="empty-title">No pending approvals.</span>
          <span class="empty-hint">Sensitive tool requests requiring human review will appear here.</span>
        </div>
        {{end}}
      </section>

    {{else if eq .Screen "logs"}}
      <section class="grid-4" aria-label="Log summary">
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Entries loaded</span></div><div class="kpi-val">{{len .Logs}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Denials</span></div><div class="kpi-val">{{.DenyLogCount}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Errors</span></div><div class="kpi-val">{{.ErrorLogCount}}</div></article>
        <article class="card kpi-card"><div class="kpi-top"><span class="kpi-label">Agent</span></div><div class="kpi-val mono" style="font-size:1.1rem">{{.AgentID}}</div></article>
      </section>

      <section class="card" data-filter-scope>
        <div class="toolbar">
          <div class="search-wrap">
            <svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2"><circle cx="11" cy="11" r="8"/><path d="m21 21-4.3-4.3"/></svg>
            <input class="search-input" type="search" data-search placeholder="Search logs by stage, reason, or error..." aria-label="Search logs">
          </div>
          <div class="filters">
            <select class="filter-select" data-filter="decision" aria-label="Filter by decision">
              <option value="">All decisions</option>
              <option value="allow">allow</option>
              <option value="deny">deny</option>
            </select>
          </div>
        </div>
        {{if .Logs}}
        <div class="table-wrap">
          <table class="data-table">
            <thead>
              <tr><th>Time</th><th>Stage</th><th>Decision</th><th>Reason</th><th>Error</th></tr>
            </thead>
            <tbody>
            {{range .Logs}}
              <tr data-row data-text="{{.Stage}} {{.Decision}} {{.Reason}} {{.Error}}" data-decision="{{.Decision}}">
                <td data-label="Time">{{with logTime .At}}<time datetime="{{.Format "2006-01-02T15:04:05Z07:00"}}">{{.Format "Jan 2, 2006 15:04 UTC"}}</time>{{end}}</td>
                <td data-label="Stage"><span class="mono">{{.Stage}}</span></td>
                <td data-label="Decision"><span class="pill{{if eq .Decision "deny"}} bad{{else if eq .Decision "allow"}} ok{{else}} neutral{{end}}">{{.Decision}}</span></td>
                <td data-label="Reason">{{if .Reason}}{{.Reason}}{{else}}—{{end}}</td>
                <td data-label="Error">{{if .Error}}<span style="color:var(--danger)">{{.Error}}</span>{{else}}—{{end}}</td>
              </tr>
            {{end}}
            </tbody>
          </table>
        </div>
        <div class="pager">
          <span data-page-info>Showing {{len .Logs}} logs</span>
          <div class="pager-btns">
            <button type="button" class="secondary sm" data-page-prev>Previous</button>
            <button type="button" class="secondary sm" data-page-next>Next</button>
          </div>
        </div>
        {{else}}
        <p class="empty-state">No logs.</p>
        {{end}}
      </section>
    {{end}}
  </main>
</div>
</body></html>`))
