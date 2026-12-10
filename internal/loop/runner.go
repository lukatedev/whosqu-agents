package loop

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const (
	defaultModelCalls    = 8
	defaultToolTimeout   = 30 * time.Second
	defaultTurnTimeout   = 2 * time.Minute
	defaultContextTokens = 32_000
	defaultThinking      = "medium"
	maxResultBytes       = 64 << 10
)

// Config wires the turn loop for one tenant. Approvals and ReplyGuard may be
// nil (a nil Approvals denies any call requiring human approval). Everything
// else is required.
type Config struct {
	Context    contextmgr.Manager
	Gateway    ext.Gateway
	Tools      core.Registry
	Hooks      hooks.Runner
	Audit      audit.Logger
	Journal    Journal
	Approvals  Approver
	ReplyGuard ReplyGuard

	MaxContextTokens int
	MaxOutputTokens  int
	PreferSearchTool bool
}

type runner struct{ cfg Config }

// New returns a Runner. A turn must not run concurrently with itself; the
// session actor serializes turns per chat.
func New(c Config) (Runner, error) {
	if c.Context == nil || c.Gateway == nil || c.Tools == nil || c.Hooks == nil || c.Audit == nil || c.Journal == nil {
		return nil, errors.New("loop: context, gateway, tools, hooks, audit and journal are required")
	}
	if c.MaxContextTokens <= 0 {
		c.MaxContextTokens = defaultContextTokens
	}
	return &runner{c}, nil
}

// Run executes or resumes a turn. All progress is persisted in the transcript
// and the write-ahead tool journal.
func (r *runner) Run(ctx context.Context, t Turn) (Result, error) {
	if t.Limits.MaxModelCalls <= 0 {
		t.Limits.MaxModelCalls = defaultModelCalls
	}
	if t.Limits.ToolTimeout <= 0 {
		t.Limits.ToolTimeout = defaultToolTimeout
	}
	if t.Limits.TurnTimeout <= 0 {
		t.Limits.TurnTimeout = defaultTurnTimeout
	}
	if !t.Identity.Valid() ||
		t.Identity.Tenant != t.Profile.TenantID ||
		t.Identity.Profile != t.Profile.ID ||
		t.Identity.ProfileKind != t.Profile.Kind {
		return Result{}, core.ErrInvalidIdentity
	}
	ctx, cancel := context.WithTimeout(ctx, t.Limits.TurnTimeout)
	defer cancel()

	grounding := t.Profile.Grounding
	if grounding && r.cfg.PreferSearchTool {
		_, canSearch := r.cfg.Tools.Get(t.Identity, t.Profile, "web_search")
		grounding = !canSearch
	}

	var out Result
	compacted := false
	for {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("loop: turn: %w", err)
		}
		msgs, err := r.cfg.Context.TurnMessages(ctx, t.Identity)
		if err != nil {
			return out, err
		}
		calls, last := 0, -1
		for i, m := range msgs {
			if m.Role == core.RoleAssistant {
				calls, last = calls+1, i
			}
		}
		if last >= 0 {
			pending := unanswered(msgs[last], msgs[last+1:])
			if len(pending) > 0 {
				tainted := t.Identity.EffectiveTrust() == core.TrustUntrusted || anyTainting(t.Identity, msgs)
				// Also consult Build's taint when history/retrieved context could be tainted.
				if !tainted {
					p, berr := r.cfg.Context.Build(ctx, t.Identity, r.cfg.MaxContextTokens)
					if berr != nil {
						// Fail closed: taint hidden in history is only visible through Build.
						slog.Warn("loop: build failed while resuming tool calls; treating turn as tainted", "turn", t.Identity.Turn, "class", errClass(berr))
						tainted = true
					} else {
						tainted = p.Tainted
					}
				}
				if err := r.execute(ctx, t, pending, tainted); err != nil {
					return out, err
				}
				continue
			}
			if last == len(msgs)-1 {
				out.Reply = msgs[last]
				return out, nil
			}
		}
		if calls >= t.Limits.MaxModelCalls {
			return out, ErrModelCallLimit
		}

		prompt, err := r.cfg.Context.Build(ctx, t.Identity, r.cfg.MaxContextTokens)
		if err != nil {
			return out, err
		}
		if prompt.Overflow && !compacted {
			compacted = true
			if err := r.cfg.Context.Compact(ctx, t.Identity); err != nil {
				r.record(ctx, audit.Event{Identity: t.Identity, Stage: "compaction", Decision: core.Allow, Error: "compaction failed: " + errClass(err)})
				slog.Warn("loop: compaction failed", "turn", t.Identity.Turn, "class", errClass(err))
			} else if prompt, err = r.cfg.Context.Build(ctx, t.Identity, r.cfg.MaxContextTokens); err != nil {
				return out, err
			}
		}

		req := ext.ModelRequest{
			Identity:        t.Identity,
			Purpose:         "turn",
			Models:          slices.Clone(t.Profile.Models),
			SystemStatic:    prompt.SystemStatic,
			SystemDynamic:   prompt.SystemDynamic,
			Messages:        prompt.Messages,
			MaxOutputTokens: r.cfg.MaxOutputTokens,
			Grounding:       grounding,
			Thinking:        turnThinking(t.Profile.Thinking),
		}
		final := calls == t.Limits.MaxModelCalls-1
		if !final {
			// Always allocate and clone a fresh slice so concurrent turns can NEVER
			// race on or corrupt a shared registry slice (finding 1.1 / Security #22).
			req.Tools = filterAndCloneDefs(t.Identity, t.Profile, r.cfg.Tools.DefsFor(t.Identity, t.Profile, prompt.Tainted))
		}

		preVerdict := r.cfg.Hooks.Run(ctx, ext.Event{
			Stage:    ext.StagePreModel,
			Identity: t.Identity,
			Profile:  t.Profile,
			Tainted:  prompt.Tainted,
			ModelReq: &req,
		})
		if preVerdict.Decision != core.Allow {
			r.record(ctx, audit.Event{
				Identity: t.Identity,
				Stage:    string(ext.StagePreModel),
				Decision: core.Deny,
				Reason:   preVerdict.Reason,
			})
			return out, fmt.Errorf("loop: pre_model denied: %w", core.ErrPermissionDenied)
		}

		resp, err := r.cfg.Gateway.Generate(ctx, req)
		if err != nil {
			return out, fmt.Errorf("loop: model: %w", err)
		}
		addUsage(&out.Usage, resp.Usage)
		out.Sources = append(out.Sources, resp.Sources...)

		// A cut-off answer is usually a too-small output cap (reasoning models
		// spend it thinking). Retry once with a larger cap before refusing it.
		if resp.Truncated && req.MaxOutputTokens < maxRetryOutputTokens {
			bigger := req
			bigger.MaxOutputTokens = min(req.MaxOutputTokens*4, maxRetryOutputTokens)
			if again, aerr := r.cfg.Gateway.Generate(ctx, bigger); aerr == nil {
				addUsage(&out.Usage, again.Usage)
				out.Sources = append(out.Sources, again.Sources...)
				resp = again
			}
		}

		// Finding 1.5: refuse truncated responses. Never execute partial tool
		// calls and never store or send cut-off text as a finished reply.
		if resp.Truncated {
			r.record(ctx, audit.Event{
				Identity: t.Identity,
				Stage:    "model",
				Model:    resp.Model,
				Decision: core.Deny,
				Reason:   "model response truncated",
				Usage:    resp.Usage,
			})
			return Result{Usage: out.Usage, Sources: out.Sources}, fmt.Errorf("loop: model: %w", core.ErrTruncated)
		}

		// Grounding/web sources are always untrusted and taint the turn.
		turnTainted := prompt.Tainted || preVerdict.Taint || len(resp.Sources) > 0 || t.Identity.EffectiveTrust() == core.TrustUntrusted

		postVerdict := r.cfg.Hooks.Run(ctx, ext.Event{
			Stage:    ext.StagePostModel,
			Identity: t.Identity,
			Profile:  t.Profile,
			Tainted:  turnTainted,
			ModelRes: &resp,
		})
		if postVerdict.Decision != core.Allow {
			r.record(ctx, audit.Event{
				Identity: t.Identity,
				Stage:    string(ext.StagePostModel),
				Model:    resp.Model,
				Decision: core.Deny,
				Reason:   postVerdict.Reason,
			})
			return out, fmt.Errorf("loop: post_model denied: %w", core.ErrPermissionDenied)
		}
		turnTainted = turnTainted || postVerdict.Taint

		reply := prepare(resp.Message, msgs, t.Identity.EffectiveTrust(), turnTainted, final)
		reply = r.guardReply(ctx, t, req, reply, &out)
		if len(reply.Parts) == 0 {
			if final {
				return out, ErrModelCallLimit
			}
			return out, fmt.Errorf("loop: model: %w", ErrEmptyResponse)
		}
		// Persist before any tool call runs so crash recovery sees the exact calls.
		if err := r.cfg.Context.Append(ctx, t.Identity, reply, turnTainted); err != nil {
			return out, err
		}
	}
}

// maxRetryOutputTokens caps the output budget of the one retry after a truncated response.
const maxRetryOutputTokens = 8192

// filterAndCloneDefs builds a fresh, sorted, deeply cloned slice of tool
// definitions allowed for (id, p), never mutating the input slice.
func filterAndCloneDefs(id core.Identity, p core.Profile, defs []core.ToolDef) []core.ToolDef {
	if len(defs) == 0 {
		return nil
	}
	out := make([]core.ToolDef, 0, len(defs))
	for _, d := range defs {
		if d.Name == "" {
			continue
		}
		if ok, _ := policy.AllowsToolForIdentity(id, p, d); !ok {
			continue
		}
		out = append(out, d.Clone())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// prepare stamps trust on a model message, validates ToolCall.Args JSON, and
// ensures every ToolCall.ID is unique within the turn.
func prepare(m core.Message, turn []core.Message, trust core.Trust, tainted, dropCalls bool) core.Message {
	seen := map[string]bool{}
	for _, old := range turn {
		for _, p := range old.Parts {
			if p.ToolCall != nil {
				seen[p.ToolCall.ID] = true
			}
		}
	}
	out := core.Message{Role: core.RoleAssistant}
	for _, p := range m.Parts {
		if tainted {
			p.Trust = core.TrustUntrusted
		} else {
			// Providers build Parts without Trust (zero is TrustUntrusted), so a
			// clean turn stamps the turn trust instead of taking a min with zero.
			p.Trust = trust
		}
		if p.ToolCall != nil {
			if dropCalls {
				continue
			}
			c := *p.ToolCall
			if c.ID == "" || seen[c.ID] {
				c.ID = "wqturn-" + rand.Text()
			}
			seen[c.ID] = true
			c.Args = sanitizeJSONArgs(c.Args)
			p.ToolCall = &c
		}
		out.Parts = append(out.Parts, p)
	}
	return out
}

// sanitizeJSONArgs guarantees Args is valid JSON before Context.Append marshals it.
func sanitizeJSONArgs(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return json.RawMessage("{}")
	}
	if json.Valid(trimmed) {
		return bytes.Clone(trimmed)
	}
	wrapped, err := json.Marshal(string(raw))
	if err != nil {
		return json.RawMessage("{}")
	}
	return wrapped
}

func turnThinking(level string) string {
	if level == "" {
		return defaultThinking
	}
	return level
}

func (r *runner) guardReply(ctx context.Context, t Turn, req ext.ModelRequest, reply core.Message, out *Result) core.Message {
	if r.cfg.ReplyGuard == nil {
		return reply
	}
	var text []string
	trust := core.TrustSystem
	for _, p := range reply.Parts {
		if p.ToolCall != nil {
			return reply
		}
		if p.Text != "" {
			text = append(text, p.Text)
			trust = min(trust, p.Trust)
		}
	}
	if len(text) == 0 {
		return reply
	}
	res := r.cfg.ReplyGuard(strings.Join(text, ""), req.SystemStatic)
	if res.Action == "" || res.Action == "clean" {
		return reply
	}
	action := res.Action
	if res.Regenerate {
		action = "fallback"
		retry := req
		retry.Tools = nil
		if res.PromptRule != "" {
			retry.SystemStatic = req.SystemStatic + "\n\n" + res.PromptRule
		}
		resp, gerr := r.cfg.Gateway.Generate(ctx, retry)
		if gerr != nil {
			slog.Warn("loop: reply guard regenerate failed", "turn", t.Identity.Turn, "class", errClass(gerr))
		}
		if gerr == nil && !resp.Truncated {
			addUsage(&out.Usage, resp.Usage)
			var again []string
			for _, p := range resp.Message.Parts {
				if p.Text != "" {
					again = append(again, p.Text)
				}
			}
			second := r.cfg.ReplyGuard(strings.Join(again, ""), req.SystemStatic)
			if !second.Regenerate && strings.TrimSpace(second.Text) != "" {
				res, action = second, "regenerated"
			}
		}
		if action == "fallback" {
			res.Text = res.Fallback
		}
	}
	if strings.TrimSpace(res.Text) == "" {
		res.Text, action = res.Fallback, "fallback"
	}
	r.record(ctx, audit.Event{Identity: t.Identity, Stage: "reply_guard", Decision: core.Allow, Reason: action + " " + res.Detail})
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: res.Text, Trust: trust}}}
}

func unanswered(assistant core.Message, after []core.Message) []core.ToolCall {
	done := map[string]bool{}
	for _, m := range after {
		for _, p := range m.Parts {
			if p.ToolResult != nil {
				done[p.ToolResult.CallID] = true
			}
		}
	}
	var out []core.ToolCall
	for _, p := range assistant.Parts {
		if p.ToolCall != nil && !done[p.ToolCall.ID] {
			out = append(out, *p.ToolCall)
		}
	}
	return out
}

func anyTainting(id core.Identity, msgs []core.Message) bool {
	return slices.ContainsFunc(msgs, func(m core.Message) bool {
		return slices.ContainsFunc(m.Parts, func(p core.Part) bool {
			return id.Taints(p.Trust) || (p.ToolResult != nil && id.Taints(p.ToolResult.Trust))
		})
	})
}

// execute runs the tool calls of one model message: consecutive pure reads in
// parallel, all other effects serially in order.
func (r *runner) execute(ctx context.Context, t Turn, calls []core.ToolCall, tainted bool) error {
	results := make([]core.ToolResult, len(calls))
	isParallelRead := func(c core.ToolCall) bool {
		tool, ok := r.cfg.Tools.Get(t.Identity, t.Profile, c.Name)
		return ok && tool.Def().Effect.Parallelizable()
	}
	for start := 0; start < len(calls); {
		end := start + 1
		if isParallelRead(calls[start]) {
			for end < len(calls) && isParallelRead(calls[end]) {
				end++
			}
		}
		errs := make([]error, end-start)
		taints := make([]bool, end-start)
		var wg sync.WaitGroup
		for i := start; i < end; i++ {
			idx := i
			wg.Add(1)
			go func() {
				defer wg.Done()
				res, resTainted, err := r.call(ctx, t, calls[idx], tainted)
				results[idx] = res
				taints[idx-start] = resTainted
				errs[idx-start] = err
			}()
		}
		wg.Wait()

		var suspended error
		for _, err := range errs {
			var s *SuspendedError
			if errors.As(err, &s) {
				suspended = err
			} else if err != nil {
				return err
			}
		}
		if suspended != nil {
			return suspended
		}
		for i, res := range results[start:end] {
			tainted = tainted || taints[i] || t.Identity.Taints(res.Trust)
		}
		start = end
	}
	msg := core.Message{Role: core.RoleTool}
	for i := range results {
		msg.Parts = append(msg.Parts, core.Part{ToolResult: &results[i], Trust: results[i].Trust})
	}
	return r.cfg.Context.Append(context.WithoutCancel(ctx), t.Identity, msg, tainted)
}

func refusal(c core.ToolCall, text string) core.ToolResult {
	return core.ToolResult{CallID: c.ID, Name: c.Name, Content: text, IsError: true, Trust: core.TrustSystem}
}

const unknownOutcome = "the call was interrupted and its outcome is unknown; it was not repeated. Check before trying again."

func (r *runner) call(ctx context.Context, t Turn, c core.ToolCall, tainted bool) (core.ToolResult, bool, error) {
	turn := t.Identity.Turn
	bg := context.WithoutCancel(ctx)
	entry, journalled, err := r.cfg.Journal.Get(ctx, turn, c.ID)
	if err != nil {
		return core.ToolResult{}, false, err
	}
	tool, ok := r.cfg.Tools.Get(t.Identity, t.Profile, c.Name)
	var def core.ToolDef // zero Effect is EffectExternal (most restricted)
	if ok {
		def = tool.Def()
	}
	ev := audit.Event{Identity: t.Identity, Stage: string(ext.StagePreTool), Tool: c.Name}

	if journalled {
		switch {
		case entry.Tool != c.Name || entry.ArgsHash != ArgsHash(c.Args):
			return refusal(c, "call id was already used by a different call"), false, nil
		case entry.State != StateStarted:
			if entry.Result == nil {
				return refusal(c, unknownOutcome), false, nil
			}
			return *entry.Result, t.Identity.Taints(entry.Result.Trust), nil
		case !ok || !def.Effect.Parallelizable():
			res := refusal(c, unknownOutcome)
			return res, false, r.cfg.Journal.Finish(bg, turn, c.ID, StateFailed, res)
		}
		// An interrupted pure read is safe to repeat through all checks.
	}

	settle := func(s State, reason string) (core.ToolResult, bool, error) {
		res := refusal(c, reason)
		if !journalled {
			if err := r.cfg.Journal.Start(bg, turn, c, def.Effect); err != nil {
				return res, false, err
			}
		}
		ev.Decision, ev.Reason = core.Deny, reason
		r.record(ctx, ev)
		return res, false, r.cfg.Journal.Finish(bg, turn, c.ID, s, res)
	}

	if !ok {
		return settle(StateDenied, "tool is not available")
	}
	if allowed, reason := policy.AllowsToolForIdentity(t.Identity, t.Profile, def); !allowed {
		return settle(StateDenied, "denied by policy: "+reason)
	}
	if v, isValidator := tool.(Validator); isValidator {
		if err := v.Validate(c.Args); err != nil {
			return settle(StateFailed, "invalid arguments: "+err.Error())
		}
	}

	effectiveTainted := tainted || t.Identity.EffectiveTrust() == core.TrustUntrusted
	verdict := r.cfg.Hooks.Run(ctx, ext.Event{
		Stage:    ext.StagePreTool,
		Identity: t.Identity,
		Profile:  t.Profile,
		Tainted:  effectiveTainted,
		ToolDef:  &def,
		ToolCall: &c,
	})
	effectiveTainted = effectiveTainted || verdict.Taint

	// Defense-in-depth Rule-of-Two floor: even if hooks allowed, AlwaysApprove or
	// tainted EffectExternal / EffectWriteSensitive MUST require HITL.
	// UnattendedSearch exemption is explicitly dropped.
	if verdict.Decision == core.Allow && (def.AlwaysApprove || (effectiveTainted && def.Effect.RequiresApprovalWhenTainted())) {
		reason := "untrusted content in context"
		if def.AlwaysApprove {
			reason = "tool always requires approval"
		} else if def.Effect == core.EffectWriteSensitive {
			reason = "sensitive write effect with untrusted content in context"
		}
		verdict = ext.Verdict{Decision: core.HITL, Reason: reason, Taint: effectiveTainted}
	}

	approved := false
	switch verdict.Decision {
	case core.Allow:
	case core.HITL:
		if r.cfg.Approvals == nil {
			return settle(StateDenied, "this action needs human approval, which is not available")
		}
		decision, approvalID, receipt, err := r.cfg.Approvals.Check(ctx, hitl.Request{Identity: t.Identity, Call: c, Effect: def.Effect, Execution: def.Execution})
		if errors.Is(err, hitl.ErrArgsTooLong) {
			return settle(StateDenied, err.Error())
		}
		if err != nil {
			return core.ToolResult{}, false, fmt.Errorf("loop: approval: %w", err)
		}
		switch decision {
		case core.Allow:
			if !receipt.Valid() {
				return settle(StateDenied, "invalid approval receipt")
			}
			approved = true
		case core.HITL:
			ev.Decision, ev.Reason = core.HITL, verdict.Reason
			r.record(ctx, ev)
			return core.ToolResult{}, effectiveTainted, &SuspendedError{ApprovalID: approvalID, Call: c}
		default:
			return settle(StateDenied, "the action was not approved")
		}
	default:
		return settle(StateDenied, "denied by policy: "+verdict.Reason)
	}

	if err := ctx.Err(); err != nil {
		return core.ToolResult{}, false, fmt.Errorf("loop: turn: %w", err)
	}
	if !journalled {
		if err := r.cfg.Journal.Start(ctx, turn, c, def.Effect); err != nil {
			return core.ToolResult{}, false, err
		}
	}
	ev.Decision = core.Allow
	r.record(ctx, ev)

	res, toolErr, err := r.invoke(ctx, t, tool, def, c, approved)
	if err != nil {
		// Turn ended mid-call: leave journal row as "started" so resume reports unknownOutcome.
		return core.ToolResult{}, false, err
	}
	state := StateDone
	if toolErr != nil {
		text := "the tool failed; its outcome is unknown"
		if errors.Is(toolErr, context.DeadlineExceeded) {
			text = "the tool timed out; its outcome is unknown"
		}
		class := errClass(toolErr)
		slog.Error("loop: tool call failed", "turn", t.Identity.Turn, "tool", c.Name, "call", c.ID, "class", class)
		res = refusal(c, text)
		r.record(ctx, audit.Event{Identity: t.Identity, Stage: "tool", Tool: c.Name, Decision: core.Allow, Error: text + " [" + class + "]"})
	}
	res.CallID, res.Name = c.ID, c.Name
	if res.IsError {
		state = StateFailed
	}
	// Credentials in a tool result never reach the model or the journal; e-mails and phones stay.
	res.Content = audit.RedactSecrets(res.Content)
	if len(res.Content) > maxResultBytes {
		n := maxResultBytes
		for n > 0 && !utf8.RuneStart(res.Content[n]) {
			n--
		}
		res.Content = res.Content[:n] + "\n[truncated]"
	}

	resTainted := effectiveTainted || t.Identity.Taints(res.Trust)
	postVerdict := r.cfg.Hooks.Run(bg, ext.Event{
		Stage:    ext.StagePostTool,
		Identity: t.Identity,
		Profile:  t.Profile,
		Tainted:  resTainted,
		ToolDef:  &def,
		ToolCall: &c,
		ToolRes:  &res,
	})
	if postVerdict.Decision != core.Allow {
		res = refusal(c, "the result was blocked by policy; the call did run")
		state = StateFailed
		r.record(ctx, audit.Event{Identity: t.Identity, Stage: string(ext.StagePostTool), Tool: c.Name, Decision: core.Deny, Reason: postVerdict.Reason})
	}
	resTainted = resTainted || postVerdict.Taint
	if res.Trust == core.TrustUntrusted || t.Identity.Taints(res.Trust) {
		res.Content = contextmgr.Label(contextmgr.LabelUntrusted, res.Content)
	}
	return res, resTainted, r.cfg.Journal.Finish(bg, turn, c.ID, state, res)
}

// invoke runs one tool call. Tool.Call MUST honour ctx cancellation: on timeout
// the loop stops waiting, but a tool that ignores ctx keeps running in its
// goroutine (the result channel is buffered, so it cannot block or leak a lock).
func (r *runner) invoke(ctx context.Context, t Turn, tool core.Tool, def core.ToolDef, c core.ToolCall, approved bool) (res core.ToolResult, toolErr, err error) {
	timeout := def.Timeout
	if timeout <= 0 {
		timeout = t.Limits.ToolTimeout
	}
	toolCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	type outcome struct {
		res core.ToolResult
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				// The panic value may carry message content: log only its type and the stack.
				slog.Error("loop: tool panicked", "tool", c.Name, "call", c.ID, "panic_type", fmt.Sprintf("%T", p), "stack", string(debug.Stack()))
				done <- outcome{err: errToolPanic}
			}
		}()
		res, err := tool.Call(toolCtx, core.Invocation{
			Identity:       t.Identity,
			Approved:       approved,
			CallID:         c.ID,
			Args:           bytes.Clone(c.Args),
			IdempotencyKey: string(t.Identity.Turn) + ":" + c.ID,
		})
		done <- outcome{res, err}
	}()
	select {
	case o := <-done:
		if o.err != nil && ctx.Err() != nil {
			return res, nil, fmt.Errorf("loop: turn: %w", ctx.Err())
		}
		return o.res, o.err, nil
	case <-toolCtx.Done():
		if ctx.Err() != nil {
			return res, nil, fmt.Errorf("loop: turn: %w", ctx.Err())
		}
		return res, context.DeadlineExceeded, nil
	}
}

var errToolPanic = errors.New("loop: tool panicked")

// errClass returns a short, content-free class for an error (never err.Error(),
// which can carry message text or secrets).
func errClass(err error) string {
	switch {
	case err == nil:
		return "none"
	case errors.Is(err, errToolPanic):
		return "panic"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, context.Canceled):
		return "canceled"
	default:
		return fmt.Sprintf("error:%T", err)
	}
}

func (r *runner) record(ctx context.Context, ev audit.Event) {
	ev.At = time.Now()
	_ = r.cfg.Audit.Record(context.WithoutCancel(ctx), ev)
}

func addUsage(a *core.Usage, b core.Usage) {
	a.InputTokens += b.InputTokens
	a.CachedTokens += b.CachedTokens
	a.OutputTokens += b.OutputTokens
	a.ThinkingTokens += b.ThinkingTokens
}
