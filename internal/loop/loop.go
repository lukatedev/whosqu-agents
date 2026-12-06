// Package loop executes one agent turn: model calls and tool calls under
// immutable tool definitions, fail-closed hooks, Rule-of-Two HITL enforcement,
// truncated-response refusal, and a write-ahead tool journal.
package loop

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

// ErrModelCallLimit means the turn exhausted its model calls without a final reply.
var ErrModelCallLimit = errors.New("loop: model call limit reached")

// ErrEmptyResponse means the model returned a message with no usable parts.
var ErrEmptyResponse = errors.New("loop: empty model response")

// SuspendedError means the turn is waiting for human approval. Running the same
// turn again after the decision resumes it from the persisted transcript and journal.
type SuspendedError struct {
	ApprovalID string
	Call       core.ToolCall
}

func (e *SuspendedError) Error() string {
	return "loop: waiting for approval of " + e.Call.Name
}

// Approver is what the loop requires from the HITL approval store.
type Approver interface {
	Check(ctx context.Context, r hitl.Request) (core.Decision, string, core.ApprovalReceipt, error)
}

// Validator may be implemented by a core.Tool to validate JSON arguments before
// hooks and execution.
type Validator interface {
	Validate(args json.RawMessage) error
}

// GuardOutcome is the result of an optional reply guard check.
type GuardOutcome struct {
	Text       string
	Action     string
	Detail     string
	Regenerate bool
	Fallback   string
	PromptRule string
}

// ReplyGuard optionally inspects final assistant text for leaked reasoning or rules.
type ReplyGuard func(text, systemStatic string) GuardOutcome

// Limits bound a single turn. Zero values take defaults (8 model calls, 30 s per
// tool, 2 min per turn).
type Limits struct {
	MaxModelCalls int
	ToolTimeout   time.Duration
	TurnTimeout   time.Duration
}

// Turn is the input of one agent turn. The user message is already persisted.
type Turn struct {
	Identity core.Identity
	Profile  core.Profile
	Limits   Limits
}

// Result is a completed turn. Reply is empty when there is nothing to send.
type Result struct {
	Reply   core.Message
	Usage   core.Usage
	Sources []ext.Source
}

// Runner executes turns. Consecutive pure reads run in parallel; all other
// effects run serially and are journalled write-ahead so a restart never repeats
// an interrupted side effect.
type Runner interface {
	Run(ctx context.Context, t Turn) (Result, error)
}
