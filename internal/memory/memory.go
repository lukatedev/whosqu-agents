// Package memory owns episodic and semantic memory, proposals, change log and
// trash. Every method filters by Identity in SQL before ranking.
package memory

import (
	"context"
	"errors"
	"github.com/lukatedev/whosqu-agents/internal/brainclient"
	"time"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

var (
	// ErrNotFound covers rows that do not exist and rows the caller cannot see.
	ErrNotFound = errors.New("memory: not found")
	// ErrNeedsApproval means the caller may only propose the change.
	ErrNeedsApproval = errors.New("memory: only an owner may write; propose the change instead")
	// ErrForbidden means the identity may not do this.
	ErrForbidden = errors.New("memory: not allowed")
	// ErrConflict means the row changed since the proposal or the change.
	ErrConflict = errors.New("memory: the item changed afterwards")
	// ErrInvalid means the operation is malformed.
	ErrInvalid = errors.New("memory: invalid operation")
)

// Layer selects where to search.
type Layer string

const (
	Semantic Layer = "semantic"
	Episodic Layer = "episodic"
)

// Query is a hybrid (FTS5 plus vector) search.
type Query struct {
	Text   string
	Layers []Layer // empty means all
	Limit  int
	At     time.Time // validity instant; zero means now
}

// Item is a memory or episode visible to the caller.
type Item struct {
	ID         string
	Layer      Layer
	Title      string
	Content    string
	Tags       []string
	Scope      brainclient.Scope
	Owner      core.ProfileID
	Provenance core.Trust
	ValidFrom  time.Time
	ValidTo    time.Time // zero means still valid
	Score      float64
}

// Episode is a dated account of something that happened.
type Episode struct {
	Title      string
	Summary    string
	Tags       []string
	Scope      brainclient.Scope
	Audience   []core.ProfileID
	Provenance core.Trust
	SourceRef  string
	OccurredAt time.Time // zero means now
}

// Proposal is a change awaiting approval. Op.TargetID names the item of an
// update or a delete.
type Proposal struct {
	ID       string
	Op       brainclient.MemoryOp
	Delete   bool
	Tainted  bool // inherited turn taint; forces untrusted provenance
	Reason   string
	Proposer core.PrincipalID
	Profile  core.ProfileID // set by the store
}

// Store is the memory of one agent. Writes by non-owners fail: they Propose.
// Every write returns a change id that Undo accepts.
type Store interface {
	Search(ctx context.Context, id core.Identity, q Query) ([]Item, error)
	Get(ctx context.Context, id core.Identity, itemID string) (Item, error)
	// Pinned returns the pinned memories that fit in maxTokens.
	Pinned(ctx context.Context, id core.Identity, maxTokens int) ([]Item, error)
	Apply(ctx context.Context, id core.Identity, op brainclient.MemoryOp, reason string) (changeID string, err error)
	// AddEpisode records an episode. Owners only.
	AddEpisode(ctx context.Context, id core.Identity, e Episode, reason string) (changeID string, err error)
	// Delete moves an item to the trash.
	Delete(ctx context.Context, id core.Identity, itemID, reason string) (changeID string, err error)
	Undo(ctx context.Context, id core.Identity, changeID string) error
	Propose(ctx context.Context, id core.Identity, p Proposal) (proposalID string, err error)
	// Pending lists proposals in the caller profile; operators can see all.
	Pending(ctx context.Context, id core.Identity) ([]Proposal, error)
	// Decide approves or rejects; changeID is empty on rejection.
	Decide(ctx context.Context, id core.Identity, proposalID string, approve bool, reason string) (changeID string, err error)
}

// Consolidator turns new messages of a conversation into memory. It skips
// untrusted content and does nothing when there are no new messages.
type Consolidator interface {
	Consolidate(ctx context.Context, id core.Identity) error
}
