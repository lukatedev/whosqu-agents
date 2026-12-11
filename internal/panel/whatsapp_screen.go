package panel

import (
	"encoding/base64"
	"encoding/json"
	"html/template"
	"net/http"
	"net/url"
	"regexp"

	"rsc.io/qr"
)

var waChannelRef = regexp.MustCompile(`^[a-z0-9-]+:[A-Za-z0-9_.-]{1,64}$`)

type waAccount struct {
	Type     string `json:"type"`
	Account  string `json:"account"`
	Disabled bool   `json:"disabled"`
	Ref      string `json:"-"`
	CanLink  bool   `json:"-"`
}

// pairView is what the page shows of one pairing session. It never holds the
// raw QR text: only the rendered image.
type pairView struct {
	Account   string
	State     string // pending, paired, failed, expired, none
	Expires   string
	QRImg     template.URL
	HasQR     bool
	DrawError bool
}

type whatsAppView struct {
	Topologies []selOpt
	Outbound   []selOpt
	Takeover   []selOpt
	Accounts   []waAccount
	Pair       *pairView
	Error      string
}

var waTopologies = []selOpt{
	{Value: "", Label: "Not set"},
	{Value: "wabridge", Label: "wabridge: linked device"},
	{Value: "cloudapi", Label: "cloudapi: WhatsApp Cloud API"},
	{Value: "hybrid", Label: "hybrid: Cloud API and linked device"},
}

const pairRefreshSeconds = 3

// qrImage draws the pairing code server-side as a PNG data URL.
func qrImage(text string) (template.URL, error) {
	c, err := qr.Encode(text, qr.M)
	if err != nil {
		return "", err
	}
	c.Scale = 6
	return template.URL("data:image/png;base64," + base64.StdEncoding.EncodeToString(c.PNG())), nil
}

func withSelected(opts []selOpt, value string) []selOpt {
	out := make([]selOpt, len(opts))
	for i, o := range opts {
		o.Selected = o.Value == value
		out[i] = o
	}
	return out
}

func channelOptions(accounts []waAccount, value string) []selOpt {
	opts := []selOpt{{Value: "", Label: "None"}}
	for _, a := range accounts {
		opts = append(opts, selOpt{Value: a.Ref, Label: a.Type + " " + a.Account})
	}
	return withSelected(opts, value)
}

var waNotices = map[string]string{
	"saved":           "WhatsApp settings saved.",
	"reload-required": "WhatsApp settings saved. The engine could not reload them.",
}

// loadWhatsApp reads the topology and accounts. On failure it has answered.
func (s *Server) loadWhatsApp(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string) (*whatsAppView, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/whatsapp", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, false
	}
	var cfg struct {
		Topology string      `json:"topology"`
		Outbound string      `json:"agent_outbound_channel"`
		Takeover string      `json:"human_takeover_channel"`
		Accounts []waAccount `json:"accounts"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, false
	}
	for i := range cfg.Accounts {
		a := &cfg.Accounts[i]
		a.Ref = a.Type + ":" + a.Account
		a.CanLink = a.Type == "wa-bridge" && !a.Disabled && accountID.MatchString(a.Account)
	}
	return &whatsAppView{
		Topologies: withSelected(waTopologies, cfg.Topology),
		Outbound:   channelOptions(cfg.Accounts, cfg.Outbound),
		Takeover:   channelOptions(cfg.Accounts, cfg.Takeover),
		Accounts:   cfg.Accounts,
	}, true
}

func (s *Server) whatsAppShell(se *sessionEntry, agent string, v *whatsAppView) cfgPage {
	page := s.newPage(se, "WhatsApp", "Topology, accounts and linked devices.", agent, "agents", "whatsapp")
	page.WA = v
	if v.Pair != nil && v.Pair.State == "pending" {
		page.Refresh = pairRefreshSeconds
	}
	return page
}

func (s *Server) whatsAppPage(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "WhatsApp settings require an unscoped studio token.", http.StatusForbidden)
		return
	}
	v, ok := s.loadWhatsApp(w, r, se, agent)
	if !ok {
		return
	}
	if acct := r.URL.Query().Get("pair"); accountID.MatchString(acct) {
		for _, a := range v.Accounts {
			if a.CanLink && a.Account == acct {
				v.Pair = s.pairState(r, se, agent, acct)
			}
		}
	}
	page := s.whatsAppShell(se, agent, v)
	page.Notice = waNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, http.StatusOK, page)
}

// pairState reads one pairing session and draws its code. The raw code goes no
// further than the image.
func (s *Server) pairState(r *http.Request, se *sessionEntry, agent, account string) *pairView {
	pv := &pairView{Account: account, State: "none"}
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/channels/wa-bridge/"+url.PathEscape(account)+"/pair", nil)
	if !okCode(code) {
		return pv
	}
	var res struct {
		State     string `json:"state"`
		QR        string `json:"qr"`
		ExpiresAt string `json:"expires_at"`
	}
	if json.Unmarshal(data, &res) != nil {
		return pv
	}
	switch res.State {
	case "pending", "paired", "failed", "expired":
		pv.State = res.State
	}
	pv.Expires = fmtTS(res.ExpiresAt)
	if pv.State == "pending" && res.QR != "" {
		if img, err := qrImage(res.QR); err == nil {
			pv.QRImg, pv.HasQR = img, true
		} else {
			pv.DrawError = true
		}
	}
	return pv
}

func (s *Server) whatsAppSubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent := r.PathValue("agent")
	if !ValidID(agent) {
		http.NotFound(w, r)
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "WhatsApp settings require an unscoped studio token.", http.StatusForbidden)
		return
	}
	switch r.PostFormValue("action") {
	case "save":
		s.whatsAppSave(w, r, se, agent)
	case "pair":
		account := r.PostFormValue("account")
		if !accountID.MatchString(account) {
			http.Error(w, "Invalid account.", http.StatusBadRequest)
			return
		}
		code, data := s.adminCall(r, se, http.MethodPost, "/v1/agents/"+agent+"/channels/wa-bridge/"+url.PathEscape(account)+"/pair", nil)
		if okCode(code) {
			http.Redirect(w, r, "/panel/agents/"+agent+"/whatsapp?pair="+url.QueryEscape(account), http.StatusSeeOther)
			return
		}
		s.whatsAppFail(w, r, se, agent, code, data)
	default:
		http.Error(w, "Invalid action.", http.StatusBadRequest)
	}
}

func (s *Server) whatsAppSave(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string) {
	topology := r.PostFormValue("topology")
	out, take := r.PostFormValue("agent_outbound_channel"), r.PostFormValue("human_takeover_channel")
	valid := false
	for _, o := range waTopologies {
		valid = valid || o.Value == topology
	}
	for _, ref := range []string{out, take} {
		valid = valid && (ref == "" || waChannelRef.MatchString(ref))
	}
	if !valid {
		http.Error(w, "Invalid topology or channel.", http.StatusBadRequest)
		return
	}
	body := map[string]string{"topology": topology, "agent_outbound_channel": out, "human_takeover_channel": take}
	code, data := s.adminCall(r, se, http.MethodPut, "/v1/agents/"+agent+"/whatsapp", body)
	if okCode(code) {
		notice := "saved"
		var res struct {
			ReloadError string `json:"reload_error"`
		}
		if json.Unmarshal(data, &res) == nil && res.ReloadError != "" {
			notice = "reload-required"
		}
		http.Redirect(w, r, "/panel/agents/"+agent+"/whatsapp?notice="+notice, http.StatusSeeOther)
		return
	}
	v, ok := s.loadWhatsApp(w, r, se, agent)
	if !ok {
		return
	}
	v.Topologies = withSelected(waTopologies, topology)
	v.Outbound = withSelected(v.Outbound, out)
	v.Takeover = withSelected(v.Takeover, take)
	v.Error = failText(code, data)
	s.renderCfg(w, failStatus(code), s.whatsAppShell(se, agent, v))
}

func (s *Server) whatsAppFail(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent string, code int, data []byte) {
	if code == http.StatusNotFound {
		http.NotFound(w, r)
		return
	}
	v, ok := s.loadWhatsApp(w, r, se, agent)
	if !ok {
		return
	}
	page := s.whatsAppShell(se, agent, v)
	page.Error = failText(code, data)
	s.renderCfg(w, failStatus(code), page)
}

const whatsAppTemplates = `
{{define "cfg-wa"}}{{with .WA}}
{{with .Pair}}
<section class="cfg-section" aria-labelledby="pair-h">
  <h2 id="pair-h">Link device: <span class="mono">{{.Account}}</span></h2>
  {{if eq .State "pending"}}
    {{if .HasQR}}
    <img class="qr" src="{{.QRImg}}" alt="Pairing code for account {{.Account}}. Scan it with WhatsApp on the phone." width="296" height="296">
    <p>On the phone, open WhatsApp, then Linked devices, then Link a device, and scan the code.</p>
    {{else if .DrawError}}
    <p class="state-bad">The code could not be drawn. Start again.</p>
    {{else}}
    <p>Waiting for the code.</p>
    {{end}}
    <p class="hint">Pairing is active{{if .Expires}} until {{.Expires}}{{end}}. This page reloads every 3 seconds.</p>
  {{else if eq .State "paired"}}
    <p class="state-ok">Device linked.</p>
  {{else if eq .State "expired"}}
    <p class="state-warn">The code expired{{if .Expires}} at {{.Expires}}{{end}}. Start again to get a new one.</p>
  {{else if eq .State "failed"}}
    <p class="state-bad">Pairing failed. Start again.</p>
  {{else}}
    <p class="hint">No pairing is running for this account.</p>
  {{end}}
  {{if ne .State "pending"}}
  <form method="post" action="/panel/agents/{{$.AgentID}}/whatsapp">
    <input type="hidden" name="csrf" value="{{$.CSRF}}">
    <input type="hidden" name="action" value="pair">
    <input type="hidden" name="account" value="{{.Account}}">
    <div class="actions"><button type="submit">{{if eq .State "paired"}}Link again{{else}}Start pairing{{end}}</button></div>
  </form>
  {{end}}
</section>
{{end}}
<section class="cfg-section" aria-labelledby="wa-topo-h">
  <h2 id="wa-topo-h">Topology</h2>
  <p class="hint">wabridge uses a linked device. cloudapi uses the WhatsApp Cloud API. hybrid needs one account of each, one for the agent and one for people taking over.</p>
  <form method="post" action="/panel/agents/{{$.AgentID}}/whatsapp">
    <input type="hidden" name="csrf" value="{{$.CSRF}}">
    <input type="hidden" name="action" value="save">
    <label for="wa-topology">Topology</label>
    <select id="wa-topology" name="topology">{{range .Topologies}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    <label for="wa-out">Agent outbound channel</label>
    <select id="wa-out" name="agent_outbound_channel"{{if .Error}} aria-describedby="wa-error"{{end}}>{{range .Outbound}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    <label for="wa-take">Human takeover channel</label>
    <select id="wa-take" name="human_takeover_channel"{{if .Error}} aria-describedby="wa-error"{{end}}>{{range .Takeover}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    {{if .Error}}<p id="wa-error" class="field-error" role="alert">{{.Error}}</p>{{end}}
    <div class="actions"><button type="submit">Save topology</button></div>
  </form>
</section>
<section class="cfg-section" aria-labelledby="wa-acc-h">
  <h2 id="wa-acc-h">Accounts</h2>
  {{if .Accounts}}
  <table class="flat-table">
    <thead><tr><th scope="col">Type</th><th scope="col">Account</th><th scope="col">Status</th><th scope="col">Linked device</th></tr></thead>
    <tbody>
    {{range .Accounts}}
      <tr>
        <td data-label="Type">{{.Type}}</td>
        <td data-label="Account"><span class="mono">{{.Account}}</span></td>
        <td data-label="Status">{{if .Disabled}}Disabled{{else}}Enabled{{end}}</td>
        <td data-label="Linked device">
          {{if .CanLink}}
          <form method="post" action="/panel/agents/{{$.AgentID}}/whatsapp" class="plain-form">
            <input type="hidden" name="csrf" value="{{$.CSRF}}">
            <input type="hidden" name="action" value="pair">
            <input type="hidden" name="account" value="{{.Account}}">
            <button type="submit" class="secondary" aria-label="Link device for account {{.Account}}">Link device</button>
          </form>
          {{else}}<span class="muted">Not applicable</span>{{end}}
        </td>
      </tr>
    {{end}}
    </tbody>
  </table>
  {{else}}<p class="hint">No WhatsApp accounts are configured for this agent.</p>{{end}}
</section>
{{end}}{{end}}
`
