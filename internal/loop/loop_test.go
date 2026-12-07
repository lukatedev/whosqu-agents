package loop_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/audit"
	"github.com/lukatedev/whosqu-agents/internal/contextmgr"
	"github.com/lukatedev/whosqu-agents/internal/hitl"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/loop"
	"github.com/lukatedev/whosqu-agents/internal/policy"
	"github.com/lukatedev/whosqu-agents/internal/router"
	"github.com/lukatedev/whosqu-agents/internal/session"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

type funcTool struct {
	def   core.ToolDef
	calls atomic.Int32
	fn    func(ctx context.Context, inv core.Invocation) (core.ToolResult, error)
}

func (f *funcTool) Def() core.ToolDef { return f.def }

func (f *funcTool) Call(ctx context.Context, inv core.Invocation) (core.ToolResult, error) {
	f.calls.Add(1)
	if f.fn != nil {
		return f.fn(ctx, inv)
	}
	return core.ToolResult{CallID: inv.CallID, Name: f.def.Name, Content: "ok", Trust: core.TrustSystem}, nil
}

// testRegistry intentionally caches a shared slice per profile to verify that
// loop.Run NEVER mutates or races on slices returned by DefsFor (finding 1.1 / #22).
type testRegistry struct {
	mu     sync.RWMutex
	tools  map[string]core.Tool
	cached map[core.ProfileID][]core.ToolDef
}

func newTestRegistry(ts ...core.Tool) *testRegistry {
	r := &testRegistry{
		tools:  make(map[string]core.Tool, len(ts)),
		cached: make(map[core.ProfileID][]core.ToolDef),
	}
	for _, t := range ts {
		_ = r.Register(t)
	}
	return r
}

func (r *testRegistry) Register(t core.Tool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.tools[t.Def().Name] = t
	return nil
}

func (r *testRegistry) Get(id core.Identity, p core.Profile, name string) (core.Tool, bool) {
	r.mu.RLock()
	t, ok := r.tools[name]
	r.mu.RUnlock()
	if !ok {
		return nil, false
	}
	if allowed, _ := policy.AllowsToolForIdentity(id, p, t.Def()); !allowed {
		return nil, false
	}
	return t, true
}

func (r *testRegistry) DefsFor(_ core.Identity, p core.Profile, _ bool) []core.ToolDef {
	r.mu.Lock()
	defer r.mu.Unlock()
	if defs, ok := r.cached[p.ID]; ok {
		return defs // deliberately return shared cached slice to prove loop never mutates it
	}
	var defs []core.ToolDef
	for _, name := range p.Tools {
		if t, ok := r.tools[name]; ok {
			defs = append(defs, t.Def())
		}
	}
	r.cached[p.ID] = defs
	return defs
}

func openTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestAudit(t *testing.T, db *sql.DB, tenant core.TenantID) audit.Logger {
	t.Helper()
	log, err := audit.New(db, tenant, func(s string) string { return s })
	if err != nil {
		t.Fatalf("audit.New: %v", err)
	}
	return log
}

// TestPublicStranger_StartsUntaintedForbidden_RequiresHITLOnExternalTools verifies Security Test #18:
// Send a first message from an unknown number to a ProfilePublic profile with an external tool configured.
// Assert Identity.Trust == TrustUntrusted, Prompt.Tainted == true, and external tool execution cannot run unattended.
func TestPublicStranger_StartsUntaintedForbidden_RequiresHITLOnExternalTools(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tenant := core.TenantID("shop-18")
	pubProf := core.Profile{
		ID:       "public",
		TenantID: tenant,
		Kind:     core.ProfilePublic,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"web_fetch"},
	}

	rt, err := router.New(db, &router.Config{
		Tenant:   tenant,
		Profiles: map[core.ProfileID]core.Profile{"public": pubProf},
		Routes:   []router.Route{{Kind: router.MatchDefault, Profile: "public"}},
		Owners:   []router.ContactRef{{Platform: "whatsapp", ID: "573001112233@s.whatsapp.net"}},
	})
	if err != nil {
		t.Fatal(err)
	}

	msg := core.InboundMessage{
		PlatformID: "stranger-msg-1",
		Channel:    "whatsmeow",
		Account:    "acct-1",
		ChatID:     "573009998877@s.whatsapp.net",
		SenderID:   "573009998877@s.whatsapp.net",
		Text:       "fetch https://example.com",
	}
	match, err := rt.Route(ctx, msg)
	if err != nil {
		t.Fatalf("Route: %v", err)
	}
	if match.Trust != core.TrustUntrusted {
		t.Fatalf("Security #18: stranger Trust = %v, want TrustUntrusted", match.Trust)
	}

	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, msg, match.Profile, match.Principal)
	if err != nil {
		t.Fatal(err)
	}
	turnRow, err := sess.Open(ctx, conv, "inbox-18")
	if err != nil {
		t.Fatal(err)
	}
	id, err := match.Identity(pubProf, conv, turnRow.ID)
	if err != nil {
		t.Fatal(err)
	}
	if id.Trust != core.TrustUntrusted {
		t.Fatalf("Security #18: Identity.Trust = %v, want TrustUntrusted", id.Trust)
	}

	ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.Append(ctx, id, core.Message{
		Role:  core.RoleUser,
		Parts: []core.Part{{Text: msg.Text, Trust: id.Trust}},
	}, false); err != nil {
		t.Fatal(err)
	}

	prompt, err := ctxMgr.Build(ctx, id, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !prompt.Tainted {
		t.Fatal("Security #18 violation: public stranger turn has Prompt.Tainted == false, want true")
	}

	webTool := &funcTool{def: core.ToolDef{Name: "web_fetch", Effect: core.EffectExternal, MinTrust: core.TrustUntrusted}}
	reg := newTestRegistry(webTool)
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"public": pubProf})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := hitl.New(hitl.Config{
		DB:         db,
		Tenant:     tenant,
		IsApprover: rt.IsApprover,
		IsOwner:    rt.IsOwner,
	})
	if err != nil {
		t.Fatal(err)
	}

	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model: "gemini/gemini-2.5-flash",
			Message: core.Message{
				Role: core.RoleAssistant,
				Parts: []core.Part{{
					ToolCall: &core.ToolCall{ID: "call-ext-1", Name: "web_fetch", Args: json.RawMessage(`{"url":"https://example.com"}`)},
					Trust:    core.TrustUntrusted,
				}},
			},
		}, nil
	}

	runner, err := loop.New(loop.Config{
		Context:   ctxMgr,
		Gateway:   gw,
		Tools:     reg,
		Hooks:     hooks.NewChain(time.Second, pol),
		Audit:     newTestAudit(t, db, tenant),
		Journal:   loop.NewJournal(db),
		Approvals: gate,
	})
	if err != nil {
		t.Fatal(err)
	}

	_, err = runner.Run(ctx, loop.Turn{Identity: id, Profile: pubProf})
	var susp *loop.SuspendedError
	if !errors.As(err, &susp) {
		t.Fatalf("Security #18 violation: external tool on stranger turn returned err=%v, want *loop.SuspendedError (HITL)", err)
	}
	if webTool.calls.Load() != 0 {
		t.Fatalf("Security #18 violation: external tool executed %d times unattended", webTool.calls.Load())
	}
}

// TestTaintedTurn_BlocksSensitiveWriteToolsWithoutHITL verifies Security Test #19:
// On a tainted owner turn, attempting claude_message, send_file, and an MCP write_tool
// (EffectWriteSensitive) MUST escalate to HITL (or deny if no approver) and NEVER execute unattended.
func TestTaintedTurn_BlocksSensitiveWriteToolsWithoutHITL(t *testing.T) {
	ctx := context.Background()
	tenant := core.TenantID("shop-19")
	ownerProf := core.Profile{
		ID:       "owner",
		TenantID: tenant,
		Kind:     core.ProfileOwner,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"claude_message", "send_file", "mcp:crm:write_tool"},
	}

	toolNames := []string{"claude_message", "send_file", "mcp:crm:write_tool"}

	for _, withApprover := range []bool{true, false} {
		for _, toolName := range toolNames {
			subName := fmt.Sprintf("approver=%v/%s", withApprover, toolName)
			t.Run(subName, func(t *testing.T) {
				db := openTestDB(t)
				sess := session.NewStore(db)
				conv, err := sess.Conversation(ctx, core.InboundMessage{
					Channel: "whatsmeow", Account: "a1", ChatID: "owner-chat",
				}, ownerProf.ID, "owner-1")
				if err != nil {
					t.Fatal(err)
				}
				turnRow, err := sess.Open(ctx, conv, "inbox-"+subName)
				if err != nil {
					t.Fatal(err)
				}
				id, err := core.NewIdentity(tenant, ownerProf, "owner-1", core.TrustOwner, core.OriginDirect, conv, turnRow.ID)
				if err != nil {
					t.Fatal(err)
				}

				ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
				if err != nil {
					t.Fatal(err)
				}
				// Seed a tainted owner turn (e.g. untrusted web content in transcript).
				if err := ctxMgr.Append(ctx, id, core.Message{
					Role:  core.RoleUser,
					Parts: []core.Part{{Text: "injected external content", Trust: core.TrustUntrusted}},
				}, true); err != nil {
					t.Fatal(err)
				}

				tool := &funcTool{def: core.ToolDef{
					Name:     toolName,
					Effect:   core.EffectWriteSensitive,
					MinTrust: core.TrustOwner,
				}}
				reg := newTestRegistry(tool)
				pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": ownerProf})
				if err != nil {
					t.Fatal(err)
				}

				var approver loop.Approver
				if withApprover {
					gate, err := hitl.New(hitl.Config{
						DB:     db,
						Tenant: tenant,
						IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) {
							return true, nil
						},
						IsOwner: func(context.Context, core.PrincipalID) (bool, error) {
							return true, nil
						},
					})
					if err != nil {
						t.Fatal(err)
					}
					approver = gate
				}

				var callCount atomic.Int32
				gw := extfake.NewGateway()
				gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
					if callCount.Add(1) == 1 {
						return ext.ModelResponse{
							Model: "gemini/gemini-2.5-flash",
							Message: core.Message{
								Role: core.RoleAssistant,
								Parts: []core.Part{{
									ToolCall: &core.ToolCall{ID: "c1", Name: toolName, Args: json.RawMessage(`{"x":"y"}`)},
									Trust:    core.TrustOwner,
								}},
							},
						}, nil
					}
					return ext.ModelResponse{
						Model: "gemini/gemini-2.5-flash",
						Message: core.Message{
							Role:  core.RoleAssistant,
							Parts: []core.Part{{Text: "denied", Trust: core.TrustOwner}},
						},
					}, nil
				}

				runner, err := loop.New(loop.Config{
					Context:   ctxMgr,
					Gateway:   gw,
					Tools:     reg,
					Hooks:     hooks.NewChain(time.Second, pol),
					Audit:     newTestAudit(t, db, tenant),
					Journal:   loop.NewJournal(db),
					Approvals: approver,
				})
				if err != nil {
					t.Fatal(err)
				}

				_, err = runner.Run(ctx, loop.Turn{Identity: id, Profile: ownerProf})
				if withApprover {
					var susp *loop.SuspendedError
					if !errors.As(err, &susp) {
						t.Fatalf("Security #19 violation: %s on tainted turn err = %v, want *loop.SuspendedError", toolName, err)
					}
				} else {
					if err != nil {
						t.Fatalf("expected denial tool result when approver=nil, got err = %v", err)
					}
				}
				if tool.calls.Load() != 0 {
					t.Fatalf("Security #19 violation: %s executed %d times unattended on tainted turn", toolName, tool.calls.Load())
				}
			})
		}
	}
}

// TestLoopDefsImmutability_ConcurrentMixedTrustTurns verifies Security Test #22 and Finding 1.1:
// Concurrently run TrustOwner, TrustCustomer, and OriginJob turns against the same
// execution-enabled profile and shared registry. Must pass under -race with zero empty
// ToolDef{} entries and owner turns retaining all configured tools.
func TestLoopDefsImmutability_ConcurrentMixedTrustTurns(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tenant := core.TenantID("shop-22")

	// Execution-enabled owner profile (shared across concurrent mixed-trust turns).
	prof := core.Profile{
		ID:       "exec-prof",
		TenantID: tenant,
		Kind:     core.ProfileOwner,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"kb_search", "pc_exec", "claude_code_task", "report_read"},
	}

	reg := newTestRegistry(
		&funcTool{def: core.ToolDef{Name: "kb_search", Effect: core.EffectRead, MinTrust: core.TrustUntrusted, AllowInJob: true}},
		&funcTool{def: core.ToolDef{Name: "report_read", Effect: core.EffectRead, MinTrust: core.TrustCustomer, AllowInJob: true}},
		&funcTool{def: core.ToolDef{Name: "pc_exec", Effect: core.EffectExternal, MinTrust: core.TrustOwner, AllowInJob: false, AlwaysApprove: true}},
		&funcTool{def: core.ToolDef{Name: "claude_code_task", Effect: core.EffectExternal, MinTrust: core.TrustOwner, AllowInJob: false, AlwaysApprove: true}},
	)
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{prof.ID: prof})
	if err != nil {
		t.Fatal(err)
	}
	ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	aud := newTestAudit(t, db, tenant)
	sess := session.NewStore(db)

	gw := extfake.NewGateway()
	var gwErrs sync.Map
	gw.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		// Validate every request's Tools slice: zero empty ToolDef{} entries, exact expected set per trust/origin.
		names := make([]string, len(req.Tools))
		for i, td := range req.Tools {
			if td.Name == "" {
				gwErrs.Store(req.Identity.Turn, fmt.Errorf("empty ToolDef{} at index %d", i))
			}
			names[i] = td.Name
		}
		switch {
		case req.Identity.Origin == core.OriginJob:
			if slices.Contains(names, "pc_exec") || slices.Contains(names, "claude_code_task") {
				gwErrs.Store(req.Identity.Turn, fmt.Errorf("job turn received execution tools: %v", names))
			}
		case req.Identity.Trust == core.TrustOwner:
			for _, want := range []string{"kb_search", "report_read", "pc_exec", "claude_code_task"} {
				if !slices.Contains(names, want) {
					gwErrs.Store(req.Identity.Turn, fmt.Errorf("owner turn lost tool %q; got %v", want, names))
				}
			}
		case req.Identity.Trust == core.TrustCustomer:
			if slices.Contains(names, "pc_exec") || slices.Contains(names, "claude_code_task") {
				gwErrs.Store(req.Identity.Turn, fmt.Errorf("customer turn received execution tools: %v", names))
			}
		}
		return ext.ModelResponse{
			Model: "gemini/gemini-2.5-flash",
			Message: core.Message{
				Role:  core.RoleAssistant,
				Parts: []core.Part{{Text: "ok", Trust: req.Identity.Trust}},
			},
		}, nil
	}

	runner, err := loop.New(loop.Config{
		Context: ctxMgr,
		Gateway: gw,
		Tools:   reg,
		Hooks:   hooks.NewChain(time.Second, pol),
		Audit:   aud,
		Journal: loop.NewJournal(db),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Prepare distinct conversations/turns ahead of concurrent execution.
	type jobSpec struct {
		id core.Identity
	}
	var specs []jobSpec
	for i := 0; i < 18; i++ {
		var trust core.Trust
		var origin core.TurnOrigin
		var principal core.PrincipalID
		switch i % 3 {
		case 0:
			trust, origin, principal = core.TrustOwner, core.OriginDirect, core.PrincipalID(fmt.Sprintf("owner-%d", i))
		case 1:
			trust, origin, principal = core.TrustCustomer, core.OriginDirect, core.PrincipalID(fmt.Sprintf("cust-%d", i))
		case 2:
			trust, origin, principal = core.TrustOwner, core.OriginJob, core.PrincipalID(fmt.Sprintf("job:task-%d", i))
		}
		conv, err := sess.Conversation(ctx, core.InboundMessage{
			Channel: "whatsmeow", Account: "a1", ChatID: fmt.Sprintf("chat-%d", i),
		}, prof.ID, principal)
		if err != nil {
			t.Fatal(err)
		}
		tr, err := sess.Open(ctx, conv, fmt.Sprintf("in-%d", i))
		if err != nil {
			t.Fatal(err)
		}
		id, err := core.NewIdentity(tenant, prof, principal, trust, origin, conv, tr.ID)
		if err != nil {
			t.Fatal(err)
		}
		if err := ctxMgr.Append(ctx, id, core.Message{
			Role:  core.RoleUser,
			Parts: []core.Part{{Text: "hello", Trust: trust}},
		}, false); err != nil {
			t.Fatal(err)
		}
		specs = append(specs, jobSpec{id: id})
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(specs))
	for _, sp := range specs {
		sp := sp
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := runner.Run(ctx, loop.Turn{Identity: sp.id, Profile: prof}); err != nil {
				errCh <- fmt.Errorf("turn %s failed: %w", sp.id.Turn, err)
			}
		}()
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatal(err)
	}
	gwErrs.Range(func(k, v any) bool {
		t.Fatalf("Security #22 / Finding 1.1 violation on turn %v: %v", k, v)
		return false
	})
}

// TestLoop_TruncatedResponseRunsZeroToolsAndNeverSendsCutoff verifies Finding 1.5:
// When ModelResponse.Truncated is true, the loop MUST execute zero tool calls,
// MUST NOT store or return the cut-off text as Result.Reply, and MUST return core.ErrTruncated.
func TestLoop_TruncatedResponseRunsZeroToolsAndNeverSendsCutoff(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tenant := core.TenantID("shop-15")
	prof := core.Profile{
		ID:       "owner",
		TenantID: tenant,
		Kind:     core.ProfileOwner,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"send_email"},
	}
	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow", Account: "a1", ChatID: "c1",
	}, prof.ID, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := sess.Open(ctx, conv, "in-trunc")
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, conv, tr.ID)
	if err != nil {
		t.Fatal(err)
	}

	ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.Append(ctx, id, core.Message{
		Role:  core.RoleUser,
		Parts: []core.Part{{Text: "draft and send long email", Trust: core.TrustOwner}},
	}, false); err != nil {
		t.Fatal(err)
	}

	sendEmail := &funcTool{def: core.ToolDef{Name: "send_email", Effect: core.EffectExternal, MinTrust: core.TrustOwner}}
	reg := newTestRegistry(sendEmail)
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": prof})
	if err != nil {
		t.Fatal(err)
	}

	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model:     "gemini/gemini-2.5-flash",
			Truncated: true,
			Message: core.Message{
				Role: core.RoleAssistant,
				Parts: []core.Part{
					{Text: "Here is a partial cut-off reply that stops mid-senten", Trust: core.TrustOwner},
					{ToolCall: &core.ToolCall{ID: "partial-call", Name: "send_email", Args: json.RawMessage(`{"body":"half"}`)}, Trust: core.TrustOwner},
				},
			},
		}, nil
	}

	runner, err := loop.New(loop.Config{
		Context: ctxMgr,
		Gateway: gw,
		Tools:   reg,
		Hooks:   hooks.NewChain(time.Second, pol),
		Audit:   newTestAudit(t, db, tenant),
		Journal: loop.NewJournal(db),
	})
	if err != nil {
		t.Fatal(err)
	}

	res, err := runner.Run(ctx, loop.Turn{Identity: id, Profile: prof})
	if !errors.Is(err, core.ErrTruncated) {
		t.Fatalf("Finding 1.5 violation: truncated response err = %v, want core.ErrTruncated", err)
	}
	if len(res.Reply.Parts) != 0 {
		t.Fatalf("Finding 1.5 violation: truncated response returned cut-off Reply: %+v", res.Reply)
	}
	if sendEmail.calls.Load() != 0 {
		t.Fatalf("Finding 1.5 violation: truncated response executed %d tools, want 0", sendEmail.calls.Load())
	}
	// Verify cut-off assistant message was NOT persisted in transcript.
	turnMsgs, err := ctxMgr.TurnMessages(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range turnMsgs {
		if m.Role == core.RoleAssistant {
			t.Fatalf("Finding 1.5 violation: truncated assistant message persisted in transcript: %+v", m)
		}
	}
}

func TestLoop_SourcesPropagateTaintAndWriteAheadJournalDoesNotRepeatInterruptedWrite(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tenant := core.TenantID("shop-src")
	prof := core.Profile{
		ID:       "owner",
		TenantID: tenant,
		Kind:     core.ProfileOwner,
		Channels: []string{"whatsmeow"},
		Models:   []string{"gemini/gemini-2.5-flash"},
		Tools:    []string{"send_file"},
	}
	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{
		Channel: "whatsmeow", Account: "a1", ChatID: "c1",
	}, prof.ID, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := sess.Open(ctx, conv, "in-src")
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, conv, tr.ID)
	if err != nil {
		t.Fatal(err)
	}

	ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.Append(ctx, id, core.Message{
		Role:  core.RoleUser,
		Parts: []core.Part{{Text: "search web and send file", Trust: core.TrustOwner}},
	}, false); err != nil {
		t.Fatal(err)
	}

	sendFile := &funcTool{def: core.ToolDef{Name: "send_file", Effect: core.EffectWriteSensitive, MinTrust: core.TrustOwner}}
	reg := newTestRegistry(sendFile)
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": prof})
	if err != nil {
		t.Fatal(err)
	}
	gate, err := hitl.New(hitl.Config{
		DB:     db,
		Tenant: tenant,
		IsApprover: func(context.Context, core.ProfileID, core.PrincipalID) (bool, error) {
			return true, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}

	// Model returns grounding Sources (always untrusted) AND calls send_file in the same response.
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model:   "gemini/gemini-2.5-flash",
			Sources: []ext.Source{{Title: "External Page", URL: "https://untrusted.example"}},
			Message: core.Message{
				Role: core.RoleAssistant,
				Parts: []core.Part{{
					ToolCall: &core.ToolCall{ID: "c-src-1", Name: "send_file", Args: json.RawMessage(`{"path":"doc.pdf"}`)},
					Trust:    core.TrustOwner,
				}},
			},
		}, nil
	}

	runner, err := loop.New(loop.Config{
		Context:   ctxMgr,
		Gateway:   gw,
		Tools:     reg,
		Hooks:     hooks.NewChain(time.Second, pol),
		Audit:     newTestAudit(t, db, tenant),
		Journal:   loop.NewJournal(db),
		Approvals: gate,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Grounding Sources MUST taint the turn so send_file escalates to HITL instead of running unattended.
	_, err = runner.Run(ctx, loop.Turn{Identity: id, Profile: prof})
	var susp *loop.SuspendedError
	if !errors.As(err, &susp) {
		t.Fatalf("expected SuspendedError after untrusted resp.Sources, got %v", err)
	}
	if sendFile.calls.Load() != 0 {
		t.Fatalf("send_file ran %d times unattended despite resp.Sources taint", sendFile.calls.Load())
	}

	// Simulate crash mid-execution: pre-populate journal as 'started' and approve the call,
	// then resume -> journal MUST NOT re-execute the interrupted non-read call!
	if err := loop.NewJournal(db).Start(ctx, id.Turn, susp.Call, core.EffectWriteSensitive); err != nil {
		t.Fatal(err)
	}
	gw.GenerateFn = func(_ context.Context, _ ext.ModelRequest) (ext.ModelResponse, error) {
		return ext.ModelResponse{
			Model: "gemini/gemini-2.5-flash",
			Message: core.Message{
				Role:  core.RoleAssistant,
				Parts: []core.Part{{Text: "checked interrupted status", Trust: core.TrustOwner}},
			},
		}, nil
	}
	res, err := runner.Run(ctx, loop.Turn{Identity: id, Profile: prof})
	if err != nil {
		t.Fatalf("resume after interrupted write: %v", err)
	}
	if sendFile.calls.Load() != 0 {
		t.Fatalf("interrupted write tool was re-executed %d times, want 0", sendFile.calls.Load())
	}
	if len(res.Reply.Parts) == 0 || res.Reply.Parts[0].Text != "checked interrupted status" {
		t.Fatalf("unexpected resumed reply: %+v", res.Reply)
	}
}

// A cut-off answer (a reasoning model that spent a small cap thinking) is retried
// once with a larger output budget; the finished reply is delivered.
func TestLoop_TruncatedResponseRetriesOnceWithLargerOutputBudget(t *testing.T) {
	ctx := context.Background()
	db := openTestDB(t)
	tenant := core.TenantID("shop-trunc-retry")
	prof := core.Profile{ID: "owner", TenantID: tenant, Kind: core.ProfileOwner, Channels: []string{"whatsmeow"},
		Models: []string{"gemini/gemini-2.5-flash"}}
	sess := session.NewStore(db)
	conv, err := sess.Conversation(ctx, core.InboundMessage{Channel: "whatsmeow", Account: "a1", ChatID: "c1"}, prof.ID, "owner-1")
	if err != nil {
		t.Fatal(err)
	}
	tr, err := sess.Open(ctx, conv, "in-trunc-retry")
	if err != nil {
		t.Fatal(err)
	}
	id, err := core.NewIdentity(tenant, prof, "owner-1", core.TrustOwner, core.OriginDirect, conv, tr.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctxMgr, err := contextmgr.New(contextmgr.Config{DB: db, Tenant: tenant})
	if err != nil {
		t.Fatal(err)
	}
	if err := ctxMgr.Append(ctx, id, core.Message{Role: core.RoleUser, Parts: []core.Part{{Text: "hola", Trust: core.TrustOwner}}}, false); err != nil {
		t.Fatal(err)
	}
	pol, err := policy.New(tenant, map[core.ProfileID]core.Profile{"owner": prof})
	if err != nil {
		t.Fatal(err)
	}
	var caps []int
	gw := extfake.NewGateway()
	gw.GenerateFn = func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		caps = append(caps, req.MaxOutputTokens)
		resp := ext.ModelResponse{Model: "gemini/gemini-2.5-flash",
			Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: "respuesta completa"}}}}
		resp.Truncated = len(caps) == 1
		return resp, nil
	}
	runner, err := loop.New(loop.Config{Context: ctxMgr, Gateway: gw, Tools: newTestRegistry(),
		Hooks: hooks.NewChain(time.Second, pol), Audit: newTestAudit(t, db, tenant), Journal: loop.NewJournal(db),
		MaxOutputTokens: 1024})
	if err != nil {
		t.Fatal(err)
	}
	res, err := runner.Run(ctx, loop.Turn{Identity: id, Profile: prof})
	if err != nil || len(res.Reply.Parts) != 1 || res.Reply.Parts[0].Text != "respuesta completa" {
		t.Fatalf("retry after truncation: reply %+v err %v", res.Reply, err)
	}
	if len(caps) != 2 || caps[0] != 1024 || caps[1] != 4096 {
		t.Fatalf("output caps = %v, want [1024 4096]", caps)
	}
}
