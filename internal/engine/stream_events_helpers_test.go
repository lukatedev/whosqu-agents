package engine

import (
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/pkg/core"
)

func approvalRequest(id core.Identity) hitl.Request {
	return hitl.Request{
		Identity: id,
		Call:     core.ToolCall{ID: "call-1", Name: "send_message", Args: []byte(`{}`)},
		Effect:   core.EffectExternal,
	}
}
