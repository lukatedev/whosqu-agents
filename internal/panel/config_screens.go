package panel

import (
	"bytes"
	"encoding/json"
	"html/template"
	"net/http"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/admin"
)

// accountID is the accepted shape of a channel account in panel URLs and forms.
var accountID = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,64}$`)

const genericAPIFailure = "The Admin API could not complete the request."

// selOpt is one option of a select.
type selOpt struct {
	Value, Label string
	Selected     bool
}

// confirmView is the no-JS confirmation step before a destructive action.
type confirmView struct {
	Heading, Body, Action, Label, Cancel string
}

// cfgPage is the shared page model of the configuration screens. Exactly one
// screen pointer is set.
type cfgPage struct {
	brandTheme
	CSRF, AgentID, Title, Subtitle string
	ActiveNav, ActiveTab, Role     string
	Studio, CanOnboard             bool
	Refresh                        int
	Notice, Error                  string
	Policy                         *policyView
	WA                             *whatsAppView
	Devices                        *devicesView
	Keys                           *keysView
	Approvals                      *approvalsView
	Payments                       *paymentsView
	Simulate                       *simulateView
	Confirm                        *confirmView
}

func isUnscopedStudio(se *sessionEntry) bool {
	return se.role == admin.RoleStudio && se.scope == admin.ScopeUnscoped
}

func (s *Server) newPage(se *sessionEntry, title, subtitle, agent, nav, tab string) cfgPage {
	return cfgPage{
		brandTheme: s.theme(),
		CSRF:       se.csrf,
		AgentID:    agent,
		Title:      title,
		Subtitle:   subtitle,
		ActiveNav:  nav,
		ActiveTab:  tab,
		Role:       se.role,
		Studio:     se.role == admin.RoleStudio,
		CanOnboard: isUnscopedStudio(se),
	}
}

func (s *Server) renderCfg(w http.ResponseWriter, status int, p cfgPage) {
	var buf bytes.Buffer
	if err := cfgTmpl.ExecuteTemplate(&buf, "cfgpage", p); err != nil {
		http.Error(w, "render error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// adminCall calls the Admin API as the session. A transport failure is code 0.
func (s *Server) adminCall(r *http.Request, se *sessionEntry, method, path string, body any) (int, []byte) {
	code, data, err := s.callAdmin(r.Context(), se.cred(), method, path, body)
	if err != nil {
		return 0, nil
	}
	return code, data
}

func okCode(code int) bool { return code >= 200 && code < 300 }

// apiMessage extracts the Admin API's {"error": "..."} text, bounded.
func apiMessage(data []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(data, &e) != nil {
		return ""
	}
	msg := strings.TrimSpace(e.Error)
	if utf8.RuneCountInString(msg) > 300 {
		msg = string([]rune(msg)[:300])
	}
	return msg
}

// failText is the text shown for a refused call: the Admin API's own message
// (it is written for callers and never carries secrets), or a generic one.
func failText(code int, data []byte) string {
	if code >= 400 {
		if m := apiMessage(data); m != "" {
			return m
		}
	}
	return genericAPIFailure
}

// failStatus maps an Admin API failure to the status of the panel response.
func failStatus(code int) int {
	if code >= 400 && code < 500 {
		return code
	}
	return http.StatusBadGateway
}

func fmtTS(v string) string {
	if v == "" {
		return ""
	}
	t, err := time.Parse(time.RFC3339, v)
	if err != nil {
		return v
	}
	return t.UTC().Format("Jan 2, 2006 15:04 UTC")
}

// splitTS renders a formatted timestamp as non-wrapping date and time parts, so
// a narrow cell breaks between them and never inside either.
func splitTS(s string) template.HTML {
	f := strings.Fields(s)
	for i, w := range f {
		if i > 0 && strings.Contains(w, ":") {
			return template.HTML(`<span class="nw">` + template.HTMLEscapeString(strings.Join(f[:i], " ")) +
				`</span> <span class="nw">` + template.HTMLEscapeString(strings.Join(f[i:], " ")) + `</span>`)
		}
	}
	return template.HTML(template.HTMLEscapeString(s))
}

var cfgFuncs = template.FuncMap{"fmtTS": fmtTS, "join": strings.Join, "splitTS": splitTS}

var cfgTmpl = template.Must(template.New("cfg").Funcs(templateFuncs).Funcs(cfgFuncs).Parse(sharedPartials + cfgBase +
	policyTemplates + whatsAppTemplates + devicesTemplates + keysTemplates + approvalsTemplates + paymentsTemplates + simulateTemplates))

const cfgBase = `
{{define "confirm"}}{{with .Confirm}}
<section class="cfg-section" aria-labelledby="confirm-h">
  <h2 id="confirm-h">{{.Heading}}</h2>
  <p>{{.Body}}</p>
  <form method="post" action="{{.Action}}">
    <input type="hidden" name="csrf" value="{{$.CSRF}}">
    <input type="hidden" name="confirm" value="yes">
    <div class="actions">
      <button class="danger" type="submit">{{.Label}}</button>
      <a class="btn secondary" href="{{.Cancel}}">Cancel</a>
    </div>
  </form>
</section>
{{end}}{{end}}

{{define "cfgpage"}}<!doctype html>
<html lang="en"><head>
<meta charset="utf-8">
<meta name="viewport" content="width=device-width,initial-scale=1">
{{if .Refresh}}<meta http-equiv="refresh" content="{{.Refresh}}">{{end}}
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
        {{if not .AgentID}}<a class="btn secondary" href="/panel/agents">All agents</a>{{end}}
      </div>
    </div>
    {{if .AgentID}}{{template "agenttabs" .}}{{end}}
    {{if .Notice}}<p class="alert ok" role="status">{{.Notice}}</p>{{end}}
    {{if .Error}}<p class="alert" role="alert">{{.Error}}</p>{{end}}
    <div class="cfg">
      {{if .Policy}}{{template "cfg-policy" .}}
      {{else if .WA}}{{template "cfg-wa" .}}
      {{else if .Devices}}{{template "cfg-devices" .}}
      {{else if .Keys}}{{template "cfg-keys" .}}
      {{else if .Approvals}}{{template "cfg-approvals" .}}
      {{else if .Payments}}{{template "cfg-payments" .}}
      {{else if .Simulate}}{{template "cfg-simulate" .}}
      {{else if .Confirm}}{{template "confirm" .}}
      {{end}}
    </div>
  </main>
</div>
</body></html>
{{end}}
`
