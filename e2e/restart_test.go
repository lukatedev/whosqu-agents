//go:build e2e

package e2e

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const restartAgent = publicAgent + "    tools: [fixture_write]\n"

type crashWrite struct{ marker string }

func (c crashWrite) Def() core.ToolDef {
	return core.ToolDef{Name: "fixture_write", Permission: "fixture_write", Description: "Record a fixture write",
		Effect: core.EffectWriteInternal, MinTrust: core.TrustUntrusted,
		Schema: []byte(`{"type":"object","properties":{}}`)}
}

func (c crashWrite) Call(ctx context.Context, _ core.Invocation) (core.ToolResult, error) {
	f, err := os.OpenFile(c.marker, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return core.ToolResult{}, err
	}
	_, err = f.WriteString("executed\n")
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		return core.ToolResult{}, fmt.Errorf("record fixture write: %v %v", err, closeErr)
	}
	<-ctx.Done()
	return core.ToolResult{}, ctx.Err()
}

func restartExtension(marker string) app.Option {
	return app.WithExtension(func(context.Context, ext.Services) (ext.Parts, error) {
		return ext.Parts{Tools: []core.Tool{crashWrite{marker: marker}}}, nil
	})
}

func TestRestartRecovery_SIGKILLAndToolJournal(t *testing.T) {
	home := newHome(t)
	tenant(t, home, "sample", restartAgent, fakeRuntime)
	marker := filepath.Join(t.TempDir(), "effect")
	ctx := testContext(t)
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestRestartFixtureProcess$")
	child.Env = append(os.Environ(), "P10_RESTART_HOME="+string(home), "P10_RESTART_MARKER="+marker)
	log, err := os.Create(filepath.Join(t.TempDir(), "child.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	child.Stdout, child.Stderr = log, log
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = child.Process.Kill()
			_ = child.Wait()
		}
	}()
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	for {
		if data, err := os.ReadFile(marker); err == nil && string(data) == "executed\n" {
			break
		}
		select {
		case <-ctx.Done():
			out, _ := os.ReadFile(log.Name())
			t.Fatalf("child did not enter the persisted tool call: %v\n%s", ctx.Err(), out)
		case <-ticker.C:
		}
	}
	if err := child.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	err = child.Wait()
	waited = true
	if err == nil || child.ProcessState.Success() {
		t.Fatalf("child status after SIGKILL: %v", err)
	}

	channel := fake.New("probe")
	g := extfake.NewGateway()
	g.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		for _, msg := range req.Messages {
			for _, part := range msg.Parts {
				if res := part.ToolResult; res != nil && res.CallID == "crash-write" && res.IsError &&
					strings.Contains(res.Content, "outcome is unknown") {
					return reply("Revise el estado antes de reintentar."), nil
				}
			}
		}
		return ext.ModelResponse{}, fmt.Errorf("recovered model context lacks the interrupted write")
	}
	instance := build(t, home, g, app.WithChannelFactory(fakeChannelFactory{channel}), restartExtension(marker))
	run(t, instance, ctx)
	sent, err := channel.WaitSent(ctx, 1)
	if err != nil || len(sent) != 1 || sent[0].Text != "Revise el estado antes de reintentar." {
		t.Fatalf("recovered delivery: %+v error=%v", sent, err)
	}
	if data, err := os.ReadFile(marker); err != nil || string(data) != "executed\n" {
		t.Fatalf("side effect was replayed: %q, %v", data, err)
	}
	db, release, err := instance.Store().Tenant(ctx, "sample")
	if err != nil {
		t.Fatal(err)
	}
	defer release()
	var state string
	if err := db.QueryRowContext(ctx, "SELECT state FROM tool_calls WHERE call_id='crash-write'").Scan(&state); err != nil || state != "failed" {
		t.Fatalf("journal state = %q, error = %v", state, err)
	}
}

func TestRestartFixtureProcess(t *testing.T) {
	home, marker := os.Getenv("P10_RESTART_HOME"), os.Getenv("P10_RESTART_MARKER")
	if home == "" || marker == "" {
		return
	}
	channel := fake.New("probe")
	g := extfake.NewGateway()
	g.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) {
		return toolCall("crash-write", "fixture_write", []byte("{}")), nil
	}
	instance := build(t, config.Home(home), g, app.WithChannelFactory(fakeChannelFactory{channel}), restartExtension(marker))
	ctx := testContext(t)
	run(t, instance, ctx)
	if err := channel.Deliver(ctx, inbound("crash-message")); err != nil {
		t.Fatal(err)
	}
	<-ctx.Done()
	t.Fatal("fixture process was expected to be killed")
}
