package gateway

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"regexp"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/gateway/anthropic"
	"github.com/lukatedev/whosqu-agents/internal/gateway/gemini"
	"github.com/lukatedev/whosqu-agents/internal/gateway/httpx"
	"github.com/lukatedev/whosqu-agents/internal/gateway/openai"
	"github.com/lukatedev/whosqu-agents/internal/gateway/responses"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func requestBody(t *testing.T, r *http.Request) map[string]any {
	t.Helper()
	var body map[string]any
	if r.Method != http.MethodPost || json.NewDecoder(r.Body).Decode(&body) != nil {
		t.Errorf("invalid JSON POST to %s", r.URL.Path)
	}
	return body
}

func object(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func items(v any) []any {
	a, _ := v.([]any)
	return a
}

func field(v any, keys ...string) any {
	for _, key := range keys {
		v = object(v)[key]
	}
	return v
}

func TestGeminiHTTP_GenerateToolsGroundingEmbedAndStripsForeignSignature(t *testing.T) {
	// P2 Gemini REST and finding 1.9: only Gemini signatures survive replay.
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := requestBody(t, r)
		if r.Header.Get("X-Goog-Api-Key") != "synthetic-key" || r.URL.RawQuery != "" {
			t.Error("Gemini credential was carried incorrectly")
		}
		switch r.URL.Path {
		case "/v1beta/models/gemini-test:generateContent":
			wire, _ := json.Marshal(body)
			if strings.Contains(string(wire), "foreign-signature") || !strings.Contains(string(wire), `"thoughtSignature":"QUJD"`) {
				t.Errorf("incorrect signature replay: %s", wire)
			}
			if len(items(body["tools"])) != 2 || field(items(body["tools"])[1], "googleSearch") == nil ||
				field(body, "generationConfig", "maxOutputTokens") != float64(2048) {
				t.Errorf("wrong Gemini generate request: %v", body)
			}
			_, _ = io.WriteString(w, `{
				"candidates":[{"finishReason":"STOP","content":{"role":"model","parts":[
					{"text":"answer"},{"thought":true,"text":"hidden"},
					{"functionCall":{"name":"lookup","args":{"key":"sample"}},"thoughtSignature":"REVG"}
				]},"groundingMetadata":{"webSearchQueries":["sample"],"groundingChunks":[{"web":{"title":"Fixture","uri":"https://example.invalid/source"}}]}}],
				"usageMetadata":{"promptTokenCount":11,"cachedContentTokenCount":3,"candidatesTokenCount":5,"thoughtsTokenCount":7}}`)
		case "/v1beta/models/embedding-test:embedContent":
			if body["taskType"] != "RETRIEVAL_QUERY" || body["model"] != "models/embedding-test" {
				t.Errorf("wrong Gemini embed request: %v", body)
			}
			_, _ = io.WriteString(w, `{"embedding":{"values":[0.25,-0.5]}}`)
		default:
			t.Errorf("unexpected Gemini endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	p := gemini.New(server.URL+"/v1beta", "synthetic-key", server.Client())
	req := ext.ModelRequest{Models: []string{"gemini/gemini-test"}, Grounding: true, MaxOutputTokens: 2048, Tools: []core.ToolDef{{Name: "lookup"}},
		Messages: []core.Message{{Role: core.RoleAssistant, Parts: []core.Part{
			{Text: "previous", Signature: []byte("openai:foreign-signature")},
			{Text: "same provider", Signature: []byte("gemini:QUJD")},
			{Signature: []byte("responses:foreign-signature")},
		}}}}
	res, err := p.Generate(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Message.Parts) != 2 || len(res.Sources) != 1 || res.SearchQueries != 1 || res.Truncated ||
		res.Usage != (core.Usage{InputTokens: 11, CachedTokens: 3, OutputTokens: 5, ThinkingTokens: 7}) {
		t.Fatalf("incorrect Gemini normalization: %+v", res)
	}
	part := res.Message.Parts[1]
	if part.ToolCall == nil || part.ToolCall.Name != "lookup" || part.ToolCall.ID == "" ||
		string(part.ToolCall.Args) != `{"key":"sample"}` || string(part.Signature) != "gemini:REVG" {
		t.Fatalf("incorrect Gemini tool result: %+v", part)
	}
	emb, err := p.Embed(t.Context(), ext.EmbedRequest{Model: "gemini/embedding-test", Query: true, Texts: []string{"one", "two"}})
	if err != nil || emb.Dim != 2 || !reflect.DeepEqual(emb.Vectors, [][]float32{{.25, -.5}, {.25, -.5}}) {
		t.Fatalf("Gemini embeddings: %+v, %v", emb, err)
	}
}

func TestAnthropicMessages_ToolUsePromptCacheBreakpointsAndThinking(t *testing.T) {
	// P2 Anthropic Messages: stable tool and system breakpoints plus thinking replay.
	var calls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := requestBody(t, r)
		if r.URL.Path != "/v1/messages" || r.Header.Get("X-Api-Key") != "synthetic-key" || r.Header.Get("Anthropic-Version") != "2023-06-01" {
			t.Error("wrong Anthropic endpoint or headers")
		}
		system, tools := items(body["system"]), items(body["tools"])
		if len(system) != 2 || field(system[0], "cache_control", "type") != "ephemeral" ||
			field(system[0], "text") != "stable" || field(system[1], "text") != "per turn" ||
			field(system[1], "cache_control") != nil {
			t.Errorf("wrong Anthropic system breakpoint: %v", system)
		}
		if len(tools) != 2 || field(tools[0], "name") != "alpha" || field(tools[1], "name") != "zeta" ||
			field(tools[0], "cache_control") != nil || field(tools[1], "cache_control", "type") != "ephemeral" {
			t.Errorf("wrong Anthropic tool ordering/breakpoint: %v", tools)
		}
		if field(body, "thinking", "budget_tokens") != float64(1024) {
			t.Errorf("wrong Anthropic thinking configuration: %v", body["thinking"])
		}
		if calls.Add(1) == 2 {
			msgs := items(body["messages"])
			if len(msgs) != 3 {
				t.Errorf("incorrect Anthropic replay: %v", msgs)
			} else {
				assistant, tool := items(field(msgs[1], "content")), items(field(msgs[2], "content"))
				if len(assistant) != 2 || field(assistant[0], "signature") != "provider-signature" ||
					len(tool) != 1 || field(tool[0], "tool_use_id") != "call_1" || field(tool[0], "content") != "done" {
					t.Errorf("incorrect Anthropic tool/thinking replay: %v / %v", assistant, tool)
				}
			}
		}
		_, _ = io.WriteString(w, `{"model":"claude-test","stop_reason":"tool_use","content":[
			{"type":"thinking","thinking":"private reasoning","signature":"provider-signature"},
			{"type":"tool_use","id":"call_1","name":"alpha","input":{"query":"sample"}}
			],"usage":{"input_tokens":2,"cache_creation_input_tokens":5,"cache_read_input_tokens":7,"output_tokens":19,"thinking_tokens":13}}`)
	}))
	defer server.Close()
	p := anthropic.New(server.URL+"/v1", "synthetic-key", server.Client())
	req := ext.ModelRequest{Models: []string{"anthropic/claude-test"}, SystemStatic: "stable", SystemDynamic: "per turn",
		Tools: []core.ToolDef{{Name: "zeta"}, {Name: "alpha"}}, MaxOutputTokens: 2048, Thinking: "low",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "sample"}}}}}
	res, err := p.Generate(t.Context(), req)
	if err != nil || res.Truncated || len(res.Message.Parts) != 2 ||
		res.Usage != (core.Usage{InputTokens: 14, CachedTokens: 7, OutputTokens: 6, ThinkingTokens: 13}) {
		t.Fatalf("Anthropic normalization: %+v, %v", res, err)
	}
	if part := res.Message.Parts[1]; part.ToolCall == nil || part.ToolCall.Name != "alpha" || part.ToolCall.ID != "call_1" ||
		req.Tools[0].Name != "zeta" || res.Message.Parts[0].Text != "" {
		t.Fatalf("Anthropic output or request mutation: %+v", res)
	}
	req.Messages = append(req.Messages, res.Message, core.Message{Role: core.RoleTool,
		Parts: []core.Part{{ToolResult: &core.ToolResult{CallID: "call_1", Name: "alpha", Content: "done"}}}})
	if _, err := p.Generate(t.Context(), req); err != nil {
		t.Fatal(err)
	}
}

func TestOpenAIChatAndResponses_MaxCompletionTokensReasoningBillingAndWireName(t *testing.T) {
	// Findings 1.2, 1.3, 1.4, 1.6, 1.8: stateless replay, token cap, usage,
	// append-safe malformed arguments and collision-free wire names.
	longName := "mcp:fixture:" + strings.Repeat("long.name:", 9)
	var responseCalls atomic.Int32
	wireName := regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := requestBody(t, r)
		if r.Header.Get("Authorization") != "Bearer synthetic-key" {
			t.Error("missing bearer authentication")
		}
		names := make(map[string]bool)
		var mapped string
		for _, tool := range items(body["tools"]) {
			name, _ := field(tool, "function", "name").(string)
			if r.URL.Path == "/v1/responses" {
				name, _ = field(tool, "name").(string)
			}
			if !wireName.MatchString(name) || names[name] {
				t.Errorf("invalid or duplicate wire name %q", name)
			}
			names[name] = true
			if strings.HasPrefix(name, "t_") {
				mapped = name
			}
		}
		if len(names) != 3 || !names["a__b"] || mapped == "" {
			t.Errorf("incorrect wire mappings: %v", names)
		}
		switch r.URL.Path {
		case "/v1/chat/completions":
			if body["max_completion_tokens"] != float64(256) || body["max_tokens"] != nil || body["reasoning_effort"] != "medium" {
				t.Errorf("incorrect Chat Completions parameters: %v", body)
			}
			_, _ = fmt.Fprintf(w, `{"choices":[{"finish_reason":"tool_calls","message":{"tool_calls":[
				{"id":"call_chat","type":"function","function":{"name":%q,"arguments":"{"}}]}}],
				"usage":{"prompt_tokens":20,"prompt_tokens_details":{"cached_tokens":5},
				"completion_tokens":10,"completion_tokens_details":{"reasoning_tokens":4}}}`, mapped)
		case "/v1/responses":
			if body["store"] != false || !reflect.DeepEqual(body["include"], []any{"reasoning.encrypted_content"}) ||
				body["max_output_tokens"] != float64(256) || field(body, "reasoning", "effort") != "medium" {
				t.Errorf("incorrect Responses parameters: %v", body)
			}
			if responseCalls.Add(1) == 2 {
				input := items(body["input"])
				var replay, result bool
				for _, i := range input {
					if field(i, "type") == "reasoning" && field(i, "encrypted_content") == "cipher-fixture" {
						replay = true
					}
					if field(i, "type") == "function_call_output" && field(i, "call_id") == "call_responses" {
						result = true
					}
				}
				if !replay || !result {
					t.Errorf("missing Responses reasoning or tool output replay: %v", input)
				}
			}
			_, _ = io.WriteString(w, `{"status":"completed","output":[
				{"type":"reasoning","id":"rs_1","summary":[],"encrypted_content":"cipher-fixture"},
				{"type":"function_call","status":"completed","call_id":"call_responses","name":"a__b","arguments":"{}"}
			],"usage":{"input_tokens":20,"input_tokens_details":{"cached_tokens":5},
			"output_tokens":10,"output_tokens_details":{"reasoning_tokens":4}}}`)
		default:
			t.Errorf("unexpected OpenAI endpoint %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()

	req := ext.ModelRequest{Models: []string{"gpt-5-test"}, MaxOutputTokens: 256, Thinking: "medium",
		Tools:    []core.ToolDef{{Name: "a.b"}, {Name: "a__b"}, {Name: longName}},
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "sample"}}}}}
	wantCost := int64(100) // 15 fresh*3 + 5 cached*1 + 10 completion*5.
	price := Price{Input: 3_000_000, CachedInput: 1_000_000, Output: 5_000_000}
	for _, provider := range []ext.Provider{openai.New(server.URL+"/v1", "synthetic-key", server.Client()), responses.New(server.URL+"/v1", "synthetic-key", server.Client())} {
		t.Run(provider.Name(), func(t *testing.T) {
			res, err := provider.Generate(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			cost, err := price.cost(res.Usage, 0)
			if err != nil || cost != wantCost || res.Usage.OutputTokens != 6 || res.Usage.ThinkingTokens != 4 {
				t.Fatalf("incorrect reasoning billing: %+v, cost %d, %v", res.Usage, cost, err)
			}
			if _, err := json.Marshal(res.Message); err != nil {
				t.Fatalf("transcript cannot be appended: %v", err)
			}
			if provider.Name() == "openai" {
				if !res.Truncated || len(res.Message.Parts) != 1 || !json.Valid(res.Message.Parts[0].ToolCall.Args) ||
					res.Message.Parts[0].ToolCall.Name == "a__b" {
					t.Fatalf("malformed chat arguments or wire name: %+v", res)
				}
			} else {
				if res.Truncated || len(res.Message.Parts) != 2 || res.Message.Parts[1].ToolCall.Name != "a__b" {
					t.Fatalf("unexpected Responses output: %+v", res)
				}
				replay := req
				replay.Messages = append(replay.Messages, res.Message, core.Message{Role: core.RoleTool,
					Parts: []core.Part{{ToolResult: &core.ToolResult{CallID: "call_responses", Name: "a__b", Content: "done"}}}})
				if _, err := provider.Generate(t.Context(), replay); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
	names := httpx.ToolNames(req)
	if names.Wire("a.b") == names.Wire("a__b") || names.Wire(longName) == names.Wire("a.b") {
		t.Fatal("tool name collision")
	}
	for _, tool := range req.Tools {
		if name, ok := names.Original(names.Wire(tool.Name)); !ok || name != tool.Name {
			t.Fatalf("wire mapping does not round trip %q", tool.Name)
		}
	}
}
