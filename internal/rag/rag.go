// Package rag owns document collections, chunks and retrieval, separate from
// memory. Collection ACLs are applied in SQL before ranking.
package rag

import (
	"context"
	"errors"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var (
	// ErrNotFound covers rows that do not exist and rows the profile may not read.
	ErrNotFound = errors.New("rag: not found")
	// ErrForbidden means the identity may not do this.
	ErrForbidden = errors.New("rag: not allowed")
	// ErrInvalid means the request is malformed.
	ErrInvalid = errors.New("rag: invalid request")
)

// Status of a document. Only ready documents are searchable.
type Status string

const (
	StatusDraft    Status = "draft"
	StatusReady    Status = "ready"
	StatusFailed   Status = "failed"
	StatusDisabled Status = "disabled"
)

// IngestRequest adds a file from the agent inbox. It is an operator action.
type IngestRequest struct {
	Collection string
	Path       string // inside the agent inbox
	MIME       string
	AIAssisted bool
}

// Document is an ingested file or knowledge draft proposal.
type Document struct {
	ID         string `json:"id"`
	Collection string `json:"collection"`
	Title      string `json:"title"`
	SHA256     string `json:"sha256"`
	Status     Status `json:"status"`
	Source     string `json:"source,omitempty"`
	Report     string `json:"report,omitempty"` // JSON evaluation report
}

// Hit is a retrieved chunk. Its text is injected as [DOC] or, when untrusted, as
// [UNTRUSTED].
type Hit struct {
	ChunkID    string
	DocumentID string
	Title      string
	Text       string
	Trust      core.Trust
	Score      float64
}

// Index is the knowledge base of one agent.
type Index interface {
	Ingest(ctx context.Context, id core.Identity, req IngestRequest) (Document, error)
	Search(ctx context.Context, id core.Identity, query string, limit int) ([]Hit, error)
	Read(ctx context.Context, id core.Identity, chunkID string) (Hit, error)
	Delete(ctx context.Context, id core.Identity, documentID string) error
	// Reindex re-embeds everything with another model.
	Reindex(ctx context.Context, id core.Identity, model string) error
}
