// Package contextmgr assembles model prompts within a token budget, enforces
// relative taint propagation and raw-transcript marker escaping, and compacts
// conversation history without breaking tool call/result pairs.
package contextmgr

import (
	"context"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// Prompt is an assembled model input split into a cacheable static prefix,
// per-turn dynamic system context, and transcript messages.
type Prompt struct {
	SystemStatic  string // cacheable prefix (rules, persona, skills, output rule)
	SystemDynamic string // per-turn context (current time, retrieved memory/docs)
	Messages      []core.Message
	// Tainted reports that untrusted or lower-trust content is in context
	// (including any turn running as TrustUntrusted).
	Tainted bool
	// Overflow reports that older history was omitted to fit maxTokens.
	Overflow bool
}

// Manager stores transcripts, builds prompts, and compacts conversation history.
type Manager interface {
	// Append stores a transcript message of the turn in id. tainted marks it as
	// derived from untrusted content; parts that taint id mark it regardless.
	Append(ctx context.Context, id core.Identity, m core.Message, tainted bool) error
	// TurnMessages returns the stored messages of the turn in id, in order.
	TurnMessages(ctx context.Context, id core.Identity) ([]core.Message, error)
	// Build assembles the prompt for id within maxTokens (0 = unlimited).
	Build(ctx context.Context, id core.Identity, maxTokens int) (Prompt, error)
	// Compact writes a new summary version; it never deletes messages.
	Compact(ctx context.Context, id core.Identity) error
}
