package core

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"
)

// Effect classifies a tool's side-effect risk. Its zero value is EffectExternal (most restricted).
type Effect uint8

const (
	EffectExternal       Effect = iota // 0: external IO / destructive / cross-agent
	EffectWriteSensitive               // 1: send_file, claude_message, MCP write_tools -> HITL when tainted
	EffectWriteInternal                // 2: idempotent reversible internal writes (e.g. memory_propose forced TrustUntrusted)
	EffectRead                         // 3: pure read; parallelizable
)

// Valid reports whether e is a defined Effect value.
func (e Effect) Valid() bool {
	return e <= EffectRead
}

// String returns the canonical lowercase effect name.
// Out-of-range values fail closed to "external".
func (e Effect) String() string {
	switch e {
	case EffectExternal:
		return "external"
	case EffectWriteSensitive:
		return "write_sensitive"
	case EffectWriteInternal:
		return "write_internal"
	case EffectRead:
		return "read"
	default:
		return "external"
	}
}

// ParseEffect parses a canonical 4-class effect name, failing closed to EffectExternal on error.
func ParseEffect(s string) (Effect, error) {
	switch s {
	case "external":
		return EffectExternal, nil
	case "write_sensitive":
		return EffectWriteSensitive, nil
	case "write_internal":
		return EffectWriteInternal, nil
	case "read":
		return EffectRead, nil
	default:
		return EffectExternal, fmt.Errorf("%w: %q", ErrInvalidEffect, s)
	}
}

// MarshalText implements encoding.TextMarshaler.
func (e Effect) MarshalText() ([]byte, error) {
	if !e.Valid() {
		return nil, fmt.Errorf("%w: %d", ErrInvalidEffect, e)
	}
	return []byte(e.String()), nil
}

// UnmarshalText implements encoding.TextUnmarshaler, failing closed to EffectExternal on error.
func (e *Effect) UnmarshalText(b []byte) error {
	parsed, err := ParseEffect(string(b))
	*e = parsed
	return err
}

// RequiresApprovalWhenTainted reports whether executing a tool with effect e during
// a tainted turn must require human approval (Rule-of-Two). Unknown effects fail closed to true.
func (e Effect) RequiresApprovalWhenTainted() bool {
	if !e.Valid() {
		return true
	}
	return e == EffectExternal || e == EffectWriteSensitive
}

// Parallelizable reports whether tools with effect e may execute concurrently in one turn.
func (e Effect) Parallelizable() bool {
	return e == EffectRead
}

// ToolDef declares a tool's contract, JSON schema, and security policy metadata.
type ToolDef struct {
	Name, Description, Permission string
	Schema                        json.RawMessage
	Timeout                       time.Duration
	Effect                        Effect
	MinTrust                      Trust
	AlwaysApprove                 bool
	AllowInSubagent               bool
	AllowInJob                    bool
	NeedsCallerPhone              bool // opt-in PII gate for MCP caller meta
	// Execution marks a host-execution tool (shell, coding agent, host messaging).
	// Its approvals use the owner TTL and are decided only by a live owner in a
	// direct chat, never through the admin API. Zero value is false (ordinary tool).
	Execution bool
}

// Clone returns a deep copy of d so callers cannot mutate shared Schema buffers.
func (d ToolDef) Clone() ToolDef {
	cp := d
	if d.Schema != nil {
		cp.Schema = bytes.Clone(d.Schema)
	}
	return cp
}

// ToolCall represents a single tool invocation requested by a model.
// Args must be valid JSON before being appended to conversation context.
type ToolCall struct {
	ID   string          `json:"id"`
	Name string          `json:"name"`
	Args json.RawMessage `json:"args"`
}

// ToolResult represents the output of executing a ToolCall.
type ToolResult struct {
	CallID  string `json:"call_id"`
	Name    string `json:"name"`
	Content string `json:"content"`
	IsError bool   `json:"is_error,omitempty"`
	Trust   Trust  `json:"trust"`
}

// Invocation carries the verified execution context for a Tool.Call.
type Invocation struct {
	Identity       Identity
	Approved       bool
	CallID         string
	Args           json.RawMessage
	IdempotencyKey string
}

// Tool is an executable capability exposed to models under policy control.
type Tool interface {
	Def() ToolDef
	Call(ctx context.Context, inv Invocation) (ToolResult, error)
}

// Registry stores tools and returns per-turn allowlisted definitions.
type Registry interface {
	Register(t Tool) error
	Get(id Identity, p Profile, name string) (Tool, bool)
	DefsFor(id Identity, p Profile, tainted bool) []ToolDef // ALWAYS returns a fresh cloned slice
}
