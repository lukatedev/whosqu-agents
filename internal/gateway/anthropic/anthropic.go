// Package anthropic implements the Anthropic Messages API.
package anthropic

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

const BaseURL = "https://api.anthropic.com/v1"

type Provider struct{ client httpx.Client }

func New(baseURL, key string, client *http.Client) *Provider {
	if baseURL == "" {
		baseURL = BaseURL
	}
	headers := make(http.Header)
	headers.Set("X-Api-Key", key)
	headers.Set("Anthropic-Version", "2023-06-01")
	return &Provider{client: httpx.Client{Provider: "anthropic", BaseURL: baseURL, Headers: headers, HTTP: client}}
}

func (*Provider) Name() string { return "anthropic" }

type cacheControl struct {
	Type string `json:"type"`
}

type source struct {
	Type      string `json:"type"`
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

type block struct {
	Type         string          `json:"type"`
	Source       *source         `json:"source,omitempty"`
	Text         string          `json:"text,omitempty"`
	ID           string          `json:"id,omitempty"`
	Name         string          `json:"name,omitempty"`
	Input        json.RawMessage `json:"input,omitempty"`
	ToolUseID    string          `json:"tool_use_id,omitempty"`
	Content      *string         `json:"content,omitempty"`
	IsError      bool            `json:"is_error,omitempty"`
	Thinking     string          `json:"thinking,omitempty"`
	Signature    string          `json:"signature,omitempty"`
	Data         string          `json:"data,omitempty"`
	CacheControl *cacheControl   `json:"cache_control,omitempty"`
}

type message struct {
	Role    string  `json:"role"`
	Content []block `json:"content"`
}

func messages(ctx context.Context, req ext.ModelRequest, names httpx.Names) []message {
	out := make([]message, 0, len(req.Messages))
	for _, m := range req.Messages {
		next := message{Role: "user"}
		if m.Role == core.RoleAssistant {
			next.Role = "assistant"
		}
		for _, p := range m.Parts {
			var b block
			if raw, ok := httpx.ReadSignature("anthropic", p); ok && next.Role == "assistant" &&
				json.Unmarshal([]byte(raw), &b) == nil &&
				((b.Type == "thinking" && b.Signature != "") || (b.Type == "redacted_thinking" && b.Data != "")) {
				next.Content = append(next.Content, b)
				continue
			}
			switch {
			case p.ToolCall != nil:
				args, _ := httpx.Args(string(p.ToolCall.Args))
				b = block{Type: "tool_use", ID: p.ToolCall.ID, Name: names.Wire(p.ToolCall.Name), Input: args}
			case p.ToolResult != nil:
				b = block{Type: "tool_result", ToolUseID: p.ToolResult.CallID, Content: &p.ToolResult.Content, IsError: p.ToolResult.IsError}
			case p.Attachment != nil:
				b = attachment(ctx, req, next.Role, p.Attachment)
			case p.Text != "":
				b = block{Type: "text", Text: p.Text}
			default:
				continue
			}
			next.Content = append(next.Content, b)
		}
		if len(next.Content) == 0 {
			continue
		}
		if len(out) > 0 && out[len(out)-1].Role == next.Role {
			out[len(out)-1].Content = append(out[len(out)-1].Content, next.Content...)
		} else {
			out = append(out, next)
		}
	}
	return out
}

// attachment converts an attachment to an image or document block. Audio and
// anything unreadable or unsupported becomes a text note.
func attachment(ctx context.Context, req ext.ModelRequest, role string, a *core.Attachment) block {
	m := httpx.ResolveAttachment(ctx, req.Identity, a)
	if m.Note == "" && role == "user" {
		switch m.Kind {
		case httpx.KindImage:
			return block{Type: "image", Source: &source{Type: "base64", MediaType: m.MIME, Data: m.Base64()}}
		case httpx.KindPDF:
			return block{Type: "document", Source: &source{Type: "base64", MediaType: m.MIME, Data: m.Base64()}}
		}
	}
	note := m.Note
	if note == "" {
		note = "[" + string(m.Kind) + " omitted]"
	}
	return block{Type: "text", Text: note}
}

type generation struct {
	Model      string
	Content    []block
	StopReason string `json:"stop_reason"`
	Usage      struct {
		Input         int `json:"input_tokens"`
		Output        int `json:"output_tokens"`
		CacheRead     int `json:"cache_read_input_tokens"`
		CacheCreation int `json:"cache_creation_input_tokens"`
		Thinking      int `json:"thinking_tokens"`
	}
}

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	model, err := httpx.Model(req.Models, p.Name())
	if err != nil {
		return ext.ModelResponse{}, err
	}
	names := httpx.ToolNames(req)
	maxOutput := req.MaxOutputTokens
	if maxOutput <= 0 {
		maxOutput = 4096
	}
	body := map[string]any{"model": model, "messages": messages(ctx, req, names), "max_tokens": maxOutput}
	cache := &cacheControl{Type: "ephemeral"}
	var system []block
	if req.SystemStatic != "" {
		system = append(system, block{Type: "text", Text: req.SystemStatic, CacheControl: cache})
	}
	if req.SystemDynamic != "" {
		system = append(system, block{Type: "text", Text: req.SystemDynamic})
	}
	if len(system) > 0 {
		body["system"] = system
	}
	if len(req.Tools) > 0 {
		ordered := httpx.SortedTools(req.Tools)
		tools := make([]map[string]any, 0, len(ordered))
		for _, t := range ordered {
			tools = append(tools, map[string]any{"name": names.Wire(t.Name), "description": t.Description, "input_schema": httpx.Schema(t.Schema)})
		}
		tools[len(tools)-1]["cache_control"] = cache
		body["tools"] = tools
	}
	if budget, enabled := map[string]int{"low": 1024, "medium": 4096, "high": 8192}[req.Thinking]; enabled {
		if strings.Contains(model, "opus-4-6") || strings.Contains(model, "sonnet-4-6") || strings.Contains(model, "opus-4-7") {
			body["thinking"] = map[string]string{"type": "adaptive"}
			body["output_config"] = map[string]string{"effort": req.Thinking}
		} else {
			if maxOutput <= 1024 {
				return ext.ModelResponse{}, &ext.ProviderError{Provider: p.Name(), NeverSent: true, Err: errors.New("Anthropic thinking requires max_tokens greater than 1024")}
			}
			body["thinking"] = map[string]any{"type": "enabled", "budget_tokens": min(budget, maxOutput-1)}
		}
	}
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	var wire generation
	if err := p.client.Post(ctx, "/messages", body, &wire); err != nil {
		return ext.ModelResponse{}, err
	}
	u := wire.Usage
	resp := ext.ModelResponse{Model: wire.Model, Message: core.Message{Role: core.RoleAssistant},
		Usage:     httpx.Usage(u.Input+u.CacheRead+u.CacheCreation, u.CacheRead, u.Output-u.Thinking, u.Thinking),
		Truncated: wire.StopReason != "end_turn" && wire.StopReason != "tool_use" && wire.StopReason != "stop_sequence"}
	if resp.Model == "" {
		resp.Model = model
	}
	for _, b := range wire.Content {
		switch b.Type {
		case "text":
			resp.Message.Parts = append(resp.Message.Parts, core.Part{Text: b.Text})
		case "tool_use":
			name, known := names.Original(b.Name)
			args, valid := httpx.Args(string(b.Input))
			resp.Truncated = resp.Truncated || !known || !valid || b.ID == ""
			resp.Message.Parts = append(resp.Message.Parts, core.Part{ToolCall: &core.ToolCall{ID: b.ID, Name: name, Args: args}})
		case "thinking", "redacted_thinking":
			raw, err := json.Marshal(b)
			if err != nil {
				return resp, err
			}
			resp.Message.Parts = append(resp.Message.Parts, core.Part{Signature: httpx.Signature(p.Name(), string(raw))})
		}
	}
	return resp, nil
}

var _ ext.Provider = (*Provider)(nil)
