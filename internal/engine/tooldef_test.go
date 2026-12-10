package engine

import (
	"testing"
)

func TestEngineToolDef_ResolvesBuiltinFromLoadedRegistryOnly(t *testing.T) {
	home, id := setupEngineFixture(t, parityAgent, activationConfig)
	e, _, ctx := startLazyEngine(t, home, id)
	if _, ok := e.ToolDef(id, "ask_user"); ok {
		t.Fatal("idle tenant must not resolve (no activation side effects)")
	}
	_, release, err := e.acquireRuntime(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	def, ok := e.ToolDef(id, "ask_user")
	if !ok || def.Name != "ask_user" {
		t.Fatalf("builtin not resolved: %+v %v", def, ok)
	}
	if _, ok := e.ToolDef(id, "no_such_tool"); ok {
		t.Fatal("unknown tool reported known")
	}
	if _, ok := e.ToolDef("other-tenant", "ask_user"); ok {
		t.Fatal("unknown tenant reported known")
	}
}
