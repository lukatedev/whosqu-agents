//go:build e2e

package e2e

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func writeFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func tenant(t *testing.T, home config.Home, id core.TenantID, agent, runtime string) string {
	t.Helper()
	if err := home.InitTenant(id, "customer"); err != nil {
		t.Fatal(err)
	}
	dir, err := home.TenantDir(id)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dir, "agent.yaml"), []byte(agent))
	writeFile(t, filepath.Join(dir, "runtime.yaml"), []byte(runtime))
	return dir
}

func newHome(t *testing.T) config.Home {
	t.Helper()
	home := config.Home(t.TempDir())
	if err := home.Init(); err != nil {
		t.Fatal(err)
	}
	return home
}

func build(t *testing.T, home config.Home, g *extfake.Gateway, opts ...app.Option) *app.Instance {
	t.Helper()
	options := []app.Option{
		app.WithHome(home), app.WithDevelopment(true),
		app.WithGateway(g), app.WithSecrets(extfake.NewTenantSecretResolver()),
	}
	instance, err := app.New(append(options, opts...)...).Build(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := instance.Close(); err != nil {
			t.Error(err)
		}
	})
	return instance
}

func run(t *testing.T, instance *app.Instance, ctx context.Context) {
	t.Helper()
	ctx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- instance.Engine().Run(ctx) }()
	select {
	case <-instance.Engine().Ready():
	case err := <-done:
		cancel()
		t.Fatalf("engine exited before readiness: %v", err)
	case <-ctx.Done():
		cancel()
		t.Fatal(ctx.Err())
	}
	t.Cleanup(func() {
		cancel()
		select {
		case err := <-done:
			if err != nil && !errors.Is(err, context.Canceled) {
				t.Errorf("engine exited with error: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("engine did not shut down")
		}
	})
}

func reply(s string) ext.ModelResponse {
	return ext.ModelResponse{Model: "fake/scripted", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: s}}}}
}

func toolCall(callID, name string, args json.RawMessage) ext.ModelResponse {
	return ext.ModelResponse{Model: "fake/scripted", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		ToolCall: &core.ToolCall{ID: callID, Name: name, Args: args},
	}}}}
}

const publicAgent = `name: Synthetic shop
plan: starter
profiles:
  customer:
    kind: public
    channels: [fake]
    models: [fake/scripted]
`

const fakeRuntime = `channels:
  - type: fake
    account: probe
routes:
  - match: default
    profile: customer
`

type fakeChannelFactory struct{ channel *fake.Channel }

func (f fakeChannelFactory) Kind() string { return fake.Kind }
func (f fakeChannelFactory) New(_ context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	f.channel.SetTenant(cfg.Tenant)
	return f.channel, nil
}

func inbound(platform string) core.InboundMessage {
	return core.InboundMessage{
		PlatformID: platform, Channel: fake.Kind, Account: "probe",
		ChatID: "synthetic-chat", SenderID: "synthetic-sender", Text: "Hola",
		SentAt: time.Now().UTC(),
	}
}

func testContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	t.Cleanup(cancel)
	return ctx
}
