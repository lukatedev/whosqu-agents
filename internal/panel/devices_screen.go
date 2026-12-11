package panel

import (
	"encoding/json"
	"net/http"
	"sort"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/admin"
)

type deviceRow struct {
	ID, Name, Role, Agent, Created, LastSeen, Push string
	Scopes                                         string
	Revoked                                        bool
}

type scopeChoice struct {
	Value, Label, Help string
	Checked            bool
}

// issuedCode is the one-time result of creating a pairing code. It lives only
// in the response that creates it.
type issuedCode struct {
	Code, Expires, Role, Agent, Scopes string
}

type devicesView struct {
	Rows      []deviceRow
	CanCreate bool
	Roles     []selOpt
	Agents    []selOpt
	Scopes    []scopeChoice
	Issued    *issuedCode
	FormError string
}

var deviceScopeChoices = []scopeChoice{
	{Value: "events", Label: "Events", Help: "Receive new messages and approvals as they happen.", Checked: true},
	{Value: "read", Label: "Read", Help: "View agents, usage, reports, approvals and conversations.", Checked: true},
	{Value: "handoff", Label: "Handoff", Help: "Take over a conversation and reply as a person.", Checked: true},
	{Value: "approvals", Label: "Approvals", Help: "Approve or deny pending tool requests."},
	{Value: "push", Label: "Push", Help: "Register or remove push notifications for the device.", Checked: true},
	{Value: "write", Label: "Write", Help: "Change configuration and anything not listed above. The broadest scope."},
}

var deviceRoles = []selOpt{
	{Value: "studio", Label: "studio: manages agents"},
	{Value: "client", Label: "client: sees only its own agent"},
}

var deviceNotices = map[string]string{"revoked": "Device revoked."}

func canUseDevices(se *sessionEntry) bool {
	return se.role == admin.RoleStudio || se.role == admin.RoleClient
}

func (s *Server) devicesShell(se *sessionEntry, v *devicesView) cfgPage {
	page := s.newPage(se, "Devices", "Phones and apps paired with this panel's Admin API.", "", "devices", "")
	page.Devices = v
	return page
}

// loadDevices lists the devices the token may see. On failure it has answered.
func (s *Server) loadDevices(w http.ResponseWriter, r *http.Request, se *sessionEntry) (*devicesView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/devices", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var list struct {
		Devices []struct {
			ID        string   `json:"id"`
			Name      string   `json:"name"`
			Role      string   `json:"role"`
			TenantID  string   `json:"tenant_id"`
			Scopes    []string `json:"scopes"`
			CreatedAt string   `json:"created_at"`
			LastSeen  string   `json:"last_seen"`
			RevokedAt string   `json:"revoked_at"`
			Push      *struct {
				Kind string `json:"kind"`
				Host string `json:"host"`
			} `json:"push"`
		} `json:"devices"`
	}
	if json.Unmarshal(data, &list) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	v := &devicesView{CanCreate: isUnscopedStudio(se)}
	for _, d := range list.Devices {
		row := deviceRow{
			ID: d.ID, Name: d.Name, Role: d.Role, Agent: d.TenantID,
			Created: fmtTS(d.CreatedAt), LastSeen: fmtTS(d.LastSeen),
			Scopes: strings.Join(d.Scopes, ", "), Revoked: d.RevokedAt != "",
			Push: "None",
		}
		if row.Agent == "" {
			row.Agent = "All agents"
		}
		if row.LastSeen == "" {
			row.LastSeen = "Never"
		}
		if d.Push != nil {
			row.Push = strings.TrimSpace(d.Push.Kind + " " + d.Push.Host)
		}
		v.Rows = append(v.Rows, row)
	}
	if v.CanCreate {
		v.Roles = withSelected(deviceRoles, "studio")
		v.Scopes = append([]scopeChoice(nil), deviceScopeChoices...)
		v.Agents = []selOpt{{Value: "", Label: "All agents (studio only)", Selected: true}}
		if _, rows, err := s.fetchStatus(r.Context(), se.cred()); err == nil {
			ids := make([]string, 0, len(rows))
			for _, a := range rows {
				ids = append(ids, a.ID)
			}
			sort.Strings(ids)
			for _, id := range ids {
				v.Agents = append(v.Agents, selOpt{Value: id, Label: id})
			}
		}
	}
	return v, true
}

func (s *Server) devicesPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	if !canUseDevices(se) {
		http.Error(w, "Devices are not available for this role.", http.StatusForbidden)
		return
	}
	v, ok := s.loadDevices(w, r, se)
	if !ok {
		return
	}
	page := s.devicesShell(se, v)
	page.Notice = deviceNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, http.StatusOK, page)
}

// devicesSubmit creates a pairing code. The code is returned in this response
// only: never redirected, never in a URL, cookie or session.
func (s *Server) devicesSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "Pairing codes require an unscoped studio token.", http.StatusForbidden)
		return
	}
	if r.PostFormValue("action") != "newcode" {
		http.Error(w, "Invalid action.", http.StatusBadRequest)
		return
	}
	role, agent := r.PostFormValue("role"), r.PostFormValue("agent")
	scopes := r.PostForm["scopes"]
	validRole := role == admin.RoleStudio || role == admin.RoleClient
	validScopes := len(scopes) > 0
	for _, sc := range scopes {
		known := false
		for _, c := range deviceScopeChoices {
			known = known || c.Value == sc
		}
		validScopes = validScopes && known
	}
	if !validRole || (agent != "" && !ValidID(agent)) || !validScopes {
		http.Error(w, "Invalid role, agent or scopes.", http.StatusBadRequest)
		return
	}
	v, ok := s.loadDevices(w, r, se)
	if !ok {
		return
	}
	v.Roles = withSelected(deviceRoles, role)
	for i := range v.Agents {
		v.Agents[i].Selected = v.Agents[i].Value == agent
	}
	for i := range v.Scopes {
		v.Scopes[i].Checked = false
		for _, sc := range scopes {
			v.Scopes[i].Checked = v.Scopes[i].Checked || sc == v.Scopes[i].Value
		}
	}
	page := s.devicesShell(se, v)
	body := map[string]any{"role": role, "tenant_id": agent, "scopes": scopes}
	code, data := s.adminCall(r, se, http.MethodPost, "/v1/devices/codes", body)
	if !okCode(code) {
		v.FormError = failText(code, data)
		s.renderCfg(w, failStatus(code), page)
		return
	}
	var res struct {
		Code      string   `json:"code"`
		ExpiresAt string   `json:"expires_at"`
		Role      string   `json:"role"`
		TenantID  string   `json:"tenant_id"`
		Scopes    []string `json:"scopes"`
	}
	if json.Unmarshal(data, &res) != nil || res.Code == "" {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return
	}
	issued := &issuedCode{Code: res.Code, Expires: fmtTS(res.ExpiresAt), Role: res.Role, Agent: res.TenantID, Scopes: strings.Join(res.Scopes, ", ")}
	if issued.Agent == "" {
		issued.Agent = "All agents"
	}
	v.Issued = issued
	w.Header().Set("Cache-Control", "no-store")
	s.renderCfg(w, http.StatusOK, page)
}

// deviceByID finds one device the token may see.
func (s *Server) deviceByID(w http.ResponseWriter, r *http.Request, se *sessionEntry, id string) (deviceRow, bool) {
	v, ok := s.loadDevices(w, r, se)
	if !ok {
		return deviceRow{}, false
	}
	for _, d := range v.Rows {
		if d.ID == id {
			return d, true
		}
	}
	http.NotFound(w, r)
	return deviceRow{}, false
}

func (s *Server) deviceRevokePage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	id := r.PathValue("id")
	if !operationID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if !canUseDevices(se) {
		http.Error(w, "Devices are not available for this role.", http.StatusForbidden)
		return
	}
	d, ok := s.deviceByID(w, r, se, id)
	if !ok {
		return
	}
	page := s.newPage(se, "Revoke device", "This cannot be undone.", "", "devices", "")
	page.Confirm = &confirmView{
		Heading: "Revoke " + d.Name + "?",
		Body:    "The device loses access to the Admin API immediately. To use it again, pair it with a new code.",
		Action:  "/panel/devices/" + id + "/revoke",
		Label:   "Revoke device",
		Cancel:  "/panel/devices",
	}
	s.renderCfg(w, http.StatusOK, page)
}

func (s *Server) deviceRevokeSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	id := r.PathValue("id")
	if !operationID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if !canUseDevices(se) {
		http.Error(w, "Devices are not available for this role.", http.StatusForbidden)
		return
	}
	if r.PostFormValue("confirm") != "yes" {
		http.Error(w, "Revoking needs confirmation.", http.StatusBadRequest)
		return
	}
	code, data := s.adminCall(r, se, http.MethodDelete, "/v1/devices/"+id, nil)
	if code == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	if !okCode(code) {
		http.Error(w, failText(code, data), failStatus(code))
		return
	}
	http.Redirect(w, r, "/panel/devices?notice=revoked", http.StatusSeeOther)
}

const devicesTemplates = `
{{define "cfg-devices"}}{{with .Devices}}
{{with .Issued}}
<section class="cfg-section" aria-labelledby="code-h">
  <h2 id="code-h">New pairing code</h2>
  <p class="hint">Shown once. Enter it in the device app before it expires. Leaving this page discards it.</p>
  <p class="pairing-code" role="status"><code>{{.Code}}</code></p>
  <dl class="result">
    <div><dt>Expires</dt><dd>{{.Expires}}</dd></div>
    <div><dt>Role</dt><dd>{{.Role}}</dd></div>
    <div><dt>Agent</dt><dd>{{.Agent}}</dd></div>
    <div><dt>Scopes</dt><dd>{{.Scopes}}</dd></div>
  </dl>
</section>
{{end}}
<section class="cfg-section" aria-labelledby="dev-h">
  <h2 id="dev-h">Paired devices</h2>
  {{if .Rows}}
  <table class="flat-table">
    <thead><tr><th scope="col">Name</th><th scope="col">Role</th><th scope="col">Agent</th><th scope="col">Scopes</th><th scope="col">Created</th><th scope="col">Last seen</th><th scope="col">Push</th><th scope="col">Action</th></tr></thead>
    <tbody>
    {{range .Rows}}
      <tr>
        <td data-label="Name"><strong>{{.Name}}</strong></td>
        <td data-label="Role">{{.Role}}</td>
        <td data-label="Agent">{{.Agent}}</td>
        <td data-label="Scopes">{{.Scopes}}</td>
        <td data-label="Created">{{splitTS .Created}}</td>
        <td data-label="Last seen">{{splitTS .LastSeen}}</td>
        <td data-label="Push" class="wrap">{{.Push}}</td>
        <td data-label="Action">{{if .Revoked}}<span class="muted">Revoked</span>{{else}}<a class="btn danger sm" href="/panel/devices/{{.ID}}/revoke" aria-label="Revoke {{.Name}}">Revoke</a>{{end}}</td>
      </tr>
    {{end}}
    </tbody>
  </table>
  {{else}}<p class="hint">No devices are paired.</p>{{end}}
</section>
{{if .CanCreate}}
<section class="cfg-section" aria-labelledby="newcode-h">
  <h2 id="newcode-h">New pairing code</h2>
  <p class="hint">The code is shown only in the page that follows, with its expiry.</p>
  <form method="post" action="/panel/devices"{{if .FormError}} aria-describedby="code-error"{{end}}>
    <input type="hidden" name="csrf" value="{{$.CSRF}}">
    <input type="hidden" name="action" value="newcode">
    <label for="code-role">Role</label>
    <select id="code-role" name="role">{{range .Roles}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    <label for="code-agent">Agent</label>
    <select id="code-agent" name="agent">{{range .Agents}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    <p class="hint">A client device needs an agent.</p>
    <fieldset class="scopes">
      <legend>Scopes</legend>
      {{range .Scopes}}
      <label class="check"><input type="checkbox" name="scopes" value="{{.Value}}"{{if .Checked}} checked{{end}}> <span><strong>{{.Label}}</strong><br><span class="hint">{{.Help}}</span></span></label>
      {{end}}
    </fieldset>
    {{if .FormError}}<p id="code-error" class="field-error" role="alert">{{.FormError}}</p>{{end}}
    <div class="actions"><button type="submit">Create pairing code</button></div>
  </form>
</section>
{{end}}
{{end}}{{end}}
`
