package panel

import (
	"html/template"
	"net/http"
	"sort"

	"github.com/lukatedev/whosqu-agents/internal/config"
)

type agentCard struct {
	ID     string
	Name   string
	Plan   string
	Paused bool
}

type dashboardData struct {
	CanOnboard   bool
	Brand        string
	Accent       string
	CSRF         string
	GlobalPaused bool
	SandboxOK    bool
	Agents       []agentCard
}

type agentViewData struct {
	Studio, CanOnboard bool
	Brand              string
	Accent             string
	CSRF               string
	AgentID            string
	Business           config.Business
	Tones              []string
	Notice             string
}

type loginData struct {
	Brand  string
	Accent string
	Error  string
}

const baseCSS = `
:root { --accent: {{.Accent}}; --bg: #f8faf9; --card: #ffffff; --text: #14201b; --muted: #52635c; --border: #d7e0dc; --danger: #b42318; }
* { box-sizing: border-box; }
body { margin: 0; font-family: system-ui, -apple-system, Segoe UI, Roboto, sans-serif; background: var(--bg); color: var(--text); line-height: 1.5; }
.skip { position: absolute; left: -9999px; }
.skip:focus { left: 1rem; top: 1rem; background: var(--accent); color: #fff; padding: .5rem .75rem; border-radius: 6px; z-index: 10; }
header { background: var(--card); border-bottom: 1px solid var(--border); padding: .85rem 1rem; }
.bar { max-width: 1200px; margin: 0 auto; display: flex; flex-wrap: wrap; align-items: center; justify-content: space-between; gap: .75rem; }
.brand { font-weight: 700; font-size: 1.1rem; color: var(--accent); text-decoration: none; }
nav { display: flex; flex-wrap: wrap; align-items: center; gap: .75rem; }
main { max-width: 1200px; margin: 1.25rem auto; padding: 0 1rem 2rem; }
.grid { display: grid; grid-template-columns: 1fr; gap: 1rem; }
@media (min-width: 760px) { .grid { grid-template-columns: repeat(2, minmax(0, 1fr)); } }
@media (min-width: 1120px) { .grid { grid-template-columns: repeat(3, minmax(0, 1fr)); } }
.card { min-width: 0; overflow-wrap: anywhere; background: var(--card); border: 1px solid var(--border); border-radius: 10px; padding: 1rem 1.15rem; }
h1 { font-size: 1.4rem; margin: 0 0 1rem; }
h2 { font-size: 1.1rem; margin: 0 0 .5rem; }
label { display: block; font-weight: 600; margin: .75rem 0 .25rem; }
input, textarea, select { width: 100%; min-height: 44px; padding: .6rem .75rem; border: 1px solid var(--border); border-radius: 8px; font: inherit; background: #fff; color: var(--text); }
button, .btn { display: inline-flex; align-items: center; justify-content: center; min-height: 44px; padding: .55rem 1rem; border-radius: 8px; border: 1px solid var(--accent); background: var(--accent); color: #fff; font: inherit; font-weight: 600; cursor: pointer; text-decoration: none; }
button.secondary, .btn.secondary { background: #fff; color: var(--accent); }
button:focus-visible, input:focus-visible, textarea:focus-visible, select:focus-visible, a:focus-visible { outline: 3px solid var(--accent); outline-offset: 2px; }
.pill { display: inline-block; padding: .15rem .55rem; border-radius: 999px; font-size: .85rem; background: #e8f2ee; color: var(--accent); }
.pill.warn { background: #fdecec; color: var(--danger); }
.actions { display: flex; flex-wrap: wrap; gap: .6rem; margin-top: .85rem; }
.alert { padding: .75rem 1rem; border-radius: 8px; margin-bottom: 1rem; background: #fdecec; color: var(--danger); border: 1px solid #f5c2c0; }
.ok { background: #e8f2ee; color: var(--accent); border-color: #b7d7cb; }
.muted { color: var(--muted); font-size: .92rem; }
.narrow { max-width: 40rem; }
.check { display: flex; align-items: center; gap: .5rem; min-height: 44px; }
.check input { width: 1.25rem; height: 1.25rem; min-height: 0; }
.log-list { display: grid; gap: .75rem; list-style: none; padding: 0; }

`

var (
	loginTmpl = template.Must(template.New("login").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Sign in — {{.Brand}}</title><style>` + baseCSS + `</style></head>
<body><a class="skip" href="#main">Skip to content</a>
<header><div class="bar"><span class="brand">{{.Brand}}</span></div></header>
<main id="main" style="max-width:460px">
  <section class="card">
    <h1>Sign in</h1>
    {{if .Error}}<p class="alert" role="alert">{{.Error}}</p>{{end}}
    <form method="post" action="/panel/login">
      <label for="token">Access token</label>
      <input id="token" name="token" type="password" autocomplete="current-password" required>
      <div class="actions"><button type="submit">Continue</button></div>
    </form>
  </section>
</main></body></html>`))

	dashTmpl = template.Must(template.New("dash").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Agents — {{.Brand}}</title><style>` + baseCSS + `</style></head>
<body><a class="skip" href="#main">Skip to content</a>
<header><div class="bar">
  <a class="brand" href="/panel">{{.Brand}}</a>
  <nav aria-label="Primary">
    <span class="pill{{if .GlobalPaused}} warn{{end}}">{{if .GlobalPaused}}Paused{{else}}Running{{end}}</span>
    <form method="post" action="/panel/logout" style="margin:0">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <button type="submit" class="secondary">Sign out</button>
    </form>
  </nav>
</div></header>
<main id="main">
  <h1>Agents</h1>
  {{if .CanOnboard}}<p><a class="btn" href="/panel/onboarding">Add agent</a></p>{{end}}
  {{if not .Agents}}<p class="muted">No agents configured.</p>{{end}}
  <div class="grid">
  {{range .Agents}}
    <article class="card">
      <h2>{{.Name}} <span class="muted">({{.ID}})</span></h2>
      <p class="muted">Plan: {{if .Plan}}{{.Plan}}{{else}}unset{{end}} · <span class="pill{{if .Paused}} warn{{end}}">{{if .Paused}}Paused{{else}}Active{{end}}</span></p>
      <div class="actions"><a class="btn" href="/panel/agents/{{.ID}}">Manage</a></div>
    </article>
  {{end}}
  </div>
</main></body></html>`))

	agentTmpl = template.Must(template.New("agent").Parse(`<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>{{.AgentID}} — {{.Brand}}</title><style>` + baseCSS + `</style></head>
<body><a class="skip" href="#main">Skip to content</a>
<header><div class="bar">
  <a class="brand" href="/panel">{{.Brand}}</a>
  <nav aria-label="Primary"><a class="btn secondary" href="/panel">All agents</a></nav>
</div></header>
<main id="main" style="max-width:780px">
  <h1>Agent: {{.AgentID}}</h1>
  {{if .Studio}}
  <nav class="actions" aria-label="Agent operations">
    <a class="btn secondary" href="/panel/agents/{{.AgentID}}/contacts">Contacts</a>
    <a class="btn secondary" href="/panel/agents/{{.AgentID}}/keys">Provider keys</a>
    <a class="btn secondary" href="/panel/agents/{{.AgentID}}/approvals">Approvals</a>
    <a class="btn secondary" href="/panel/agents/{{.AgentID}}/logs">Logs</a>
    {{if .CanOnboard}}<a class="btn secondary" href="/panel/agents/{{.AgentID}}/onboarding">Onboarding</a>{{end}}
  </nav>
  {{end}}
  {{if eq .Notice "reload-required"}}<p class="alert" role="status">Profile saved. The engine could not reload it.</p>
  {{else if .Notice}}<p class="alert ok" role="status">Updated ({{.Notice}}).</p>{{end}}
  <section class="card" style="margin-bottom:1rem">
    <h2>Service control</h2>
    <div class="actions">
      <form method="post" action="/panel/agents/{{.AgentID}}/pause"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit" class="secondary">Pause</button></form>
      <form method="post" action="/panel/agents/{{.AgentID}}/resume"><input type="hidden" name="csrf" value="{{.CSRF}}"><button type="submit">Resume</button></form>
    </div>
  </section>
  <section class="card">
    <h2>Business profile</h2>
    <form method="post" action="/panel/agents/{{.AgentID}}/business">
      <input type="hidden" name="csrf" value="{{.CSRF}}">
      <label for="name">Business name</label>
      <input id="name" name="name" value="{{.Business.Name}}" required>
      <label for="description">Description</label>
      <textarea id="description" name="description" rows="3">{{.Business.Description}}</textarea>
      <label for="address">Address</label>
      <input id="address" name="address" value="{{.Business.Address}}">
      <label for="phone">Phone</label>
      <input id="phone" name="phone" value="{{.Business.Phone}}">
      <label for="payment_methods">Payment methods</label>
      <input id="payment_methods" name="payment_methods" value="{{.Business.PaymentMethods}}">
      <label for="delivery_info">Delivery info</label>
      <textarea id="delivery_info" name="delivery_info" rows="2">{{.Business.DeliveryInfo}}</textarea>
      <label for="tone">Reply tone</label>
      <select id="tone" name="tone">
        {{range .Tones}}<option value="{{.}}"{{if eq . $.Business.Tone}} selected{{end}}>{{.}}</option>{{end}}
      </select>
      <div class="actions"><button type="submit">Save profile</button></div>
    </form>
  </section>
</main></body></html>`))
)

func (s *Server) accent() string {
	t := s.branding.PanelTheme()
	if t.AccentColor != "" {
		return t.AccentColor
	}
	return "#1f5f4a"
}

func (s *Server) renderLogin(w http.ResponseWriter, errMsg string) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = loginTmpl.Execute(w, loginData{
		Brand:  s.branding.BrandName(),
		Accent: s.accent(),
		Error:  errMsg,
	})
}

func (s *Server) renderDashboard(w http.ResponseWriter, d dashboardData) {
	d.Brand = s.branding.BrandName()
	d.Accent = s.accent()
	sort.Slice(d.Agents, func(i, j int) bool { return d.Agents[i].ID < d.Agents[j].ID })
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = dashTmpl.Execute(w, d)
}

func (s *Server) renderAgent(w http.ResponseWriter, d agentViewData) {
	d.Brand = s.branding.BrandName()
	d.Accent = s.accent()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_ = agentTmpl.Execute(w, d)
}
