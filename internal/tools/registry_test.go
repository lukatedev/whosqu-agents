package tools

import (
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lukatedev/whosqu-agents/pkg/core"
)

type fixedTool struct{ def core.ToolDef }

func (t fixedTool) Def() core.ToolDef { return t.def }

func (fixedTool) Call(context.Context, core.Invocation) (core.ToolResult, error) {
	return core.ToolResult{}, nil
}

func TestRegistry_P6_DefsForClonesConcurrentMixedTrustViews(t *testing.T) {
	r := New()
	schema := json.RawMessage(`{"type":"object"}`)
	for _, def := range []core.ToolDef{
		{Name: "read", MinTrust: core.TrustUntrusted, Effect: core.EffectRead, AllowInJob: true, Schema: schema},
		{Name: "owner", MinTrust: core.TrustOwner, Effect: core.EffectWriteSensitive, Schema: schema},
		{Name: "job", MinTrust: core.TrustCustomer, Effect: core.EffectWriteSensitive, AllowInJob: true, Schema: schema},
	} {
		if err := r.Register(fixedTool{def}); err != nil {
			t.Fatal(err)
		}
	}
	schema[0] = 'x'
	p := core.Profile{TenantID: "registry-test", ID: "shared", Kind: core.ProfileOwner, Tools: []string{"read", "owner", "job"}}
	var wg sync.WaitGroup
	for _, test := range []struct {
		principal core.PrincipalID
		trust     core.Trust
		origin    core.TurnOrigin
		tainted   bool
		want      []string
	}{
		{"operator", core.TrustOwner, core.OriginDirect, false, []string{"job", "owner", "read"}},
		{"customer", core.TrustCustomer, core.OriginDirect, false, []string{"job", "read"}},
		{"job:report", core.TrustStaff, core.OriginJob, true, []string{"read"}},
		{"job:report", core.TrustStaff, core.OriginJob, false, []string{"job", "read"}},
	} {
		id, err := core.NewIdentity(p.TenantID, p, test.principal, test.trust, test.origin, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for range 4 {
			wg.Go(func() {
				for range 32 {
					got := r.DefsFor(id, p, test.tainted)
					var names []string
					for _, d := range got {
						names = append(names, d.Name)
						if !json.Valid(d.Schema) {
							t.Error("registry returned shared schema bytes")
							return
						}
						d.Schema[0] = 'x'
					}
					if !slices.Equal(names, test.want) {
						t.Errorf("definitions for %s: %v, want %v", id.Principal, names, test.want)
						return
					}
					got[0] = core.ToolDef{}
				}
			})
		}
	}
	wg.Wait()
}

func TestRegistry_P6_AllToolDefinitionsExplicitlySetMinTrust(t *testing.T) {
	fset := token.NewFileSet()
	var found int
	for _, dir := range []string{".", "../mcp", "../subagent", "../agentjob"} {
		err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			file, err := parser.ParseFile(fset, path, nil, parser.SkipObjectResolution)
			if err != nil {
				return err
			}
			ast.Inspect(file, func(n ast.Node) bool {
				literal, ok := n.(*ast.CompositeLit)
				if !ok {
					return true
				}
				sel, ok := literal.Type.(*ast.SelectorExpr)
				if !ok || sel.Sel.Name != "ToolDef" {
					return true
				}
				// Zero definitions used as lookup sentinels never register as tools.
				if len(literal.Elts) == 0 {
					return true
				}
				found++
				for _, item := range literal.Elts {
					if field, ok := item.(*ast.KeyValueExpr); ok {
						if key, ok := field.Key.(*ast.Ident); ok && key.Name == "MinTrust" {
							return true
						}
					}
				}
				t.Errorf("%s: ToolDef must declare MinTrust", fset.Position(literal.Pos()))
				return true
			})
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if found == 0 {
		t.Fatal("did not inspect any tool definitions")
	}
}
