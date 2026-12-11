package panel

import (
	"encoding/json"
	"net/http"

	"github.com/lukatedev/whosqu-agents/internal/admin"
)

type approvalsView struct {
	Items     []approvalView
	CanDecide bool
	Error     string
}

var approvalNotices = map[string]string{
	"approve": "Approval granted.",
	"deny":    "Approval denied.",
}

func canUseApprovals(se *sessionEntry) bool {
	return se.role == admin.RoleStudio || se.role == admin.RoleClient
}

func (s *Server) approvalsShell(se *sessionEntry, agent string, v *approvalsView) cfgPage {
	page := s.newPage(se, "Approvals", "Review pending human-in-the-loop tool requests.", agent, "agents", "approvals")
	page.Approvals = v
	return page
}

func (s *Server) loadApprovals(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string) (*approvalsView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/approvals", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var res struct {
		Approvals []approvalView `json:"approvals"`
	}
	if json.Unmarshal(data, &res) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	return &approvalsView{Items: res.Approvals, CanDecide: isUnscopedStudio(se)}, true
}

func (s *Server) approvalsPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !canUseApprovals(se) {
		http.Error(w, "Approvals are not available for this role.", http.StatusForbidden)
		return
	}
	v, ok := s.loadApprovals(w, r, se, agent)
	if !ok {
		return
	}
	page := s.approvalsShell(se, agent, v)
	page.Notice = approvalNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, http.StatusOK, page)
}

func (s *Server) approvalsSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent, id, action := r.PathValue("agent"), r.PostFormValue("id"), r.PostFormValue("action")
	if !ValidID(agent) || !operationID.MatchString(id) || (action != "approve" && action != "deny") {
		http.Error(w, "Invalid action or missing confirmation.", http.StatusBadRequest)
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "Only an unscoped studio token may decide approvals.", http.StatusForbidden)
		return
	}
	v, ok := s.loadApprovals(w, r, se, agent)
	if !ok {
		return
	}
	for _, a := range v.Items {
		if a.ID == id && a.Execution {
			v.Error = "Execution tools are decided only in the owner's direct chat."
			s.renderCfg(w, http.StatusForbidden, s.approvalsShell(se, agent, v))
			return
		}
	}
	code, data := s.adminCall(r, se, http.MethodPost, "/v1/agents/"+agent+"/approvals/"+id, map[string]bool{"approve": action == "approve"})
	if !okCode(code) {
		v.Error = failText(code, data)
		s.renderCfg(w, failStatus(code), s.approvalsShell(se, agent, v))
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agent+"/approvals?notice="+action, http.StatusSeeOther)
}

const approvalsTemplates = `
{{define "cfg-approvals"}}{{with .Approvals}}
<section class="cfg-section" aria-labelledby="appr-h">
  <h2 id="appr-h">Pending approvals</h2>
  {{if not .CanDecide}}<p class="hint">This token can view approvals but not decide them.</p>{{end}}
  {{if .Error}}<p class="field-error" role="alert" id="appr-error">{{.Error}}</p>{{end}}
  {{if .Items}}
  <table class="flat-table">
    <thead><tr><th scope="col">Tool</th><th scope="col">Summary</th><th scope="col">Profile</th><th scope="col">Channel</th><th scope="col">Expires</th><th scope="col">Decision</th></tr></thead>
    <tbody>
    {{range .Items}}
      <tr>
        <td data-label="Tool"><strong class="mono">{{.Tool}}</strong></td>
        <td data-label="Summary" class="wrap"><span class="mono">{{.Summary}}</span></td>
        <td data-label="Profile">{{if .Profile}}{{.Profile}}{{else}}—{{end}}</td>
        <td data-label="Channel">{{if .Channel}}{{.Channel}}{{else}}—{{end}}</td>
        <td data-label="Expires"><time datetime="{{.ExpiresAt.Format "2006-01-02T15:04:05Z07:00"}}">{{splitTS (.ExpiresAt.UTC.Format "Jan 2, 15:04 UTC")}}</time></td>
        <td data-label="Decision">
          {{if .Execution}}<span>Execution tool. Decided only in the owner's direct chat.</span>
          {{else if $.Approvals.CanDecide}}
          <form method="post" action="/panel/agents/{{$.AgentID}}/approvals" class="plain-form">
            <input type="hidden" name="csrf" value="{{$.CSRF}}">
            <input type="hidden" name="id" value="{{.ID}}">
            <div class="actions">
              <button type="submit" name="action" value="approve" aria-label="Approve {{.Tool}}">Approve</button>
              <button type="submit" name="action" value="deny" class="danger" aria-label="Deny {{.Tool}}">Deny</button>
            </div>
          </form>
          {{else}}<span class="muted">Read-only</span>{{end}}
        </td>
      </tr>
    {{end}}
    </tbody>
  </table>
  {{else}}<p class="hint">No pending approvals. Sensitive tool requests that need a person appear here.</p>{{end}}
</section>
{{end}}{{end}}
`
