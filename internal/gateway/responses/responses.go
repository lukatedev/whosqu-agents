// Package responses implements OpenAI's stateless Responses API.
package responses

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const BaseURL = "https://api.openai.com/v1"

type Provider struct{ client httpx.Client }

func New(baseURL, key string, client *http.Client) *Provider {
	if baseURL == "" {
		baseURL = BaseURL
	}
	return &Provider{client: httpx.Client{Provider: "responses", BaseURL: baseURL, HTTP: client, Headers: httpx.Bearer(key)}}
}

func (*Provider) Name() string { return "responses" }

type content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
	Filename string `json:"filename,omitempty"`
	FileData string `json:"file_data,omitempty"`
}

type item struct {
	Type             string          `json:"type"`
	ID               string          `json:"id,omitempty"`
	Role             string          `json:"role,omitempty"`
	Status           string          `json:"status,omitempty"`
	Content          []content       `json:"content,omitempty"`
	CallID           string          `json:"call_id,omitempty"`
	Name             string          `json:"name,omitempty"`
	Arguments        string          `json:"arguments,omitempty"`
	Output           *string         `json:"output,omitempty"`
	EncryptedContent string          `json:"encrypted_content,omitempty"`
	Summary          json.RawMessage `json:"summary,omitempty"`
}

// attachment converts an attachment to a Responses content item, or to a text
// note when the type is unsupported, unreadable or not from the user.
func attachment(ctx context.Context, req ext.ModelRequest, role core.Role, a *core.Attachment) content {
	m := httpx.ResolveAttachment(ctx, req.Identity, a)
	typ := "input_text"
	if role == core.RoleAssistant {
		typ = "output_text"
	}
	if m.Note == "" && role == core.RoleUser {
		switch m.Kind {
		case httpx.KindImage:
			return content{Type: "input_image", ImageURL: m.DataURL()}
		case httpx.KindPDF:
			return content{Type: "input_file", Filename: m.Name, FileData: m.DataURL()}
		}
	}
	note := m.Note
	if note == "" {
		note = "[" + string(m.Kind) + " omitted]"
	}
	return content{Type: typ, Text: note}
}

func input(ctx context.Context, req ext.ModelRequest, names httpx.Names) []item {
	out := make([]item, 0, len(req.Messages))
	for _, m := range req.Messages {
		for _, p := range m.Parts {
			var w item
			if m.Role == core.RoleAssistant {
				raw, ok := httpx.ReadSignature("responses", p)
				if ok && json.Unmarshal([]byte(raw), &w) == nil && w.Type == "reasoning" && w.EncryptedContent != "" {
					out = append(out, item{Type: w.Type, ID: w.ID, Summary: w.Summary, EncryptedContent: w.EncryptedContent})
				}
			}
			if p.Attachment != nil {
				out = append(out, item{Type: "message", Role: string(m.Role), Content: []content{attachment(ctx, req, m.Role, p.Attachment)}})
			}
			if p.Text != "" {
				typ := "input_text"
				if m.Role == core.RoleAssistant {
					typ = "output_text"
				}
				out = append(out, item{Type: "message", Role: string(m.Role), Content: []content{{Type: typ, Text: p.Text}}})
			}
			if p.ToolCall != nil {
				args, _ := httpx.Args(string(p.ToolCall.Args))
				out = append(out, item{Type: "function_call", CallID: p.ToolCall.ID, Name: names.Wire(p.ToolCall.Name), Arguments: string(args)})
			}
			if p.ToolResult != nil {
				out = append(out, item{Type: "function_call_output", CallID: p.ToolResult.CallID, Output: &p.ToolResult.Content})
			}
		}
	}
	return out
}

type generation struct {
	Model, Status string
	Output        []item
	Usage         struct {
		Input        int `json:"input_tokens"`
		Output       int `json:"output_tokens"`
		InputDetails struct {
			Cached int `json:"cached_tokens"`
		} `json:"input_tokens_details"`
		OutputDetails struct {
			Reasoning int `json:"reasoning_tokens"`
		} `json:"output_tokens_details"`
	}
}

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	model, err := httpx.Model(req.Models, p.Name())
	if err != nil {
		return ext.ModelResponse{}, err
	}
	names := httpx.ToolNames(req)
	body := map[string]any{"model": model, "input": input(ctx, req, names), "store": false,
		"include": []string{"reasoning.encrypted_content"}}
	if instructions := httpx.System(req); instructions != "" {
		body["instructions"] = instructions
	}
	if req.MaxOutputTokens > 0 {
		body["max_output_tokens"] = req.MaxOutputTokens
	}
	if req.Thinking != "" && req.Thinking != "off" {
		body["reasoning"] = map[string]string{"effort": req.Thinking}
	}
	if len(req.Tools) > 0 {
		var tools []any
		for _, t := range httpx.SortedTools(req.Tools) {
			tools = append(tools, map[string]any{"type": "function", "name": names.Wire(t.Name),
				"description": t.Description, "parameters": httpx.Schema(t.Schema), "strict": false})
		}
		body["tools"] = tools
	}
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	var wire generation
	if err := p.client.Post(ctx, "/responses", body, &wire); err != nil {
		return ext.ModelResponse{}, err
	}
	u := wire.Usage
	resp := ext.ModelResponse{Model: wire.Model, Message: core.Message{Role: core.RoleAssistant},
		Usage:     httpx.Usage(u.Input, u.InputDetails.Cached, u.Output-u.OutputDetails.Reasoning, u.OutputDetails.Reasoning),
		Truncated: wire.Status != "completed"}
	if resp.Model == "" {
		resp.Model = model
	}
	if wire.Status != "completed" && wire.Status != "incomplete" {
		return resp, &ext.ProviderError{Provider: p.Name(), Err: errors.New("Responses request did not complete"), Retryable: wire.Status == "failed"}
	}
	for _, w := range wire.Output {
		switch w.Type {
		case "reasoning":
			if w.EncryptedContent == "" {
				continue
			}
			raw, err := json.Marshal(item{Type: w.Type, ID: w.ID, Summary: w.Summary, EncryptedContent: w.EncryptedContent})
			if err != nil {
				return resp, err
			}
			resp.Message.Parts = append(resp.Message.Parts, core.Part{Signature: httpx.Signature(p.Name(), string(raw))})
		case "message":
			for _, block := range w.Content {
				if block.Type == "output_text" {
					resp.Message.Parts = append(resp.Message.Parts, core.Part{Text: block.Text})
				}
			}
		case "function_call":
			name, known := names.Original(w.Name)
			args, valid := httpx.Args(w.Arguments)
			resp.Truncated = resp.Truncated || !valid || !known || w.CallID == "" || (w.Status != "" && w.Status != "completed")
			resp.Message.Parts = append(resp.Message.Parts, core.Part{ToolCall: &core.ToolCall{ID: w.CallID, Name: name, Args: args}})
		}
	}
	return resp, nil
}

var _ ext.Provider = (*Provider)(nil)
