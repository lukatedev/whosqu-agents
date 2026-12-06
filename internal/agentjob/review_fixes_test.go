package agentjob_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/agentjob"
	"github.com/lukatedev/whosqu-agents/internal/hooks"
	"github.com/lukatedev/whosqu-agents/internal/scheduler"
	"github.com/lukatedev/whosqu-agents/internal/store"
	"github.com/lukatedev/whosqu-agents/internal/store/migrations"
	"github.com/lukatedev/whosqu-agents/internal/tools"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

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

type harness struct {
	sched     *scheduler.DB
	now       *time.Time
	gateway   *extfake.Gateway
	delivered *[]core.OutboundMessage
	notices   *[]string
	logs      *lockedBuffer
}

// newHarness builds a daily job at 09:00 whose clock starts at 08:59.
func newHarness(t *testing.T, notify func(context.Context, string, string) error, reply func() (ext.ModelResponse, error)) harness {
	t.Helper()
	const tenant = "job-test"
	logs := &lockedBuffer{}
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })
	now := time.Date(2026, 1, 1, 8, 59, 0, 0, time.UTC)
	db, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "agent.db"), migrations.KindAgent)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	sched, err := scheduler.New(scheduler.Config{DB: db, Tenant: tenant, Timezone: "UTC", Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	profile := core.Profile{ID: "jobs", TenantID: tenant, Kind: core.ProfileStaff}
	gateway := extfake.NewGateway()
	gateway.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return reply() }
	var delivered []core.OutboundMessage
	var notices []string
	c := agentjob.Config{Tenant: tenant, Profiles: map[core.ProfileID]core.Profile{profile.ID: profile},
		Gateway: gateway, Tools: tools.New(), Hooks: hooks.NewChain(time.Second), Audit: auditLog{},
		Now: func() time.Time { return now },
		Notify: func(ctx context.Context, key, text string) error {
			notices = append(notices, key)
			if notify != nil {
				return notify(ctx, key, text)
			}
			return nil
		},
		Send: func(_ context.Context, _ core.Identity, msg core.OutboundMessage) error {
			delivered = append(delivered, msg)
			return nil
		},
		Jobs: []agentjob.Job{{Name: "daily", Profile: profile.ID, Cron: "0 9 * * *", Prompt: "Prepare a synthetic report.",
			DeliverTo: []agentjob.Target{{Channel: "webrelay", Account: "test", Chat: "test-chat"}}}}}
	h, err := agentjob.Handler(c)
	if err != nil {
		t.Fatal(err)
	}
	sched.Register(scheduler.KindAgentPrompt, h)
	if err := agentjob.Sync(t.Context(), sched, c); err != nil {
		t.Fatal(err)
	}
	return harness{sched: sched, now: &now, gateway: gateway, delivered: &delivered, notices: &notices, logs: logs}
}

func reply(text string) func() (ext.ModelResponse, error) {
	return func() (ext.ModelResponse, error) {
		return ext.ModelResponse{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Text: text}}}}, nil
	}
}

// Review sfh #3: a run skipped after the catch-up window reaches the operator.
func TestAgentJob_MissedWindowNotifiesAndLogsOncePerDay(t *testing.T) {
	h := newHarness(t, nil, reply("Synthetic report."))
	*h.now = h.now.Add(3 * time.Hour)
	if _, err := h.sched.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(h.gateway.GenerateCalls()) != 0 || len(*h.delivered) != 0 {
		t.Fatal("a missed run must not call the model or deliver")
	}
	if len(*h.notices) != 1 || !strings.HasPrefix((*h.notices)[0], "job-missed:daily:2026-01-01") {
		t.Fatalf("operator was not notified with a per-day key: %v", *h.notices)
	}
	if !strings.Contains(h.logs.String(), "catch-up window") {
		t.Fatalf("the skip was not logged: %s", h.logs.String())
	}
}

func TestAgentJob_BudgetLimitNotifiesOperator(t *testing.T) {
	h := newHarness(t, nil, func() (ext.ModelResponse, error) { return ext.ModelResponse{}, core.ErrBudgetExceeded })
	*h.now = h.now.Add(time.Minute)
	if _, err := h.sched.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(*h.notices) != 1 || !strings.HasPrefix((*h.notices)[0], "job-budget:daily:") || len(*h.delivered) != 0 {
		t.Fatalf("budget skip was silent: notices %v, deliveries %d", *h.notices, len(*h.delivered))
	}
	if !strings.Contains(h.logs.String(), "budget or plan limit") {
		t.Fatalf("the budget skip was not logged: %s", h.logs.String())
	}
}

// Review sfh #13: a Notify failure must not fail the run, or the paid turn would run again.
func TestAgentJob_NotifyFailureDoesNotRerunTheModel(t *testing.T) {
	h := newHarness(t, func(context.Context, string, string) error { return errors.New("operator channel down") },
		func() (ext.ModelResponse, error) { return ext.ModelResponse{}, core.ErrQuotaExceeded })
	*h.now = h.now.Add(time.Minute)
	if _, err := h.sched.RunDue(t.Context()); err != nil {
		t.Fatalf("a failing notification failed the run: %v", err)
	}
	*h.now = h.now.Add(10 * time.Minute)
	if _, err := h.sched.RunDue(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := len(h.gateway.GenerateCalls()); n != 1 {
		t.Fatalf("the model ran %d times; a notification failure must not retry the turn", n)
	}
	if !strings.Contains(h.logs.String(), "operator channel down") {
		t.Fatalf("the notification failure was not logged: %s", h.logs.String())
	}
}
