// Package gemini implements Gemini v1beta using the JSON REST API.
package gemini

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"regexp"
	"strings"

	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

const BaseURL = "https://generativelanguage.googleapis.com/v1beta"

type Provider struct{ client httpx.Client }

func New(baseURL, key string, client *http.Client) *Provider {
	if baseURL == "" {
		baseURL = BaseURL
	}
	headers := make(http.Header)
	headers.Set("X-Goog-Api-Key", key)
	return &Provider{client: httpx.Client{Provider: "gemini", BaseURL: baseURL, Headers: headers, HTTP: client}}
}

func (*Provider) Name() string { return "gemini" }

type part struct {
	Text             string            `json:"text,omitempty"`
	Thought          bool              `json:"thought,omitempty"`
	ThoughtSignature string            `json:"thoughtSignature,omitempty"`
	FunctionCall     *functionCall     `json:"functionCall,omitempty"`
	FunctionResponse *functionResponse `json:"functionResponse,omitempty"`
	InlineData       *inlineData       `json:"inlineData,omitempty"`
}

type inlineData struct {
	MIMEType string `json:"mimeType"`
	Data     string `json:"data"`
}

type functionCall struct {
	ID   string          `json:"id,omitempty"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args,omitempty"`
}

type functionResponse struct {
	ID       string         `json:"id,omitempty"`
	Name     string         `json:"name"`
	Response map[string]any `json:"response"`
}

type content struct {
	Role  string `json:"role,omitempty"`
	Parts []part `json:"parts"`
}

var modelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

func endpoint(model, method string) (string, error) {
	model = strings.TrimPrefix(model, "models/")
	if !modelPattern.MatchString(model) {
		return "", &ext.ProviderError{Provider: "gemini", NeverSent: true, Err: errors.New("invalid Gemini model")}
	}
	return "/models/" + model + ":" + method, nil
}

func (*Provider) contents(ctx context.Context, req ext.ModelRequest, names httpx.Names) []content {
	messages := make([]content, 0, len(req.Messages))
	for _, message := range req.Messages {
		out := content{Role: "user"}
		if message.Role == core.RoleAssistant {
			out.Role = "model"
		}
		for _, p := range message.Parts {
			wire := part{}
			if message.Role == core.RoleAssistant {
				wire.ThoughtSignature, _ = httpx.ReadSignature("gemini", p)
			}
			switch {
			case p.ToolCall != nil:
				args, _ := httpx.Args(string(p.ToolCall.Args))
				wire.FunctionCall = &functionCall{Name: names.Wire(p.ToolCall.Name), Args: args}
				// Gemini can omit IDs. Locally synthesized IDs are for transcript
				// correlation only and are omitted from the provider replay.
				if !strings.HasPrefix(p.ToolCall.ID, "gemini-local-") {
					wire.FunctionCall.ID = p.ToolCall.ID
				}
			case p.ToolResult != nil:
				wire.FunctionResponse = &functionResponse{Name: names.Wire(p.ToolResult.Name),
					Response: map[string]any{"output": p.ToolResult.Content, "is_error": p.ToolResult.IsError}}
				if !strings.HasPrefix(p.ToolResult.CallID, "gemini-local-") {
					wire.FunctionResponse.ID = p.ToolResult.CallID
				}
			case p.Attachment != nil:
				m := httpx.ResolveAttachment(ctx, req.Identity, p.Attachment)
				if m.Note != "" {
					wire.Text = m.Note
				} else {
					wire.InlineData = &inlineData{MIMEType: m.MIME, Data: m.Base64()}
				}
			case p.Text != "":
				wire.Text = p.Text
			case wire.ThoughtSignature == "":
				continue
			}
			out.Parts = append(out.Parts, wire)
		}
		if len(out.Parts) > 0 {
			messages = append(messages, out)
		}
	}
	return messages
}

type generation struct {
	ModelVersion string
	Candidates   []struct {
		Content           content
		FinishReason      string
		GroundingMetadata struct {
			WebSearchQueries []string
			GroundingChunks  []struct {
				Web struct{ Title, URI string }
			}
		}
	}
	UsageMetadata struct {
		PromptTokenCount, CachedContentTokenCount, CandidatesTokenCount, ThoughtsTokenCount int
	}
}

func (p *Provider) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	model, err := httpx.Model(req.Models, p.Name())
	if err != nil {
		return ext.ModelResponse{}, err
	}
	path, err := endpoint(model, "generateContent")
	if err != nil {
		return ext.ModelResponse{}, err
	}
	names := httpx.ToolNames(req)
	body := map[string]any{"contents": p.contents(ctx, req, names)}
	if system := httpx.System(req); system != "" {
		body["systemInstruction"] = content{Parts: []part{{Text: system}}}
	}
	var tools []any
	if len(req.Tools) > 0 {
		var functions []any
		for _, t := range httpx.SortedTools(req.Tools) {
			functions = append(functions, map[string]any{"name": names.Wire(t.Name), "description": t.Description, "parametersJsonSchema": httpx.Schema(t.Schema)})
		}
		tools = append(tools, map[string]any{"functionDeclarations": functions})
	}
	if req.Grounding {
		tools = append(tools, map[string]any{"googleSearch": struct{}{}})
	}
	if len(tools) > 0 {
		body["tools"] = tools
	}
	cfg := map[string]any{}
	if req.MaxOutputTokens > 0 {
		cfg["maxOutputTokens"] = req.MaxOutputTokens
	}
	if req.Thinking != "" {
		if strings.HasPrefix(model, "gemini-3") {
			level := strings.ToUpper(req.Thinking)
			if level == "OFF" {
				level = "LOW"
				if strings.Contains(model, "flash") {
					level = "MINIMAL"
				}
			}
			if level == "MEDIUM" && strings.Contains(model, "pro") {
				level = "HIGH"
			}
			cfg["thinkingConfig"] = map[string]any{"thinkingLevel": level}
		} else if n, ok := map[string]int{"off": 0, "low": 1024, "medium": 4096, "high": 8192}[req.Thinking]; ok {
			cfg["thinkingConfig"] = map[string]any{"thinkingBudget": n}
		}
	}
	if len(cfg) > 0 {
		body["generationConfig"] = cfg
	}
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	var wire generation
	if err := p.client.Post(ctx, path, body, &wire); err != nil {
		return ext.ModelResponse{}, err
	}
	u := wire.UsageMetadata
	response := ext.ModelResponse{Model: model, Message: core.Message{Role: core.RoleAssistant},
		Usage: httpx.Usage(u.PromptTokenCount, u.CachedContentTokenCount, u.CandidatesTokenCount, u.ThoughtsTokenCount)}
	if wire.ModelVersion != "" {
		response.Model = wire.ModelVersion
	}
	if len(wire.Candidates) == 0 {
		return response, &ext.ProviderError{Provider: p.Name(), Err: errors.New("Gemini returned no candidate")}
	}
	c := wire.Candidates[0]
	response.Truncated = c.FinishReason != "" && c.FinishReason != "STOP"
	for i, w := range c.Content.Parts {
		if w.Thought {
			continue
		}
		out := core.Part{Text: w.Text}
		if w.ThoughtSignature != "" {
			out.Signature = httpx.Signature(p.Name(), w.ThoughtSignature)
		}
		if fc := w.FunctionCall; fc != nil {
			name, known := names.Original(fc.Name)
			args, valid := httpx.Args(string(fc.Args))
			if len(fc.Args) == 0 {
				args, valid = json.RawMessage(`{}`), true
			}
			id := fc.ID
			if id == "" {
				hash := sha256.Sum256(fmt.Appendf(nil, "%s/%s/%s/%d/%d", req.Identity.Tenant,
					req.Identity.Conversation, req.Identity.Turn, len(req.Messages), i))
				id = fmt.Sprintf("gemini-local-%x", hash[:16])
			}
			out.ToolCall = &core.ToolCall{ID: id, Name: name, Args: args}
			response.Truncated = response.Truncated || !known || !valid
		}
		response.Message.Parts = append(response.Message.Parts, out)
	}
	response.SearchQueries = len(c.GroundingMetadata.WebSearchQueries)
	for _, chunk := range c.GroundingMetadata.GroundingChunks {
		if chunk.Web.URI != "" {
			response.Sources = append(response.Sources, ext.Source{Title: chunk.Web.Title, URL: chunk.Web.URI})
		}
	}
	return response, nil
}

func (p *Provider) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	model := strings.TrimPrefix(req.Model, "gemini/")
	path, err := endpoint(model, "embedContent")
	if err != nil {
		return ext.EmbedResponse{}, err
	}
	ctx, cancel := httpx.Timeout(ctx, req.Timeout)
	defer cancel()
	result := ext.EmbedResponse{Model: model, Vectors: make([][]float32, 0, len(req.Texts))}
	task := "RETRIEVAL_DOCUMENT"
	if req.Query {
		task = "RETRIEVAL_QUERY"
	}
	dim := httpx.EmbeddingDim(ctx)
	for _, input := range req.Texts {
		body := map[string]any{"model": "models/" + strings.TrimPrefix(model, "models/")}
		// Embedding 2 does not take taskType: the task is written in the text.
		switch {
		case !strings.Contains(model, "gemini-embedding-2"):
			body["taskType"] = task
		case req.Query:
			input = "task: search result | query: " + input
		default:
			input = "title: none | text: " + input
		}
		body["content"] = content{Parts: []part{{Text: input}}}
		if dim > 0 {
			body["outputDimensionality"] = dim
		}
		var wire struct {
			Embedding struct{ Values []float32 }
		}
		if err := p.client.Post(ctx, path, body, &wire); err != nil {
			var pe *ext.ProviderError
			if len(result.Vectors) > 0 && errors.As(err, &pe) {
				return ext.EmbedResponse{}, &ext.ProviderError{Provider: pe.Provider, Retryable: pe.Retryable, Err: pe.Err}
			}
			return ext.EmbedResponse{}, err
		}
		v := wire.Embedding.Values
		if result.Dim == 0 {
			result.Dim = len(v)
		}
		if len(v) == 0 || len(v) != result.Dim {
			return ext.EmbedResponse{}, errors.New("invalid Gemini embedding dimension")
		}
		for _, value := range v {
			if math.IsNaN(float64(value)) || math.IsInf(float64(value), 0) {
				return ext.EmbedResponse{}, errors.New("invalid Gemini embedding")
			}
		}
		result.Vectors = append(result.Vectors, v)
	}
	return result, nil
}

var _ ext.Provider = (*Provider)(nil)
