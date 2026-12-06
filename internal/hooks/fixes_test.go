package hooks_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

// Regression (sfh review #6): every deny names the misbehaving hook, without
// leaking raw error or panic text.
func TestChain_DenyReasonsNameTheHook(t *testing.T) {
	ctx := context.Background()
	cases := map[string]func(context.Context, ext.Event) (ext.Verdict, error){
		"panic-h": func(context.Context, ext.Event) (ext.Verdict, error) { panic("SECRET") },
		"err-h":   func(context.Context, ext.Event) (ext.Verdict, error) { return ext.Verdict{}, errors.New("SECRET") },
		"slow-h": func(c context.Context, _ ext.Event) (ext.Verdict, error) {
			<-c.Done()
			return ext.Verdict{Decision: core.Allow}, nil
		},
	}
	for name, fn := range cases {
		h := extfake.NewHook(name, ext.StagePreTool)
		h.CheckFn = fn
		v := hooks.NewChain(30*time.Millisecond, h).Run(ctx, ext.Event{Stage: ext.StagePreTool})
		if v.Decision != core.Deny || !strings.Contains(v.Reason, name) || strings.Contains(v.Reason, "SECRET") {
			t.Fatalf("%s: verdict = %+v, want a Deny naming the hook without raw text", name, v)
		}
	}
}
