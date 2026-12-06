package brainclient

import (
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"time"
)

// Scope is the visibility of a memory or episode.
type Scope string

const (
	ScopePrivate Scope = "private" // owner profile only
	ScopeShared  Scope = "shared"  // owner plus listed profiles
	ScopeTeam    Scope = "team"    // every non-public profile of the agent
	ScopePublic  Scope = "public"  // every profile
)

// MemoryAction is a semantic memory operation.
type MemoryAction string

const (
	MemoryAdd       MemoryAction = "ADD"
	MemoryUpdate    MemoryAction = "UPDATE"
	MemorySupersede MemoryAction = "SUPERSEDE"
)

// MemoryOp is a proposed change to semantic memory. The owner profile is not
// part of it: the store takes it from Identity.
type MemoryOp struct {
	Action     MemoryAction     `json:"action"`
	TargetID   string           `json:"target_id,omitempty"`
	Title      string           `json:"title"`
	Content    string           `json:"content"`
	Tags       []string         `json:"tags,omitempty"`
	Scope      Scope            `json:"scope"`
	Audience   []core.ProfileID `json:"audience,omitempty"`
	Provenance core.Trust       `json:"provenance"`
	SourceRef  string           `json:"source_ref,omitempty"`
	ValidFrom  *time.Time       `json:"valid_from,omitempty"`
}

// Chunk is a piece of a parsed document.
type Chunk struct {
	Ordinal int               `json:"ordinal"`
	Text    string            `json:"text"`
	Meta    map[string]string `json:"meta,omitempty"`
}
