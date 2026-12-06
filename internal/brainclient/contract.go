// Package brainclient talks HTTP/JSON over a Unix socket to the stateless Python
// brain (brain/PROTOCOL.md) and serves the callbacks the brain makes to the
// engine. The brain never opens a database or calls a remote model by itself.
package brainclient

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Call is attached to every request. Identity stays in the engine. Token is short
// lived and lets the engine bind the brain's callbacks to Identity; the client
// issues it, so callers leave it empty.
type Call struct {
	Identity core.Identity `json:"-"`
}

// ParseRequest carries the exact bytes already read by Go from the tenant inbox.
type ParseRequest struct {
	Call
	Path string `json:"path"`
	Data []byte `json:"data"`
	MIME string `json:"mime"`
}

// ParseResponse is the document as Markdown.
type ParseResponse struct {
	Title    string `json:"title"`
	Markdown string `json:"markdown"`
}

// ChunkRequest splits text with a named strategy (heading or paragraph).
type ChunkRequest struct {
	Call
	Markdown  string `json:"markdown"`
	Strategy  string `json:"strategy"`
	MaxTokens int    `json:"max_tokens"`
}

// EmbedRequest embeds texts. Model is the name without provider.
type EmbedRequest struct {
	Call
	Model string   `json:"model"`
	Query bool     `json:"query"`
	Texts []string `json:"texts"`
}

// EmbedResponse records the model and dimension that produced the vectors.
type EmbedResponse struct {
	Model   string      `json:"model"`
	Dim     int         `json:"dim"`
	Vectors [][]float32 `json:"vectors"`
}

// ExtractRequest asks for memory operations from a transcript slice. The engine
// removes untrusted parts before sending it. In Existing, TargetID is the id of
// the memory.
type ExtractRequest struct {
	Call
	Messages []core.Message `json:"messages"`
	Existing []MemoryOp     `json:"existing"`
}

// ExtractResponse holds suggestions; the engine validates and applies them.
type ExtractResponse struct {
	Ops     []MemoryOp `json:"ops"`
	Episode string     `json:"episode"`
}

// SetupRequest runs the AI-assisted ingestion of one parsed document. MaxTokens
// caps the chunk size the model may choose.
type SetupRequest struct {
	Call
	Markdown  string `json:"markdown"`
	MaxTokens int    `json:"max_tokens"`
}

// EvalCase is a generated retrieval test.
type EvalCase struct {
	Question        string `json:"question"`
	ExpectedOrdinal int    `json:"expected_ordinal"` // -1: must be rejected
}

// SetupResponse is the chosen chunking plus the tests to evaluate it with. The
// engine indexes, runs the cases and leaves the document in draft on failure.
type SetupResponse struct {
	Strategy string     `json:"strategy"`
	Chunks   []Chunk    `json:"chunks"`
	Cases    []EvalCase `json:"cases"`
}

// EvalRequest scores retrieval results; Results[i] holds the ordinals returned
// for Cases[i].
type EvalRequest struct {
	Call
	Cases   []EvalCase `json:"cases"`
	Results [][]int    `json:"results"`
}

// EvalResponse is the score. Status is ready or draft.
type EvalResponse struct {
	Recall    float64 `json:"recall"`
	Rejection float64 `json:"rejection"`
	Passed    bool    `json:"passed"`
	Status    string  `json:"status"`
}

// Cursor is the number of lines of an export already consumed.
type Cursor struct {
	SHA256 string `json:"sha256"`
	Line   int    `json:"line"`
}

// ChatImportRequest reads one page of a chat export.
type ChatImportRequest struct {
	Call
	Path     string  `json:"path"`
	Data     []byte  `json:"data"`
	Cursor   *Cursor `json:"cursor,omitempty"`
	MaxLines int     `json:"max_lines"`
}

// ChatMessage is one message of an export.
type ChatMessage struct {
	Line   int    `json:"line"`
	Sender string `json:"sender"`
	Text   string `json:"text"`
}

// ChatImportResponse is a page; the engine stores Cursor once it was used.
type ChatImportResponse struct {
	SHA256     string        `json:"sha256"`
	Cursor     Cursor        `json:"cursor"`
	TotalLines int           `json:"total_lines"`
	Messages   []ChatMessage `json:"messages"`
}

// Client is the brain API.
type Client interface {
	Parse(ctx context.Context, req ParseRequest) (ParseResponse, error)
	Chunk(ctx context.Context, req ChunkRequest) ([]Chunk, error)
	Embed(ctx context.Context, req EmbedRequest) (EmbedResponse, error)
	Extract(ctx context.Context, req ExtractRequest) (ExtractResponse, error)
	Setup(ctx context.Context, req SetupRequest) (SetupResponse, error)
	Eval(ctx context.Context, req EvalRequest) (EvalResponse, error)
	ChatImport(ctx context.Context, req ChatImportRequest) (ChatImportResponse, error)
}
