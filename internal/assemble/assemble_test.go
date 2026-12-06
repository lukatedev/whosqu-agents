package assemble

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/lukatedev/whosqu-agents/internal/catmedia"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
)

func TestAssemble_SendMediaRejectsEmptyIdempotencyKeyAndPublicProfileDeniesExternalTools(t *testing.T) {
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	tid := core.TenantID("shop")
	if err := home.InitTenant(tid, "customer"); err != nil {
		t.Fatal(err)
	}
	dbPath, _ := home.TenantDB(tid)
	db, err := store.Open(t.Context(), dbPath, migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	dir, _ := home.TenantDir(tid)
	guard := channels.OutboundGuard{Root: dir, Key: make([]byte, 32), Tenant: tid}

	reg := tools.New()
	err = RegisterBuiltinTools(reg, builtin.Deps{
		Tenant: tid,
		DB:     db,
		Media: &builtin.Media{
			Guard: guard,
			Library: func() (*catmedia.Library, error) {
				return catmedia.Open(home, tid)
			},
			Send: func(context.Context, core.Identity, core.OutboundMessage) error {
				return nil
			},
		},
	}, false)
	if err != nil {
		t.Fatal(err)
	}

	pub := core.Profile{
		ID:       "customer",
		TenantID: tid,
		Kind:     core.ProfilePublic,
		Tools:    []string{"send_media", "web_fetch", "escalate_human"},
	}
	id, err := core.NewIdentity(tid, pub, "c1", core.TrustCustomer, core.OriginDirect, "conv1", "turn1")
	if err != nil {
		t.Fatal(err)
	}

	// 1. send_media with empty IdempotencyKey MUST be rejected!
	tl, ok := reg.Get(id, pub, "send_media")
	if !ok {
		t.Fatal("send_media not registered")
	}
	_, err = tl.Call(t.Context(), core.Invocation{
		Identity:       id,
		CallID:         "call-1",
		Args:           json.RawMessage(`{"query":"shoe"}`),
		IdempotencyKey: "",
	})
	if !errors.Is(err, core.ErrInvalidArgs) {
		t.Fatalf("send_media with empty IdempotencyKey: got err=%v, want core.ErrInvalidArgs", err)
	}

	// 2. PublicToolEffectHook denies EffectExternal and non-safe EffectWriteSensitive on ProfilePublic.
	hook := &PublicToolEffectHook{}
	vExt, err := hook.Check(t.Context(), ext.Event{
		Stage:    ext.StagePreTool,
		Identity: id,
		Profile:  pub,
		ToolDef:  &core.ToolDef{Name: "web_fetch", Effect: core.EffectExternal},
	})
	if err != nil || vExt.Decision != core.Deny {
		t.Fatalf("expected PublicToolEffectHook to deny EffectExternal on ProfilePublic, got %+v err=%v", vExt, err)
	}
	vWrite, err := hook.Check(t.Context(), ext.Event{
		Stage:    ext.StagePreTool,
		Identity: id,
		Profile:  pub,
		ToolDef:  &core.ToolDef{Name: "send_file", Effect: core.EffectWriteSensitive},
	})
	if err != nil || vWrite.Decision != core.Deny {
		t.Fatalf("expected PublicToolEffectHook to deny send_file on ProfilePublic, got %+v err=%v", vWrite, err)
	}
	vEsc, err := hook.Check(t.Context(), ext.Event{
		Stage:    ext.StagePreTool,
		Identity: id,
		Profile:  pub,
		ToolDef:  &core.ToolDef{Name: "escalate_human", Effect: core.EffectWriteSensitive},
	})
	if err != nil || vEsc.Decision != core.Allow {
		t.Fatalf("expected PublicToolEffectHook to allow escalate_human on ProfilePublic, got %+v err=%v", vEsc, err)
	}
}
