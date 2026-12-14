// Package openai implements OpenAI Chat Completions and its compatible dialects.
package openai

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const BaseURL = "https://api.openai.com/v1"

type Provider struct {
	client      httpx.Client
	legacy      bool
	reasonField string
}

func New(baseURL, apiKey string, client *http.Client) *Provider {
	if baseURL == "" {
		baseURL = BaseURL
	}
	return NewCompatible("openai", baseURL, apiKey, client, false, "")
}

// NewCompatible selects the chat token-limit field and optional dialect-specific reasoning field.
func NewCompatible(name, baseURL, apiKey string, client *http.Client, legacy bool, reasoningField string) *Provider {
	return &Provider{client: httpx.Client{Provider: name, BaseURL: baseURL, HTTP: client, Headers: httpx.Bearer(apiKey)},
		legacy: legacy, reasonField: reasoningField}
}

func (p *Provider) Name() string { return p.client.Provider }

type function struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type call struct {
	ID       string   `json:"id"`
	Type     string   `json:"type"`
	Function function `json:"function"`
}

type message struct {
	Role       string  `json:"role"`
	Content    *string `json:"content,omitempty"`
	Parts      []any   `json:"-"`
	ToolCallID string  `json:"tool_call_id,omitempty"`
	ToolCalls  []call  `json:"tool_calls,omitempty"`
	Reasoning  string  `json:"reasoning_content,omitempty"`
}

// MarshalJSON sends Parts as the multimodal content array when present.
func (m message) MarshalJSON() ([]byte, error) {
	type plain message
	if len(m.Parts) == 0 {
		return json.Marshal(plain(m))
	}
	return json.Marshal(struct {
		plain
		Content []any `json:"content"`
	}{plain(m), m.Parts})
}

// media converts an attachment to a chat content part, or to a text note when
// this dialect cannot carry it.
func media(ctx context.Context, req ext.ModelRequest, role core.Role, a *core.Attachment) (part any, note string) {
	m := httpx.ResolveAttachment(ctx, req.Identity, a)
	if m.Note != "" || role != core.RoleUser {
		if m.Note == "" {
			m.Note = "[attachment omitted]"
		}
		return nil, m.Note
	}
	switch {
	case m.Kind == httpx.KindImage:
		return map[string]any{"type": "image_url", "image_url": map[string]string{"url": m.DataURL()}}, ""
	case m.Kind == httpx.KindAudio && m.MIME == "audio/wav":
		return map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": m.Base64(), "format": "wav"}}, ""
	case m.Kind == httpx.KindAudio && m.MIME == "audio/mpeg":
		return map[string]any{"type": "input_audio", "input_audio": map[string]string{"data": m.Base64(), "format": "mp3"}}, ""
	}
	return nil, "[" + string(m.Kind) + " omitted]"
}

func (p *Provider) messages(ctx context.Context, req ext.ModelRequest, names httpx.Names) []message {
	var out []message
	if system := httpx.System(req); system != "" {
		out = append(out, message{Role: "system", Content: &system})
	}
	for _, m := range req.Messages {
		next := message{Role: string(m.Role)}
		var text strings.Builder
		var rich []any
		for _, part := range m.Parts {
			if part.Attachment != nil {
				item, note := media(ctx, req, m.Role, part.Attachment)
				if item != nil {
					rich = append(rich, item)
				} else {
					text.WriteString(note)
					rich = append(rich, map[string]string{"type": "text", "text": note})
				}
				continue
			}
			if part.ToolResult != nil {
				out = append(out, message{Role: "tool", ToolCallID: part.ToolResult.CallID, Content: &part.ToolResult.Content})
				continue
			}
			if part.ToolCall != nil {
				args, _ := httpx.Args(string(part.ToolCall.Args))
				next.ToolCalls = append(next.ToolCalls, call{ID: part.ToolCall.ID, Type: "function",
					Function: function{Name: names.Wire(part.ToolCall.Name), Arguments: string(args)}})
			}
			if p.reasonField != "" && m.Role == core.RoleAssistant {
				if reasoning, ok := httpx.ReadSignature(p.Name(), part); ok {
					next.Reasoning += reasoning
				}
			}
			text.WriteString(part.Text)
			if part.Text != "" {
				rich = append(rich, map[string]string{"type": "text", "text": part.Text})
			}
		}
		hasMedia := false
		for _, r := range rich {
			if _, isText := r.(map[string]string); !isText {
				hasMedia = true
			}
		}
		if hasMedia {
			next.Parts = rich
		} else if text.Len() != 0 {
			s := text.String()
			next.Content = &s
		}
		if next.Content != nil || len(next.Parts) > 0 || len(next.ToolCalls) > 0 || next.Reasoning != "" {
			out = append(out, next)
		}
	}
	return out
}

type generation struct {
	Model   string
	Choices []struct {
		Message      message
		FinishReason string `json:"finish_reason"`
	}
	Usage struct {
		Input        int `json:"prompt_tokens"`
		Output       int `json:"completion_tokens"`
		InputDetails struct {
			Cached int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
		OutputDetails struct {
			Reasoning int `json:"reasoning_tokens"`
		} `json:"completion_tokens_details"`
	}
}

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	model, err := httpx.Model(req.Models, p.Name())
	if err != nil {
		return ext.ModelResponse{}, err
	}
	names := httpx.ToolNames(req)
	body := map[string]any{"model": model, "messages": p.messages(ctx, req, names), "stream": false}
	if req.MaxOutputTokens > 0 {
		field := "max_completion_tokens"
		if p.legacy {
			field = "max_tokens"
		}
		body[field] = req.MaxOutputTokens
	}
	if req.Thinking != "" && req.Thinking != "off" {
		switch p.reasonField {
		case "thinking":
			body["thinking"] = map[string]string{"type": "enabled"}
		case "reasoning_effort":
			body["reasoning_effort"] = req.Thinking
		case "":
			if strings.HasPrefix(model, "gpt-5") || strings.HasPrefix(model, "o") {
				body["reasoning_effort"] = req.Thinking
			}
		}
	} else if p.reasonField == "thinking" && req.Thinking == "off" {
		body["thinking"] = map[string]string{"type": "disabled"}
	}
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range httpx.SortedTools(req.Tools) {
			tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
				"name": names.Wire(t.Name), "description": t.Description, "parameters": httpx.Schema(t.Schema)}})
		}
		body["tools"] = tools
	}
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	var wire generation
	if err := p.client.Post(ctx, "/chat/completions", body, &wire); err != nil {
		return ext.ModelResponse{}, err
	}
	u := wire.Usage
	resp := ext.ModelResponse{Model: wire.Model, Message: core.Message{Role: core.RoleAssistant},
		Usage: httpx.Usage(u.Input, u.InputDetails.Cached, u.Output-u.OutputDetails.Reasoning, u.OutputDetails.Reasoning)}
	if resp.Model == "" {
		resp.Model = model
	}
	if len(wire.Choices) == 0 {
		return resp, &ext.ProviderError{Provider: p.Name(), Err: errors.New("chat response has no choices")}
	}
	c := wire.Choices[0]
	resp.Truncated = c.FinishReason != "stop" && c.FinishReason != "tool_calls"
	if c.Message.Reasoning != "" && p.reasonField != "" {
		resp.Message.Parts = append(resp.Message.Parts, core.Part{Signature: httpx.Signature(p.Name(), c.Message.Reasoning)})
	}
	if c.Message.Content != nil && *c.Message.Content != "" {
		resp.Message.Parts = append(resp.Message.Parts, core.Part{Text: *c.Message.Content})
	}
	for _, t := range c.Message.ToolCalls {
		name, known := names.Original(t.Function.Name)
		args, valid := httpx.Args(t.Function.Arguments)
		resp.Truncated = resp.Truncated || !known || !valid || t.ID == ""
		resp.Message.Parts = append(resp.Message.Parts, core.Part{ToolCall: &core.ToolCall{ID: t.ID, Name: name, Args: args}})
	}
	return resp, nil
}

var _ ext.Provider = (*Provider)(nil)
