package panel

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/admin"
)

type providerRow struct {
	Name       string `json:"provider"`
	Configured bool   `json:"configured"`
}

type keysView struct {
	// Managed is set when the provider manages the keys (a studio_hosted client).
	Managed   bool
	Providers []providerRow
	Refs      []string
	Error     string
}

var keyNotices = map[string]string{
	"saved":    "Key verified and saved.",
	"verified": "Key verified.",
	"removed":  "Key removed.",
}

func canUseKeys(se *sessionEntry) bool {
	return se.role == admin.RoleStudio || se.role == admin.RoleClient
}

func (s *Server) keysShell(se *sessionEntry, agent string, v *keysView) cfgPage {
	page := s.newPage(se, "Provider keys", "Verify, store or remove encrypted model provider keys.", agent, "agents", "keys")
	page.Keys = v
	return page
}

// loadKeys reads the key list. A client on a studio_hosted plan gets 403, which
// is the normal "the provider manages the keys" state, not an error.
func (s *Server) loadKeys(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string) (*keysView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/keys", nil)
	if code == http.StatusForbidden && se.role == admin.RoleClient {
		return &keysView{Managed: true}, true
	}
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var res struct {
		Keys      []string      `json:"keys"`
		Providers []providerRow `json:"providers"`
	}
	if json.Unmarshal(data, &res) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	v := &keysView{Refs: res.Keys}
	for _, p := range res.Providers {
		if ValidID(p.Name) {
			v.Providers = append(v.Providers, p)
		}
	}
	return v, true
}

func (s *Server) keysPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !canUseKeys(se) {
		http.Error(w, "Keys are not available for this role.", http.StatusForbidden)
		return
	}
	v, ok := s.loadKeys(w, r, se, agent)
	if !ok {
		return
	}
	page := s.keysShell(se, agent, v)
	page.Notice = keyNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, http.StatusOK, page)
}

func (s *Server) keysSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent, provider := r.PathValue("agent"), r.PostFormValue("provider")
	if !ValidID(agent) || !ValidID(provider) {
		http.Error(w, "Invalid action or missing confirmation.", http.StatusBadRequest)
		return
	}
	if !canUseKeys(se) {
		http.Error(w, "Keys are not available for this role.", http.StatusForbidden)
		return
	}
	base := "/v1/agents/" + agent + "/keys/" + provider
	var (
		code   int
		data   []byte
		notice string
	)
	switch r.PostFormValue("action") {
	case "save":
		key := strings.TrimSpace(r.PostFormValue("key"))
		if key == "" {
			s.keysFail(w, r, se, agent, http.StatusBadRequest, []byte(`{"error":"Enter the API key."}`))
			return
		}
		code, data = s.adminCall(r, se, http.MethodPut, base, map[string]string{"key": key})
		notice = "saved"
	case "verify":
		code, data = s.adminCall(r, se, http.MethodPost, base+"/verify", nil)
		notice = "verified"
	default:
		http.Error(w, "Invalid action or missing confirmation.", http.StatusBadRequest)
		return
	}
	if !okCode(code) {
		s.keysFail(w, r, se, agent, code, data)
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agent+"/keys?notice="+notice, http.StatusSeeOther)
}

// keysFail shows the page again with the API's reason. The key is never echoed.
func (s *Server) keysFail(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string, code int, data []byte) {
	v, ok := s.loadKeys(w, r, se, agent)
	if !ok {
		return
	}
	if !v.Managed {
		v.Error = failText(code, data)
	}
	s.renderCfg(w, failStatus(code), s.keysShell(se, agent, v))
}

func (s *Server) keyRemovePage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent, provider := r.PathValue("agent"), r.PathValue("provider")
	if !ValidID(agent) || !ValidID(provider) {
		http.NotFound(w, r)
		return
	}
	if !canUseKeys(se) {
		http.Error(w, "Keys are not available for this role.", http.StatusForbidden)
		return
	}
	v, ok := s.loadKeys(w, r, se, agent)
	if !ok {
		return
	}
	if v.Managed {
		s.renderCfg(w, http.StatusOK, s.keysShell(se, agent, v))
		return
	}
	page := s.newPage(se, "Remove key", "This cannot be undone.", agent, "agents", "keys")
	page.Confirm = &confirmView{
		Heading: "Remove the " + provider + " key?",
		Body:    "The stored key is deleted. Add it again to use this provider.",
		Action:  "/panel/agents/" + agent + "/keys/" + provider + "/remove",
		Label:   "Remove key",
		Cancel:  "/panel/agents/" + agent + "/keys",
	}
	s.renderCfg(w, http.StatusOK, page)
}

func (s *Server) keyRemoveSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent, provider := r.PathValue("agent"), r.PathValue("provider")
	if !ValidID(agent) || !ValidID(provider) {
		http.NotFound(w, r)
		return
	}
	if !canUseKeys(se) {
		http.Error(w, "Keys are not available for this role.", http.StatusForbidden)
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		http.Error(w, "Removing a key needs confirmation.", http.StatusBadRequest)
		return
	}
	code, data := s.adminCall(r, se, http.MethodDelete, "/v1/agents/"+agent+"/keys/"+provider, nil)
	if !okCode(code) {
		s.keysFail(w, r, se, agent, code, data)
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agent+"/keys?notice=removed", http.StatusSeeOther)
}

const keysTemplates = `
{{define "cfg-keys"}}{{with .Keys}}
{{if .Managed}}
<section class="cfg-section" aria-labelledby="keys-h">
  <h2 id="keys-h">Keys are managed by the provider</h2>
  <p>The provider of this plan supplies and manages the model keys. There is nothing to set up here.</p>
</section>
{{else}}
{{if .Error}}<p class="field-error" role="alert" id="keys-error">{{.Error}}</p>{{end}}
<section class="cfg-section" aria-labelledby="keys-h">
  <h2 id="keys-h">Providers</h2>
  <p class="hint">A key is verified with the provider before it is stored. Stored keys are never shown again.</p>
  {{if .Providers}}
  <ul class="rows">
    {{range .Providers}}
    <li class="row-item">
      <div class="row-head">
        <strong class="mono">{{.Name}}</strong>
        <span class="{{if .Configured}}state-ok{{else}}muted{{end}}">{{if .Configured}}Configured{{else}}Not configured{{end}}</span>
      </div>
      <form method="post" action="/panel/agents/{{$.AgentID}}/keys" class="row-form">
        <input type="hidden" name="csrf" value="{{$.CSRF}}">
        <input type="hidden" name="provider" value="{{.Name}}">
        <div class="grow">
          <label for="key-{{.Name}}">{{if .Configured}}New API key for {{.Name}}{{else}}API key for {{.Name}}{{end}}</label>
          <input id="key-{{.Name}}" name="key" type="password" autocomplete="new-password" autocapitalize="off" spellcheck="false">
        </div>
        <button type="submit" name="action" value="save">{{if .Configured}}Verify and replace{{else}}Verify and save{{end}}</button>
      </form>
      {{if .Configured}}
      <div class="actions">
        <form method="post" action="/panel/agents/{{$.AgentID}}/keys" class="plain-form">
          <input type="hidden" name="csrf" value="{{$.CSRF}}">
          <input type="hidden" name="provider" value="{{.Name}}">
          <button type="submit" name="action" value="verify" class="secondary" aria-label="Verify stored key for {{.Name}}">Verify stored key</button>
        </form>
        <a class="btn danger" href="/panel/agents/{{$.AgentID}}/keys/{{.Name}}/remove" aria-label="Remove key for {{.Name}}">Remove</a>
      </div>
      {{end}}
    </li>
    {{end}}
  </ul>
  {{else}}<p class="hint">The Admin API listed no providers.</p>{{end}}
</section>
{{if .Refs}}
<section class="cfg-section" aria-labelledby="refs-h">
  <h2 id="refs-h">Stored references</h2>
  <ul class="rows">{{range .Refs}}<li class="row-item"><span class="mono">{{.}}</span></li>{{end}}</ul>
</section>
{{end}}
{{end}}
{{end}}{{end}}
`
