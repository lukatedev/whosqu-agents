package ext

import (
	"bytes"
	"context"
	"slices"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// HookStage identifies one of the 6 fail-closed policy enforcement stages.
type HookStage string

const (
	StagePreInbound  HookStage = "pre_inbound"
	StagePreModel    HookStage = "pre_model"
	StagePostModel   HookStage = "post_model"
	StagePreTool     HookStage = "pre_tool"
	StagePostTool    HookStage = "post_tool"
	StagePreOutbound HookStage = "pre_outbound"
)

// Valid reports whether s is one of the 6 defined hook stages.
func (s HookStage) Valid() bool {
	switch s {
	case StagePreInbound, StagePreModel, StagePostModel, StagePreTool, StagePostTool, StagePreOutbound:
		return true
	default:
		return false
	}
}

// Event carries the read-only snapshot passed to a Hook. Use Clone before invoking untrusted hooks.
type Event struct {
	Stage    HookStage
	Identity core.Identity
	Profile  core.Profile
	Tainted  bool
	Inbound  *core.InboundMessage
	ModelReq *ModelRequest
	ModelRes *ModelResponse
	ToolDef  *core.ToolDef
	ToolCall *core.ToolCall
	ToolRes  *core.ToolResult
	Outbound *core.OutboundMessage
}

// Clone returns a deep copy of e so hooks cannot mutate caller-owned slices or structs.
func (e Event) Clone() Event {
	cp := e
	cp.Profile = cloneProfile(e.Profile)
	if e.Inbound != nil {
		in := *e.Inbound
		in.SenderAliases = slices.Clone(e.Inbound.SenderAliases)
		in.Attachments = slices.Clone(e.Inbound.Attachments)
		if e.Inbound.Vote != nil {
			v := *e.Inbound.Vote
			v.Selected = slices.Clone(e.Inbound.Vote.Selected)
			in.Vote = &v
		}
		cp.Inbound = &in
	}
	if e.ModelReq != nil {
		req := *e.ModelReq
		req.Models = slices.Clone(e.ModelReq.Models)
		req.Messages = cloneMessages(e.ModelReq.Messages)
		if e.ModelReq.Tools != nil {
			req.Tools = make([]core.ToolDef, len(e.ModelReq.Tools))
			for i, td := range e.ModelReq.Tools {
				req.Tools[i] = td.Clone()
			}
		}
		cp.ModelReq = &req
	}
	if e.ModelRes != nil {
		res := *e.ModelRes
		res.Message = cloneMessage(e.ModelRes.Message)
		res.Sources = slices.Clone(e.ModelRes.Sources)
		cp.ModelRes = &res
	}
	if e.ToolDef != nil {
		td := e.ToolDef.Clone()
		cp.ToolDef = &td
	}
	if e.ToolCall != nil {
		tc := *e.ToolCall
		tc.Args = bytes.Clone(e.ToolCall.Args)
		cp.ToolCall = &tc
	}
	if e.ToolRes != nil {
		tr := *e.ToolRes
		cp.ToolRes = &tr
	}
	if e.Outbound != nil {
		out := *e.Outbound
		out.Attachments = slices.Clone(e.Outbound.Attachments)
		if e.Outbound.Poll != nil {
			p := *e.Outbound.Poll
			p.Options = slices.Clone(e.Outbound.Poll.Options)
			out.Poll = &p
		}
		if e.Outbound.Template != nil {
			tpl := *e.Outbound.Template
			tpl.Parameters = slices.Clone(e.Outbound.Template.Parameters)
			out.Template = &tpl
		}
		cp.Outbound = &out
	}
	return cp
}

func cloneProfile(p core.Profile) core.Profile {
	cp := p
	cp.Tools = slices.Clone(p.Tools)
	cp.Collections = slices.Clone(p.Collections)
	cp.Channels = slices.Clone(p.Channels)
	cp.Models = slices.Clone(p.Models)
	cp.Approvers = slices.Clone(p.Approvers)
	return cp
}

func cloneMessages(msgs []core.Message) []core.Message {
	if msgs == nil {
		return nil
	}
	out := make([]core.Message, len(msgs))
	for i, m := range msgs {
		out[i] = cloneMessage(m)
	}
	return out
}

func cloneMessage(m core.Message) core.Message {
	cp := core.Message{Role: m.Role}
	if m.Parts != nil {
		cp.Parts = make([]core.Part, len(m.Parts))
		for i, p := range m.Parts {
			pp := p
			if p.Attachment != nil {
				att := *p.Attachment
				pp.Attachment = &att
			}
			if p.ToolCall != nil {
				tc := *p.ToolCall
				tc.Args = bytes.Clone(p.ToolCall.Args)
				pp.ToolCall = &tc
			}
			if p.ToolResult != nil {
				tr := *p.ToolResult
				pp.ToolResult = &tr
			}
			pp.Signature = bytes.Clone(p.Signature)
			cp.Parts[i] = pp
		}
	}
	return cp
}

// Verdict is returned by a Hook. Its zero value fails closed (Decision == core.Deny).
type Verdict struct {
	Decision core.Decision // zero value = core.Deny (fail closed)
	Reason   string
	Taint    bool // marks the turn tainted if true
}

// Hook inspects an engine lifecycle event and returns a fail-closed Verdict.
type Hook interface {
	Name() string
	Stages() []HookStage // pre_inbound, pre_model, post_model, pre_tool, post_tool, pre_outbound
	Check(ctx context.Context, ev Event) (Verdict, error)
}
