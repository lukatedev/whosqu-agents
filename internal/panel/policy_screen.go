package panel

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"

	"go.yaml.in/yaml/v3"
)

// rawBody is sent to the Admin API byte for byte (the policy PUT takes the
// spec itself as its body, not a JSON envelope).
type rawBody []byte

type simResult struct {
	Decision, Reason, Rule string
	ToolKnown              bool
}

type policyView struct {
	Profiles   []string
	Profile    string
	Exists     bool
	Text       string
	Error      string // shown next to the editor
	SimTool    string
	SimArgs    string
	SimError   string
	SimTainted bool
	Trusts     []selOpt
	Result     *simResult
}

var policyTrusts = []selOpt{
	{Value: "", Label: "Profile maximum"},
	{Value: "untrusted", Label: "untrusted"},
	{Value: "customer", Label: "customer"},
	{Value: "staff", Label: "staff"},
	{Value: "owner", Label: "owner"},
	{Value: "system", Label: "system"},
}

func trustOptions(selected string) []selOpt {
	out := make([]selOpt, len(policyTrusts))
	for i, o := range policyTrusts {
		o.Selected = o.Value == selected
		out[i] = o
	}
	return out
}

var policyNotices = map[string]string{
	"saved":           "Policy saved.",
	"reload-required": "Policy saved. The engine could not reload it.",
}

// ruleNote says which part of the evaluation produced the reason. It only
// restates codes the policy engine defines.
func ruleNote(reason string) string {
	switch {
	case reason == "policy.default":
		return "No rule for this tool matched. The default decision applied."
	case reason == "policy.tool_rule":
		return "The rule for this tool matched."
	case reason == "policy.not_allowlisted":
		return "The tool is not in the profile's tool list."
	case reason == "policy.invalid_spec":
		return "A rule has an invalid decision."
	case reason == "policy.bad_args":
		return "The arguments were refused."
	case reason == "taint.requires_hitl":
		return "Rule-of-Two: a tainted turn needs human approval for this tool."
	case strings.HasPrefix(reason, "exec."):
		return "The exec rule of this tool refused the command."
	case strings.HasPrefix(reason, "path."):
		return "The path rule of this tool refused the path."
	case strings.HasPrefix(reason, "egress."):
		return "The egress rule of this tool refused the destination."
	case strings.HasPrefix(reason, "quota."):
		return "A quota of this tool applied."
	}
	return "The matching tool rule set this reason."
}

func (s *Server) policyPage(w http.ResponseWriter, r *http.Request) {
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
		http.Error(w, "Policy requires an unscoped studio token.", http.StatusForbidden)
		return
	}
	pv, status, ok := s.loadPolicyView(w, r, se, agent, r.URL.Query().Get("profile"))
	if !ok {
		return
	}
	page := s.policyShell(se, agent, pv)
	page.Notice = policyNotices[r.URL.Query().Get("notice")]
	s.renderCfg(w, status, page)
}

func (s *Server) policyShell(se *sessionEntry, agent string, pv *policyView) cfgPage {
	page := s.newPage(se, "Policy", "Rules for each tool a profile may call.", agent, "agents", "policy")
	page.Policy = pv
	return page
}

// loadPolicyView reads the profile list and the stored policy. On failure it
// has already answered.
func (s *Server) loadPolicyView(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent, want string) (*policyView, int, bool) {
	code, data := s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/profiles", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, 0, false
	}
	var pl struct {
		Profiles []struct {
			ID string `json:"id"`
		} `json:"profiles"`
	}
	if json.Unmarshal(data, &pl) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, 0, false
	}
	pv := &policyView{Trusts: trustOptions("")}
	for _, p := range pl.Profiles {
		if ValidID(p.ID) {
			pv.Profiles = append(pv.Profiles, p.ID)
		}
	}
	switch {
	case want == "" && len(pv.Profiles) > 0:
		pv.Profile = pv.Profiles[0]
	case want != "":
		found := false
		for _, p := range pv.Profiles {
			found = found || p == want
		}
		if !found {
			http.Error(w, "Profile not found.", http.StatusNotFound)
			return nil, 0, false
		}
		pv.Profile = want
	}
	if pv.Profile == "" {
		return pv, http.StatusOK, true
	}
	code, data = s.adminCall(r, se, http.MethodGet, "/v1/agents/"+agent+"/profiles/"+pv.Profile+"/policy", nil)
	if !okCode(code) {
		panelAPIOK(w, code, nil)
		return nil, 0, false
	}
	var pol struct {
		Exists bool   `json:"exists"`
		YAML   string `json:"yaml"`
	}
	if json.Unmarshal(data, &pol) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return nil, 0, false
	}
	pv.Exists, pv.Text = pol.Exists, pol.YAML
	return pv, http.StatusOK, true
}

func (s *Server) policySubmit(w http.ResponseWriter, r *http.Request) {
	se, ok := s.requireSession(w, r)
	if !ok || !s.verifyPOST(w, r, se) {
		return
	}
	agent := r.PathValue("agent")
	profile := r.PostFormValue("profile")
	if !ValidID(agent) || !ValidID(profile) {
		http.NotFound(w, r)
		return
	}
	if !isUnscopedStudio(se) {
		http.Error(w, "Policy requires an unscoped studio token.", http.StatusForbidden)
		return
	}
	text := r.PostFormValue("spec")
	base := "/v1/agents/" + agent + "/profiles/" + profile + "/policy"
	switch r.PostFormValue("action") {
	case "save":
		code, data := s.adminCall(r, se, http.MethodPut, base, rawBody(text))
		if okCode(code) {
			notice := "saved"
			var res struct {
				ReloadError string `json:"reload_error"`
			}
			if json.Unmarshal(data, &res) == nil && res.ReloadError != "" {
				notice = "reload-required"
			}
			http.Redirect(w, r, "/panel/agents/"+agent+"/policy?profile="+url.QueryEscape(profile)+"&notice="+notice, http.StatusSeeOther)
			return
		}
		if code == http.StatusNotFound {
			http.NotFound(w, r)
			return
		}
		pv, _, ok := s.loadPolicyView(w, r, se, agent, profile)
		if !ok {
			return
		}
		pv.Text = text
		pv.Error = failText(code, data)
		s.fillSim(r, pv)
		s.renderCfg(w, failStatus(code), s.policyShell(se, agent, pv))
	case "simulate":
		s.policySimulate(w, r, se, agent, profile, text, base)
	default:
		http.Error(w, "Invalid action.", http.StatusBadRequest)
	}
}

// fillSim copies the simulator inputs back into the view so nothing typed is lost.
func (s *Server) fillSim(r *http.Request, pv *policyView) {
	pv.SimTool = r.PostFormValue("tool")
	pv.SimArgs = r.PostFormValue("args")
	pv.SimTainted = r.PostFormValue("tainted") == "yes"
	pv.Trusts = trustOptions(r.PostFormValue("trust"))
}

type simulateBody struct {
	Tool    string          `json:"tool"`
	Args    map[string]any  `json:"args,omitempty"`
	Tainted bool            `json:"tainted"`
	Trust   string          `json:"trust,omitempty"`
	Spec    json.RawMessage `json:"spec,omitempty"`
}

// specAsJSON turns the editor text (YAML or JSON) into the JSON document the
// simulate endpoint takes. Blank text means "the stored policy".
func specAsJSON(text string) (json.RawMessage, error) {
	if strings.TrimSpace(text) == "" {
		return nil, nil
	}
	var doc any
	if err := yaml.Unmarshal([]byte(text), &doc); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		return nil, err
	}
	return raw, nil
}

func (s *Server) policySimulate(w http.ResponseWriter, r *http.Request, se *sessionEntry, agent, profile, text, base string) {
	pv, _, ok := s.loadPolicyView(w, r, se, agent, profile)
	if !ok {
		return
	}
	pv.Text = text
	s.fillSim(r, pv)
	page := s.policyShell(se, agent, pv)
	fail := func(status int) { s.renderCfg(w, status, page) }

	tool := strings.TrimSpace(r.PostFormValue("tool"))
	if tool == "" || len(tool) > 128 {
		pv.SimError = "Enter a tool name of up to 128 characters."
		fail(http.StatusBadRequest)
		return
	}
	body := simulateBody{Tool: tool, Tainted: pv.SimTainted}
	if a := strings.TrimSpace(pv.SimArgs); a != "" {
		if json.Unmarshal([]byte(a), &body.Args) != nil || body.Args == nil {
			pv.SimError = "Arguments must be a JSON object, for example {\"path\": \"notes.txt\"}."
			fail(http.StatusBadRequest)
			return
		}
	}
	trust := r.PostFormValue("trust")
	valid := false
	for _, o := range policyTrusts {
		valid = valid || o.Value == trust
	}
	if !valid {
		pv.SimError = "Choose a trust level from the list."
		fail(http.StatusBadRequest)
		return
	}
	body.Trust = trust
	spec, err := specAsJSON(text)
	if err != nil {
		pv.Error = "The spec is not valid YAML or JSON: " + err.Error()
		fail(http.StatusBadRequest)
		return
	}
	body.Spec = spec
	code, data := s.adminCall(r, se, http.MethodPost, base+"/simulate", body)
	if !okCode(code) {
		if code == http.StatusNotFound {
			http.NotFound(w, r)
			return
		}
		pv.Error = failText(code, data)
		fail(failStatus(code))
		return
	}
	var res struct {
		Decision  string `json:"decision"`
		Reason    string `json:"reason"`
		Rule      string `json:"rule"`
		ToolKnown bool   `json:"tool_known"`
	}
	if json.Unmarshal(data, &res) != nil {
		http.Error(w, "Invalid response from Admin API.", http.StatusBadGateway)
		return
	}
	if res.Rule == "" {
		res.Rule = ruleNote(res.Reason)
	}
	pv.Result = &simResult{Decision: res.Decision, Reason: res.Reason, Rule: res.Rule, ToolKnown: res.ToolKnown}
	fail(http.StatusOK)
}

const policyTemplates = `
{{define "cfg-policy"}}{{with .Policy}}
<section class="cfg-section" aria-labelledby="pol-pick-h">
  <h2 id="pol-pick-h">Profile</h2>
  {{if .Profiles}}
  <form method="get" action="/panel/agents/{{$.AgentID}}/policy" class="row-form">
    <div class="grow">
      <label for="profile-pick">Choose a profile</label>
      <select id="profile-pick" name="profile">{{range .Profiles}}<option value="{{.}}"{{if eq . $.Policy.Profile}} selected{{end}}>{{.}}</option>{{end}}</select>
    </div>
    <button type="submit" class="secondary">Open</button>
  </form>
  {{else}}<p class="hint">This agent has no profiles.</p>{{end}}
</section>
{{if .Profile}}
<form method="post" action="/panel/agents/{{$.AgentID}}/policy" novalidate>
  <button type="submit" name="action" value="simulate" class="sr-only" tabindex="-1" aria-hidden="true"></button>
  <input type="hidden" name="csrf" value="{{$.CSRF}}">
  <input type="hidden" name="profile" value="{{.Profile}}">
  <section class="cfg-section" aria-labelledby="pol-edit-h">
    <h2 id="pol-edit-h">Policy for <span class="mono">{{.Profile}}</span></h2>
    {{if .Exists}}<p class="hint">Stored in policy.yaml. YAML or JSON, saved in canonical form.</p>
    {{else}}<p class="hint">No policy file is stored for this profile. The engine applies its default: allow. Save a spec to replace the default. An empty editor simulates the default.</p>{{end}}
    <label for="spec">Policy spec</label>
    <textarea id="spec" name="spec" class="code" rows="18" spellcheck="false" autocomplete="off" autocapitalize="off"{{if .Error}} aria-invalid="true" aria-describedby="spec-error"{{end}}>{{.Text}}</textarea>
    {{if .Error}}<p id="spec-error" class="field-error" role="alert">{{.Error}}</p>{{end}}
    <div class="actions"><button type="submit" name="action" value="save">Save policy</button></div>
  </section>
  <section class="cfg-section" aria-labelledby="sim-h">
    <h2 id="sim-h">Simulator</h2>
    <p class="hint">Runs the policy in the editor above as it is typed. Nothing is saved.</p>
    <label for="sim-tool">Tool name</label>
    <input id="sim-tool" name="tool" type="text" value="{{.SimTool}}" maxlength="128" autocomplete="off" autocapitalize="off" spellcheck="false">
    <label for="sim-args">Arguments (JSON object, optional)</label>
    <textarea id="sim-args" name="args" class="code" rows="4" spellcheck="false" autocomplete="off"{{if .SimError}} aria-invalid="true" aria-describedby="sim-error"{{end}}>{{.SimArgs}}</textarea>
    <label for="sim-trust">Trust</label>
    <select id="sim-trust" name="trust">{{range .Trusts}}<option value="{{.Value}}"{{if .Selected}} selected{{end}}>{{.Label}}</option>{{end}}</select>
    <label class="check"><input type="checkbox" name="tainted" value="yes"{{if .SimTainted}} checked{{end}}> <span>Tainted turn: content came from the web, documents or guests</span></label>
    {{if .SimError}}<p id="sim-error" class="field-error" role="alert">{{.SimError}}</p>{{end}}
    <div class="actions"><button type="submit" name="action" value="simulate" class="secondary">Run simulation</button></div>
    {{with .Result}}
    <dl class="result" id="sim-result" role="status">
      <div><dt>Decision</dt><dd><strong>{{.Decision}}</strong></dd></div>
      <div><dt>Reason</dt><dd class="mono">{{.Reason}}</dd></div>
      <div><dt>Rule</dt><dd>{{.Rule}}</dd></div>
      {{if not .ToolKnown}}<div><dt>Tool</dt><dd>Not known to this agent. Unknown tools fail closed.</dd></div>{{end}}
    </dl>
    {{end}}
  </section>
</form>
{{end}}
{{end}}{{end}}
`
