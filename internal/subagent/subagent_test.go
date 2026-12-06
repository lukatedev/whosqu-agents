package subagent_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/subagent"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const tenant = "subagent-test"

type auditLog struct{}

func (auditLog) Record(context.Context, audit.Event) error       { return nil }
func (auditLog) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newDelegate(t *testing.T, gw *extfake.Gateway, cfg subagent.Config) (core.Tool, core.Identity) {
	t.Helper()
	p := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Tools: []string{subagent.ToolName}, Models: []string{"fake/model"}}
	cfg.Profiles = map[core.ProfileID]core.Profile{p.ID: p}
	cfg.Gateway, cfg.Tools, cfg.Hooks, cfg.Audit, cfg.CopyGuard = gw, tools.New(), hooks.NewChain(time.Second), auditLog{}, &tools.CopyGuard{}
	d, err := subagent.New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, p, "operator", core.TrustOwner, core.OriginDirect, "chat", "turn")
	if err != nil {
		t.Fatal(err)
	}
	return d.Tool(), id
}

func call(t *testing.T, tool core.Tool, id core.Identity) core.ToolResult {
	t.Helper()
	res, err := tool.Call(t.Context(), core.Invocation{Identity: id, CallID: "d", Args: json.RawMessage(`{"task":"Look something up."}`)})
	if err != nil {
		t.Fatal(err)
	}
	return res
}

func text(s string) ext.ModelResponse {
	return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: s}}}}
}

func TestDelegate_ReturnsUntrustedResult(t *testing.T) {
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return text("done"), nil }
	tool, id := newDelegate(t, gw, subagent.Config{})
	if res := call(t, tool, id); res.IsError || res.Content != "done" || res.Trust != core.TrustUntrusted {
		t.Fatalf("unexpected delegation result: %+v", res)
	}
}

func TestDelegate_SubagentAndJobOriginsCannotDelegate(t *testing.T) {
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return text("done"), nil }
	tool, id := newDelegate(t, gw, subagent.Config{})
	p := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner}
	for _, origin := range []core.TurnOrigin{core.OriginSubagent, core.OriginJob} {
		child, err := core.NewIdentity(tenant, p, id.Principal, core.TrustOwner, origin, "", "turn-child")
		if err != nil {
			t.Fatal(err)
		}
		if res := call(t, tool, child); !res.IsError || !strings.Contains(res.Content, "not available") {
			t.Fatalf("origin %v could delegate: %+v", origin, res)
		}
	}
	if n := len(gw.GenerateCalls()); n != 0 {
		t.Fatalf("a refused delegation reached the model %d times", n)
	}
}

// Budget exhaustion: the first answer spends the whole token budget and asks for
// a tool, so the second model call is refused by the meter.
func TestDelegate_TokenBudgetExhaustionStopsTheTask(t *testing.T) {
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		resp := ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
			ToolCall: &core.ToolCall{ID: "c1", Name: "kb_read", Args: json.RawMessage(`{"id":"x"}`)}}}}}
		resp.Usage.InputTokens = 1000
		return resp, nil
	}
	tool, id := newDelegate(t, gw, subagent.Config{Limits: subagent.Limits{MaxTokens: 500}})
	res := call(t, tool, id)
	if !res.IsError || !strings.Contains(res.Content, "budget") {
		t.Fatalf("budget exhaustion was not reported: %+v", res)
	}
	if n := len(gw.GenerateCalls()); n != 1 {
		t.Fatalf("the model was called %d times after the budget was spent", n)
	}
}

// Review sfh #4: the cause of a failed delegation is logged, with a class.
func TestDelegate_FailureCauseIsLoggedWithClass(t *testing.T) {
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	t.Run("cost lookup failure", func(t *testing.T) {
		gw := extfake.NewGateway()
		gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return text("done"), nil }
		tool, id := newDelegate(t, gw, subagent.Config{
			CostMicroUSD: func(ext.ModelResponse) (int64, error) { return 0, errors.New("no price for fake/model") },
		})
		if res := call(t, tool, id); !res.IsError || !strings.Contains(res.Content, "failed") {
			t.Fatalf("unexpected result: %+v", res)
		}
		out := logs.String()
		if !strings.Contains(out, "class=cost") || !strings.Contains(out, "no price for fake/model") {
			t.Fatalf("the cost failure is invisible: %s", out)
		}
	})
	t.Run("provider failure", func(t *testing.T) {
		gw := extfake.NewGateway()
		gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
			return ext.ModelResponse{}, errors.New("upstream exploded")
		}
		tool, id := newDelegate(t, gw, subagent.Config{})
		call(t, tool, id)
		if !strings.Contains(logs.String(), "upstream exploded") {
			t.Fatalf("the provider failure is invisible: %s", logs.String())
		}
	})
}
