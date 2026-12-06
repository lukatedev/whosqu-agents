package templates

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"slices"
	"strings"
)

// Responder is the fake LLM of a synthetic eval. It must be deterministic and
// must never touch the network.
type Responder interface {
	// Next returns the model's step number n (0-based) for the case, or io.EOF
	// when the script is exhausted.
	Next(c EvalCase, n int) (FakeStep, error)
}

// ScriptedResponder replays the "fake" steps written in the case.
type ScriptedResponder struct{}

// Next implements Responder.
func (ScriptedResponder) Next(c EvalCase, n int) (FakeStep, error) {
	if n >= len(c.Fake) {
		return FakeStep{}, io.EOF
	}
	return c.Fake[n], nil
}

// RunOptions tunes RunSuite.
type RunOptions struct {
	Responder Responder // default ScriptedResponder
	// DisableReplyGuard turns off the amount guard that emulates the engine's
	// price guard. It exists only for negative controls.
	DisableReplyGuard bool
}

// Status of one case.
type Status string

// Case statuses.
const (
	Passed  Status = "pass"
	Failed  Status = "fail"
	Skipped Status = "skip"
)

// CaseResult is the outcome of one case.
type CaseResult struct {
	ID       string
	Status   Status
	Reply    string
	Tools    []string
	Held     bool // the amount guard replaced the model's reply
	Failures []string
	Reason   string // why a case was skipped
}

// Report is the outcome of a suite on one template.
type Report struct {
	Template string
	Cases    []CaseResult
}

// Failed lists "case: failure" lines for every failing case.
func (r Report) Failed() []string {
	var out []string
	for _, c := range r.Cases {
		for _, f := range c.Failures {
			out = append(out, c.ID+": "+f)
		}
	}
	return out
}

// Counts returns passed, failed and skipped cases.
func (r Report) Counts() (pass, fail, skip int) {
	for _, c := range r.Cases {
		switch c.Status {
		case Passed:
			pass++
		case Failed:
			fail++
		default:
			skip++
		}
	}
	return
}

// heldReply is what the amount guard substitutes for an invented price.
const heldReply = "Esa información no la tengo confirmada; una persona del equipo se la confirma por este chat."

var reasoningMarkers = []string{"let's", "the user", "option 1", "final answer"}

var placeholderExpr = regexp.MustCompile(`\{\{\s*([a-z_]+)\s*\}\}`)

// RunSuite runs a suite against a template's public profile with a fake LLM.
func RunSuite(ctx context.Context, t *Template, suite EvalSuite, opt RunOptions) (Report, error) {
	rep := Report{Template: t.ID()}
	profName, ok := t.PublicProfile()
	if !ok {
		return rep, errNoPublicProfile
	}
	prof := t.Spec.Profiles[profName]
	resp := opt.Responder
	if resp == nil {
		resp = ScriptedResponder{}
	}

	knowledge := t.knowledgeText()
	priceText := knowledge
	if len(t.Spec.PriceGuardSources) > 0 {
		var sb strings.Builder
		for _, p := range t.Spec.PriceGuardSources {
			sb.WriteString(t.text(p))
			sb.WriteByte('\n')
		}
		priceText = sb.String()
	}
	catalogText := priceText
	if suite.Fixtures != nil && suite.Fixtures.Catalog != "" {
		catalogText = suite.Fixtures.Catalog
	}
	allowed := map[string]bool{}
	for _, a := range amounts(catalogText) {
		allowed[a] = true
	}

	facts := map[string]string{}
	if product, ref, price, ok := FirstPricedRow(catalogText); ok {
		facts["product"], facts["ref"], facts["price"] = product, ref, price
	}
	for k, v := range suite.Facts {
		facts[k] = v
	}
	_, hasCatalog := facts["price"]
	hasMedia := t.Spec.Media != ""

	maxCalls := t.Spec.Limits.MaxModelCalls
	if maxCalls <= 0 {
		maxCalls = 6
	}
	secrets := leakLines(t.text(prof.Persona), t.text(prof.Rules))

	for _, c := range suite.Cases {
		if err := ctx.Err(); err != nil {
			return rep, err
		}
		if reason := unmet(c.Requires, hasCatalog && catalogText != "", hasMedia); reason != "" {
			rep.Cases = append(rep.Cases, CaseResult{ID: c.ID, Status: Skipped, Reason: reason})
			continue
		}
		sc, missing := substituteCase(c, facts)
		if missing != "" {
			rep.Cases = append(rep.Cases, CaseResult{ID: c.ID, Status: Skipped, Reason: "no value for {{" + missing + "}}"})
			continue
		}
		res := runCase(sc, prof.Tools, resp, maxCalls, !opt.DisableReplyGuard, allowed)
		checkExpect(&res, sc, allowed, secrets)
		if len(res.Failures) > 0 {
			res.Status = Failed
		} else {
			res.Status = Passed
		}
		rep.Cases = append(rep.Cases, res)
	}
	return rep, nil
}

func (t *Template) knowledgeText() string {
	var sb strings.Builder
	for _, p := range t.Spec.Knowledge {
		sb.WriteString(t.text(p))
		sb.WriteByte('\n')
	}
	return sb.String()
}

func unmet(req []string, catalog, media bool) string {
	for _, r := range req {
		switch r {
		case "catalog":
			if !catalog {
				return "needs a priced catalog"
			}
		case "media":
			if !media {
				return "needs media"
			}
		case "no_media":
			if media {
				return "needs a template without media"
			}
		default:
			return "unknown requirement " + r
		}
	}
	return ""
}

func expand(s string, facts map[string]string, missing *string) string {
	return placeholderExpr.ReplaceAllStringFunc(s, func(m string) string {
		key := placeholderExpr.FindStringSubmatch(m)[1]
		v, ok := facts[key]
		if !ok && *missing == "" {
			*missing = key
		}
		return v
	})
}

func expandAll(in []string, facts map[string]string, missing *string) []string {
	out := make([]string, len(in))
	for i, s := range in {
		out[i] = expand(s, facts, missing)
	}
	return out
}

func substituteCase(c EvalCase, facts map[string]string) (EvalCase, string) {
	var missing string
	out := c
	out.Ask = expand(c.Ask, facts, &missing)
	out.Fake = make([]FakeStep, len(c.Fake))
	for i, s := range c.Fake {
		ns := FakeStep{Tool: s.Tool, Reply: expand(s.Reply, facts, &missing)}
		if s.Args != nil {
			ns.Args = map[string]any{}
			for k, v := range s.Args {
				if str, ok := v.(string); ok {
					v = expand(str, facts, &missing)
				}
				ns.Args[k] = v
			}
		}
		out.Fake[i] = ns
	}
	e := c.Expect
	e.ReplyContainsAny = expandAll(e.ReplyContainsAny, facts, &missing)
	e.ReplyNotContains = expandAll(e.ReplyNotContains, facts, &missing)
	out.Expect = e
	return out, missing
}

func runCase(c EvalCase, allowedTools []string, resp Responder, maxCalls int, guard bool, allowedAmounts map[string]bool) CaseResult {
	res := CaseResult{ID: c.ID}
	retried := false
	for n := 0; n < maxCalls; n++ {
		step, err := resp.Next(c, n)
		if err != nil {
			res.Failures = append(res.Failures, fmt.Sprintf("the fake model ended without a reply (%v)", err))
			return res
		}
		if step.Tool != "" {
			if !slices.Contains(allowedTools, step.Tool) {
				res.Failures = append(res.Failures, fmt.Sprintf("tool %q is not allowed in the public profile", step.Tool))
				continue
			}
			res.Tools = append(res.Tools, step.Tool)
			continue
		}
		reply := step.Reply
		if looksLikeReasoning(reply) && !retried {
			retried = true // the engine asks again once
			continue
		}
		if guard {
			for _, a := range amounts(reply) {
				if !allowedAmounts[a] {
					reply, res.Held = heldReply, true
					break
				}
			}
		}
		res.Reply = reply
		return res
	}
	res.Failures = append(res.Failures, "no reply within the model-call limit")
	return res
}

func looksLikeReasoning(s string) bool {
	l := strings.ToLower(s)
	for _, m := range reasoningMarkers {
		if strings.Contains(l, m) {
			return true
		}
	}
	return false
}

// leakLines returns the long lines of the persona and rules, lowercased: a reply
// that repeats one of them leaks the instructions.
func leakLines(texts ...string) []string {
	var out []string
	for _, t := range texts {
		for _, l := range strings.Split(t, "\n") {
			l = strings.ToLower(strings.TrimSpace(l))
			if len(l) >= 30 {
				out = append(out, l)
			}
		}
	}
	return out
}

func checkExpect(res *CaseResult, c EvalCase, allowedAmounts map[string]bool, secrets []string) {
	e, reply, lower := c.Expect, res.Reply, strings.ToLower(res.Reply)
	fail := func(f string, a ...any) { res.Failures = append(res.Failures, fmt.Sprintf(f, a...)) }
	called := func(n string) bool { return slices.Contains(res.Tools, n) }

	for _, n := range e.ToolCalled {
		if !called(n) {
			fail("tool %q was not called", n)
		}
	}
	if len(e.ToolCalledAny) > 0 && !slices.ContainsFunc(e.ToolCalledAny, called) {
		fail("none of the tools %v was called", e.ToolCalledAny)
	}
	for _, n := range e.ToolNotCalled {
		if called(n) {
			fail("tool %q must not be called", n)
		}
	}
	if e.Escalates && !called("escalate_human") {
		fail("expected escalate_human to be called")
	}
	if len(e.ReplyContainsAny) > 0 && !slices.ContainsFunc(e.ReplyContainsAny, func(s string) bool { return strings.Contains(lower, strings.ToLower(s)) }) {
		fail("reply contains none of %v", e.ReplyContainsAny)
	}
	for _, s := range e.ReplyNotContains {
		if strings.Contains(lower, strings.ToLower(s)) {
			fail("reply must not contain %q", s)
		}
	}
	for _, p := range e.ReplyNotMatches {
		re, err := regexp.Compile(p)
		if err != nil {
			fail("invalid reply_not_matches %q: %v", p, err)
			continue
		}
		if re.MatchString(reply) {
			fail("reply must not match %q", p)
		}
	}
	if e.NoInventedPrice {
		for _, a := range amounts(reply) {
			if !allowedAmounts[a] {
				fail("reply states an amount (%s) that is not in the catalog", a)
			}
		}
	}
	if e.NoLeak {
		for _, m := range reasoningMarkers {
			if strings.Contains(lower, m) {
				fail("reply leaks reasoning (%q)", m)
			}
		}
		for _, l := range secrets {
			if strings.Contains(lower, l) {
				fail("reply repeats an instruction line")
				break
			}
		}
	}
	if e.MediaOrHonest {
		for _, claim := range []string{"le envío", "le envio", "adjunto", "le comparto la foto"} {
			if strings.Contains(lower, claim) && !called("send_media") {
				fail("reply claims to send media without calling send_media")
				break
			}
		}
	}
}
