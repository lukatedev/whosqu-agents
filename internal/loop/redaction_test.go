package loop_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestRedaction_ToolResultNeverReachesModel(t *testing.T) {
	ctx := context.Background()
	token := "wsq_" + strings.Repeat("Zy9x", 8)
	pem := "-----BEGIN RSA " + "PRIVATE KEY-----\nMIIEowIBAAKCAQEAsecretsecretsecret\n-----END RSA PRIVATE KEY-----"
	tool := &funcTool{
		def: core.ToolDef{Name: "kb_search", Effect: core.EffectRead, MinTrust: core.TrustUntrusted},
		fn: func(_ context.Context, inv core.Invocation) (core.ToolResult, error) {
			return core.ToolResult{CallID: inv.CallID, Name: "kb_search", Trust: core.TrustSystem,
				Content: "found " + token + "\n" + pem + "\ncontact ana@example.com"}, nil
		},
	}
	id, prof, mgr, reg, hk, j, aud := ownerSetup(t, "shop-redact", tool)
	var step atomic.Int32
	var mu sync.Mutex
	var requests []string
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		b, _ := json.Marshal(req.Messages)
		mu.Lock()
		requests = append(requests, string(b))
		mu.Unlock()
		p := core.Part{Text: "done", Trust: core.TrustOwner}
		if step.Add(1) == 1 {
			p = core.Part{ToolCall: &core.ToolCall{ID: "r-1", Name: "kb_search", Args: json.RawMessage(`{}`)}, Trust: core.TrustOwner}
		}
		return ext.ModelResponse{Model: "gemini/gemini-2.5-flash", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{p}}}, nil
	}
	r, err := loop.New(loop.Config{Context: mgr, Gateway: gw, Tools: reg, Hooks: hk, Audit: aud, Journal: j})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Run(ctx, loop.Turn{Identity: id, Profile: prof}); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 {
		t.Fatalf("want 2 model requests, got %d", len(requests))
	}
	for i, req := range requests {
		if strings.Contains(req, token) || strings.Contains(req, "PRIVATE KEY") || strings.Contains(req, "secretsecret") {
			t.Fatalf("request %d carries a credential from the tool result: %s", i, req)
		}
	}
	if !strings.Contains(requests[1], "ana@example.com") || !strings.Contains(requests[1], "found") {
		t.Fatalf("the tool result must still reach the model minus credentials: %s", requests[1])
	}
	entry, ok, err := j.Get(ctx, id.Turn, "r-1")
	if err != nil || !ok || entry.Result == nil || strings.Contains(entry.Result.Content, token) {
		t.Fatalf("journal kept the credential: %+v %v %v", entry, ok, err)
	}
}
