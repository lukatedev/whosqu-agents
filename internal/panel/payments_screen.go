package panel

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
)

type paymentView struct {
	ID                  string `json:"id"`
	Priority            string `json:"priority"`
	Method              string `json:"method"`
	Amount              string `json:"amount"`
	Currency            string `json:"currency"`
	Reference           string `json:"reference"`
	PaidAt              string `json:"paid_at"`
	Profile             string `json:"profile"`
	ProofName           string `json:"proof_name"`
	ProofMIME           string `json:"proof_mime"`
	ConfirmationMatched bool   `json:"confirmation_matched"`
	CreatedAt           string `json:"created_at"`
}

type paymentsView struct {
	Items     []paymentView
	CanDecide bool
	Error     string
}

var paymentNotices = map[string]string{
	"confirmed": "Payment marked as confirmed.",
	"rejected":  "Payment marked as rejected.",
}

func (s *Server) paymentsShell(se *sessionEntry, agent string, v *paymentsView) cfgPage {
	page := s.newPage(se, "Payments", "Payment proofs waiting for a person. The engine never confirms a payment.", agent, "agents", "payments")
	page.Payments = v
	return page
}

func (s *Server) loadPayments(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string) (*paymentsView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/payments?status=pending", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var res struct {
		Payments []paymentView `json:"payments"`
	}
	if json.Unmarshal(data, &res) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	return &paymentsView{Items: res.Payments, CanDecide: isUnscopedStudio(se)}, true
}

func (s *Server) paymentsPage(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "Payments are not available for this role.", http.StatusForbidden)
		return
	}
	v, ok := s.loadPayments(w, r, se, agent)
	if !ok {
		return
	}
	page := s.paymentsShell(se, agent, v)
	page.Notice = paymentNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, http.StatusOK, page)
}

func (s *Server) paymentsSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent, id, decision := r.PathValue("agent"), r.PostFormValue("id"), r.PostFormValue("decision")
	note := strings.TrimSpace(r.PostFormValue("note"))
	if !ValidID(agent) || !operationID.MatchString(id) || (decision != "confirmed" && decision != "rejected") || len(note) > 500 {
		http.Error(w, "Invalid decision or missing confirmation.", http.StatusBadRequest)
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "Only an unscoped studio token may decide payments.", http.StatusForbidden)
		return
	}
	code, data := s.adminCall(r, se, http.MethodPost, "/v1/agents/"+agent+"/payments/"+url.PathEscape(id)+"/decision",
		map[string]string{"decision": decision, "note": note})
	if !okCode(code) {
		v, ok := s.loadPayments(w, r, se, agent)
		if !ok {
			return
		}
		v.Error = failText(code, data)
		s.renderCfg(w, failStatus(code), s.paymentsShell(se, agent, v))
		return
	}
	http.Redirect(w, r, "/panel/agents/"+agent+"/payments?notice="+decision, http.StatusSeeOther)
}

const paymentsTemplates = `
{{define "cfg-payments"}}{{with .Payments}}
<section class="cfg-section" aria-labelledby="pay-h">
  <h2 id="pay-h">Payments to review</h2>
  {{if not .CanDecide}}<p class="hint">This token can view payments but not decide them.</p>{{end}}
  {{if .Error}}<p class="field-error" role="alert" id="pay-error">{{.Error}}</p>{{end}}
  {{if .Items}}
  <table class="flat-table">
    <thead><tr><th scope="col">Priority</th><th scope="col">Amount</th><th scope="col">Method</th><th scope="col">Reference</th><th scope="col">Paid on</th><th scope="col">Proof</th><th scope="col">Decision</th></tr></thead>
    <tbody>
    {{range .Items}}
      <tr>
        <td data-label="Priority">{{if eq .Priority "high"}}<span class="pill warn">High: bank email matched</span>{{else}}<span class="pill neutral">Normal</span>{{end}}</td>
        <td data-label="Amount"><strong class="mono">{{.Amount}} {{.Currency}}</strong></td>
        <td data-label="Method">{{.Method}}</td>
        <td data-label="Reference" class="wrap"><span class="mono">{{if .Reference}}{{.Reference}}{{else}}—{{end}}</span></td>
        <td data-label="Paid on">{{splitTS (fmtTS .PaidAt)}}</td>
        <td data-label="Proof" class="wrap">{{if .ProofName}}{{.ProofName}}{{else}}Attachment{{end}} <span class="muted">{{.ProofMIME}}</span></td>
        <td data-label="Decision">
          {{if $.Payments.CanDecide}}
          <form method="post" action="/panel/agents/{{$.AgentID}}/payments" class="plain-form">
            <input type="hidden" name="csrf" value="{{$.CSRF}}">
            <input type="hidden" name="id" value="{{.ID}}">
            <label class="muted" for="note-{{.ID}}">Note (optional)</label>
            <input id="note-{{.ID}}" type="text" name="note" maxlength="500" autocomplete="off">
            <div class="actions">
              <button type="submit" name="decision" value="confirmed" aria-label="Confirm payment of {{.Amount}} {{.Currency}}">Confirm</button>
              <button type="submit" name="decision" value="rejected" class="danger" aria-label="Reject payment of {{.Amount}} {{.Currency}}">Reject</button>
            </div>
          </form>
          {{else}}<span class="muted">Read-only</span>{{end}}
        </td>
      </tr>
    {{end}}
    </tbody>
  </table>
  {{else}}<p class="hint">No payments waiting. Proofs the agent collects from customers appear here.</p>{{end}}
</section>
{{end}}{{end}}
`
