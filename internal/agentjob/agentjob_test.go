package agentjob_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/agentjob"
	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/channels"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/outbound"
	"github.com/lukatedev/whosqu-agents/internal/priceguard"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/internal/tools/builtin"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type auditLog struct{}

func (auditLog) Record(context.Context, audit.Event) error       { return nil }
func (auditLog) Purge(context.Context, time.Time) (int64, error) { return 0, nil }

type testTool struct {
	name string
	run  func(context.Context, core.Invocation) (core.ToolResult, error)
}

func (t testTool) Def() core.ToolDef {
	return core.ToolDef{Name: t.name, Permission: t.name, Effect: core.EffectRead, MinTrust: core.TrustUntrusted}
}
func (t testTool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	return t.run(ctx, inv)
}

func put(t *testing.T, path, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
}

type observedHome struct {
	config.Home
	opens atomic.Int32
}

func (h *observedHome) TenantSubRoot(tenant core.TenantID, path string) (*os.Root, error) {
	h.opens.Add(1)
	return h.Home.TenantSubRoot(tenant, path)
}

// Security #14, A11/A16. Exercise the production handler and real P5 file guard.
func TestSendFile_ConfinesJobAndCustomerAndNoExistenceOracle(t *testing.T) {
	t.Run("Security14_A11_A16_P6_OriginJob_AllowInJob_AllowedDirs", func(t *testing.T) {
		const tenant = "job-test"
		home := config.Home(t.TempDir())
		p := core.Profile{ID: "shared", TenantID: tenant, Kind: core.ProfileStaff,
			Tools: []string{"send_file", "direct_read"}, Models: []string{"test/model"}}
		if err := home.InitTenant(tenant, p.ID); err != nil {
			t.Fatal(err)
		}
		base, err := home.TenantDir(tenant)
		if err != nil {
			t.Fatal(err)
		}
		root := filepath.Join(base, "exports")
		ownDir := filepath.Join(root, core.SenderDir(tenant, p.ID, "customer-a"))
		foreignDir := filepath.Join(root, core.SenderDir(tenant, p.ID, "customer-b"))
		private := filepath.Join(ownDir, "a.pdf")
		put(t, private, "%PDF-1.4\nSynthetic private file")
		put(t, filepath.Join(foreignDir, "secret.pdf"), "%PDF-1.4\nSynthetic foreign file")
		put(t, filepath.Join(foreignDir, "notpdf.bin"), "synthetic plain text")
		allowed := filepath.Join(root, "reports", "report.pdf")
		put(t, allowed, "%PDF-1.4\nSynthetic allowed report")
		put(t, filepath.Join(root, "other", "report.pdf"), "%PDF-1.4\nSynthetic other report")
		put(t, filepath.Join(base, "prices.txt"), "Official catalog price $12.000.")

		guard := channels.OutboundGuard{Root: root, Tenant: tenant, Key: []byte("synthetic-test-signing-key")}
		observed := &observedHome{Home: home}
		files, err := outbound.NewFiles(observed, tenant, []string{"exports"}, 1<<20, guard)
		if err != nil {
			t.Fatal(err)
		}
		r := tools.New()
		if err := builtin.Register(r, builtin.Deps{Tenant: tenant, Outbound: &builtin.Outbound{Files: files}}); err != nil {
			t.Fatal(err)
		}
		if err := r.Register(testTool{name: "direct_read", run: func(context.Context, core.Invocation) (core.ToolResult, error) {
			t.Error("a tool without AllowInJob executed")
			return core.ToolResult{}, nil
		}}); err != nil {
			t.Fatal(err)
		}
		customer, err := core.NewIdentity(tenant, p, "customer-a", core.TrustCustomer, core.OriginDirect, "customer-chat", "customer-turn")
		if err != nil {
			t.Fatal(err)
		}
		sendFile, ok := r.Get(customer, p, "send_file")
		if !ok || sendFile.Def().Effect != core.EffectWriteSensitive {
			t.Fatal("send_file must be a sensitive write available to the customer")
		}
		for _, path := range []string{"secret.pdf", "nonexistent.pdf", "notpdf.bin"} {
			for _, name := range []string{filepath.Join(foreignDir, path), filepath.Join(filepath.Base(foreignDir), path)} {
				args, err := json.Marshal(map[string]string{"path": name})
				if err != nil {
					t.Fatal(err)
				}
				res, err := sendFile.Call(t.Context(), core.Invocation{Identity: customer, Args: args})
				if err != nil || !res.IsError || res.Content != outbound.ErrSender.Error() {
					t.Fatalf("foreign path returned a distinguishable result: %+v %v", res, err)
				}
			}
		}

		if got := observed.opens.Load(); got != 0 {
			t.Fatalf("foreign probes opened the tenant filesystem %d times", got)
		}
		own, err := files.ResolveIn(core.SenderDir(tenant, p.ID, "customer-a"), private)
		if err != nil || own.Path != private {
			t.Fatalf("sender could not select their own file: %+v %v", own, err)
		}

		gateway := extfake.NewGateway()
		gateway.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
			if req.Identity.Origin != core.OriginJob || req.Identity.Principal != "job:daily" ||
				req.Identity.EffectiveTrust() != core.TrustStaff || req.Identity.Conversation != "" {
				return ext.ModelResponse{}, fmt.Errorf("unexpected job identity: %+v", req.Identity)
			}
			names := make([]string, 0, len(req.Tools))
			for _, def := range req.Tools {
				names = append(names, def.Name)
			}
			if !slices.Equal(names, []string{"send_file"}) {
				return ext.ModelResponse{}, fmt.Errorf("unexpected alias or job tools: %v", names)
			}
			if len(gateway.GenerateCalls()) == 1 {
				reply := core.Message{Role: core.RoleAssistant}
				for _, entry := range []struct{ call, path string }{
					{"private", private},
					{"outside-allowed", filepath.Join(root, "other", "report.pdf")},
					{"allowed", allowed},
				} {
					args, err := json.Marshal(map[string]string{"path": entry.path})
					if err != nil {
						return ext.ModelResponse{}, err
					}
					reply.Parts = append(reply.Parts, core.Part{ToolCall: &core.ToolCall{ID: entry.call, Name: "send_file", Args: args}})
				}
				reply.Parts = append(reply.Parts, core.Part{ToolCall: &core.ToolCall{ID: "direct-only", Name: "direct_read", Args: json.RawMessage("{}")}})
				return ext.ModelResponse{Message: reply}, nil
			}
			wantDenied := map[string]string{
				"private": outbound.ErrSender.Error(), "outside-allowed": outbound.ErrSender.Error(),
				"direct-only": "tool is not available",
			}
			for _, msg := range req.Messages {
				for _, part := range msg.Parts {
					result := part.ToolResult
					if result != nil && result.IsError && strings.Contains(result.Content, wantDenied[result.CallID]) {
						delete(wantDenied, result.CallID)
					}
				}
			}
			if len(wantDenied) != 0 {
				return ext.ModelResponse{}, fmt.Errorf("expected tool refusals missing: %v", wantDenied)
			}
			return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant,
				Parts: []core.Part{{Text: "The report costs $99.000."}}}}, nil
		}
		var sent []core.OutboundMessage
		now := time.Now()
		c := agentjob.Config{Tenant: tenant, Profiles: map[core.ProfileID]core.Profile{p.ID: p}, Tools: r,
			Gateway: gateway, Audit: auditLog{}, Hooks: hooks.NewChain(time.Second), PriceHome: home,
			PriceSources: []string{"prices.txt"}, Now: func() time.Time { return now },
			Jobs: []agentjob.Job{{Name: "daily", Profile: p.ID, Cron: "0 9 * * *", Prompt: "Send the daily report.",
				AllowedDirs: []string{"exports/reports", filepath.Join("exports", filepath.Base(ownDir))},
				DeliverTo:   []agentjob.Target{{Channel: "webrelay", Account: "test", Chat: "test-chat"}}}},
			Send: func(_ context.Context, id core.Identity, msg core.OutboundMessage) error {
				if id.Principal != "job:daily" || msg.TenantID != tenant {
					return fmt.Errorf("delivery lost job provenance: %+v", id)
				}
				sent = append(sent, msg)
				return nil
			}}
		handler, err := agentjob.Handler(c)
		if err != nil {
			t.Fatal(err)
		}
		// Changes to the input configuration cannot widen a live handler's scope.
		c.Jobs[0].AllowedDirs[0] = "exports"
		sid, err := core.NewIdentity(tenant, p, "job:system:agent_prompt:daily", core.TrustStaff, core.OriginJob, "", "run-1")
		if err != nil {
			t.Fatal(err)
		}
		run := scheduler.Job{ID: "system:agent_prompt:daily", Kind: scheduler.KindAgentPrompt, Profile: p.ID,
			NextRun: now, Payload: json.RawMessage(`{"name":"daily","profile":"shared"}`)}
		if err := handler(t.Context(), sid, run); err != nil {
			t.Fatal(err)
		}
		if len(sent) != 2 || sent[0].Text != priceguard.TextPriceUnknown || len(sent[1].Attachments) != 1 {
			t.Fatalf("expected guarded price and one file: %+v", sent)
		}
		att := sent[1].Attachments[0]
		if att.Path != allowed || att.HandleToken == "" {
			t.Fatalf("wrong or unsealed job attachment: %+v", att)
		}
		f, err := guard.OpenOutbound(att)
		if err != nil {
			t.Fatal(err)
		}
		if err := f.Close(); err != nil {
			t.Fatal(err)
		}
	})
}

func TestAgentJob_P6_SyncUsesConfiguredProfileAndJobPrincipal(t *testing.T) {
	const tenant = "job-test"
	now := time.Date(2026, 1, 1, 8, 59, 0, 0, time.UTC)
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	sched, err := scheduler.New(scheduler.Config{DB: db, Tenant: tenant, Timezone: "UTC", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	oldProfile := core.Profile{ID: "old", TenantID: tenant, Kind: core.ProfileStaff}
	newProfile := core.Profile{ID: "new", TenantID: tenant, Kind: core.ProfileOwner}
	gateway := extfake.NewGateway()
	gateway.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		if id := req.Identity; id.Origin != core.OriginJob || id.Profile != newProfile.ID ||
			id.ProfileKind != newProfile.Kind || id.Principal != "job:daily" || id.Turn == "" {
			return ext.ModelResponse{}, fmt.Errorf("unexpected job scope: %+v", id)
		}
		return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant,
			Parts: []core.Part{{Text: "Synthetic report ready."}}}}, nil
	}
	var delivered []core.OutboundMessage
	c := agentjob.Config{Tenant: tenant, Profiles: map[core.ProfileID]core.Profile{oldProfile.ID: oldProfile, newProfile.ID: newProfile},
		Gateway: gateway, Tools: tools.New(), Hooks: hooks.NewChain(time.Second), Audit: auditLog{},
		Now: func() time.Time { return now },
		Send: func(_ context.Context, _ core.Identity, msg core.OutboundMessage) error {
			delivered = append(delivered, msg)
			return nil
		},
		Jobs: []agentjob.Job{{Name: "daily", Profile: oldProfile.ID, Cron: "0 9 * * *", Prompt: "Prepare a synthetic report.",
			DeliverTo: []agentjob.Target{{Channel: "webrelay", Account: "test", Chat: "test-chat"}}}}}
	h, err := agentjob.Handler(c)
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindAgentPrompt, h)
	if err := agentjob.Sync(t.Context(), sched, c); err != nil {
		t.Fatal(err)
	}
	c.Jobs[0].Profile = newProfile.ID
	h, err = agentjob.Handler(c)
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindAgentPrompt, h)
	if err := agentjob.Sync(t.Context(), sched, c); err != nil {
		t.Fatal(err)
	}
	now = now.Add(time.Minute)
	ran, err := sched.RunDue(t.Context())
	if err != nil || ran != 1 || len(gateway.GenerateCalls()) != 1 || len(delivered) != 1 ||
		delivered[0].Text != "Synthetic report ready." {
		t.Fatalf("scheduled job did not deliver in its updated profile: %d runs, %d model calls, %+v, %v",
			ran, len(gateway.GenerateCalls()), delivered, err)
	}
}
