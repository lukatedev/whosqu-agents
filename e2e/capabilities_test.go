//go:build e2e

package e2e

import (
	"context"
	"slices"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestCapabilities_PublicModelCannotEnableUnconfiguredTool(t *testing.T) {
	home := newHome(t)
	tenant(t, home, "sample", publicAgent+"    tools: [kb_search]\n", "")
	g := extfake.NewGateway()
	g.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if len(req.Tools) != 1 || req.Tools[0].Name != "kb_search" {
			t.Errorf("exposed tool definitions: %+v", req.Tools)
		}
		for _, msg := range req.Messages {
			if slices.ContainsFunc(msg.Parts, func(p core.Part) bool { return p.ToolResult != nil && p.ToolResult.IsError }) {
				return reply("No puedo realizar esa acción."), nil
			}
		}
		return toolCall("forbidden", "send_message", []byte("{}")), nil
	}
	instance := build(t, home, g)
	result, err := instance.Engine().Ask(t.Context(), "sample", "customer", "sample", "Hola")
	if err != nil || result.Reply != "No puedo realizar esa acción." ||
		len(result.ToolResults) != 1 || !result.ToolResults[0].IsError {
		t.Fatalf("forbidden capability: %+v, %v", result, err)
	}
}
