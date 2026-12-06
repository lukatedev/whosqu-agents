package subagent

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

// memory owns a short-lived turn transcript. The model loop appends tool
// batches serially after all reads in a batch settle.
type memory struct {
	mu       sync.Mutex
	system   string
	tainted  bool
	messages []core.Message
	onRead   func(string)
}

// NewContext creates a disposable context for a turn without a conversation.
func NewContext(system string, msgs ...core.Message) contextmgr.Manager {
	return &memory{system: system, messages: slices.Clone(msgs)}
}

func (m *memory) Append(_ context.Context, _ core.Identity, msg core.Message, tainted bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.onRead != nil {
		for _, part := range msg.Parts {
			if result := part.ToolResult; result != nil && !result.IsError && result.Content != "" {
				m.onRead(result.Content)
			}
		}
	}
	m.tainted = m.tainted || tainted
	m.messages = append(m.messages, msg)
	return nil
}

func (m *memory) TurnMessages(context.Context, core.Identity) ([]core.Message, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.messages), nil
}

func (m *memory) Build(_ context.Context, id core.Identity, _ int) (contextmgr.Prompt, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	tainted := m.tainted || id.EffectiveTrust() == core.TrustUntrusted
	for _, msg := range m.messages {
		for _, part := range msg.Parts {
			tainted = tainted || id.Taints(part.Trust) || part.ToolResult != nil && id.Taints(part.ToolResult.Trust)
		}
	}
	return contextmgr.Prompt{SystemStatic: m.system, Messages: slices.Clone(m.messages), Tainted: tainted}, nil
}

func (m *memory) Compact(context.Context, core.Identity) error { return nil }

type journalKey struct {
	turn core.TurnID
	call string
}

type journal struct {
	mu      sync.Mutex
	entries map[journalKey]loop.Entry
}

// NewJournal creates a disposable journal for a turn without a conversation.
func NewJournal() loop.Journal { return &journal{entries: make(map[journalKey]loop.Entry)} }

func (j *journal) Get(_ context.Context, turn core.TurnID, callID string) (loop.Entry, bool, error) {
	j.mu.Lock()
	defer j.mu.Unlock()
	e, ok := j.entries[journalKey{turn, callID}]
	if e.Result != nil {
		result := *e.Result
		e.Result = &result
	}
	return e, ok, nil
}

func (j *journal) Start(_ context.Context, turn core.TurnID, c core.ToolCall, _ core.Effect) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := journalKey{turn, c.ID}
	if _, ok := j.entries[key]; ok {
		return errors.New("subagent: call already started")
	}
	j.entries[key] = loop.Entry{Tool: c.Name, ArgsHash: loop.ArgsHash(c.Args), State: loop.StateStarted}
	return nil
}

func (j *journal) Finish(_ context.Context, turn core.TurnID, callID string, s loop.State, r core.ToolResult) error {
	j.mu.Lock()
	defer j.mu.Unlock()
	key := journalKey{turn, callID}
	e, ok := j.entries[key]
	if !ok || e.State != loop.StateStarted {
		return errors.New("subagent: call is not running")
	}
	e.State, e.Result = s, &r
	j.entries[key] = e
	return nil
}
