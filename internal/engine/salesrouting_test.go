package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

const salesAgentYAML = `name: Sales Shop
timezone: UTC
plan: starter
profiles:
  customer:
    kind: public
    channels: [fake]
    models: [fake/test]
    tools: [escalate_human]
`

const salesRuntimeYAML = `channels:
  - type: fake
    account: main
routes:
  - match: default
    profile: customer
alerts:
  destinations:
    - channel: fake
      account: main
      chat: owner-1
`

type salesEnv struct {
	rt       *runtime
	home     config.Home
	tid      core.TenantID
	log      *evLog
	escalate atomic.Bool
	mu       sync.Mutex
	systems  []string
}

// salesRuntime starts an engine whose model escalates on every turn while
// env.escalate is set and records each prompt's dynamic system context.
func salesRuntime(t *testing.T) *salesEnv {
	t.Helper()
	return salesRuntimeWith(t, salesRuntimeYAML)
}

// salesRuntimeWith is salesRuntime with a custom runtime.yaml.
func salesRuntimeWith(t *testing.T, runtimeYAML string) *salesEnv {
	t.Helper()
	return salesRuntimeFor(t, salesAgentYAML, runtimeYAML)
}

// salesRuntimeFor is salesRuntime with a custom agent.yaml and runtime.yaml.
func salesRuntimeFor(t *testing.T, agentYAML, runtimeYAML string) *salesEnv {
	t.Helper()
	home, tid := setupEngineFixture(t, agentYAML, runtimeYAML)
	env := &salesEnv{home: home, tid: tid}
	var calls atomic.Int32
	gw := &extfake.Gateway{GenerateFn: func(_ context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
		env.mu.Lock()
		env.systems = append(env.systems, req.SystemDynamic)
		env.mu.Unlock()
		part := core.Part{Text: "listo", Trust: core.TrustSystem}
		if env.escalate.Load() && calls.Add(1)%2 == 1 {
			part = core.Part{ToolCall: &core.ToolCall{ID: "e1", Name: "escalate_human",
				Args: json.RawMessage(`{"reason":"pide una persona","summary":"quiere comprar"}`)}, Trust: core.TrustSystem}
		}
		return ext.ModelResponse{Model: "fake/test", Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{part}}}, nil
	}}
	e, err := New(t.Context(), Options{Home: home, Gateway: gw,
		ChannelFactories: []ext.ChannelFactory{&spyChannelFactory{kind: "fake"}}, Tick: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { e.Close() })
	rt, rel, err := e.acquireRuntime(t.Context(), tid)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(rel)
	env.rt = rt
	env.log = &evLog{}
	e.Events().Subscribe(func(ev bus.Event) {
		env.log.mu.Lock()
		env.log.all = append(env.log.all, ev)
		env.log.mu.Unlock()
	})
	return env
}

func (e *salesEnv) inbound(t *testing.T, id, text string) {
	t.Helper()
	msg := core.InboundMessage{PlatformID: id, Channel: "fake", Account: "main", ChatID: "cust-1", SenderID: "cust-1", Text: text}
	if _, err := e.rt.handle(t.Context(), bus.Item{ID: id, Message: msg}); err != nil {
		t.Fatal(err)
	}
}

func (e *salesEnv) handoffRow(t *testing.T) (priority string, outOfHours bool, found bool) {
	t.Helper()
	var ooh int
	err := e.rt.db.QueryRowContext(t.Context(), "SELECT priority, out_of_hours FROM handoffs LIMIT 1").Scan(&priority, &ooh)
	return priority, ooh == 1, err == nil
}

// writeHours stores a business.json open only on the weekday three days from
// now, so the business is closed at the moment of the test whatever the date.
func (e *salesEnv) writeHours(t *testing.T) time.Time {
	t.Helper()
	b := config.DefaultBusiness()
	b.Name = "Sales Shop"
	reopenDay := time.Now().UTC().AddDate(0, 0, 3)
	day := config.DayHours{Open: "09:00", Close: "18:00"}
	switch reopenDay.Weekday() {
	case time.Monday:
		b.Hours.Monday = day
	case time.Tuesday:
		b.Hours.Tuesday = day
	case time.Wednesday:
		b.Hours.Wednesday = day
	case time.Thursday:
		b.Hours.Thursday = day
	case time.Friday:
		b.Hours.Friday = day
	case time.Saturday:
		b.Hours.Saturday = day
	default:
		b.Hours.Sunday = day
	}
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	dir, _ := e.home.TenantDir(e.tid)
	if err := os.WriteFile(filepath.Join(dir, "business.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return time.Date(reopenDay.Year(), reopenDay.Month(), reopenDay.Day(), 9, 0, 0, 0, time.UTC)
}

func TestBusinessHours_ClosedNoticeNamesReopeningAndInvalidMeansOpen(t *testing.T) {
	env := salesRuntime(t)
	if got := env.rt.closedNotice(time.Now()); got != "" {
		t.Fatalf("no business.json must mean open, got %q", got)
	}
	reopen := env.writeHours(t)
	got := env.rt.closedNotice(time.Now())
	if !strings.Contains(got, "closed") || !strings.Contains(got, reopen.Format("2006-01-02 15:04")) {
		t.Fatalf("closed notice lacks the reopening time %s: %q", reopen, got)
	}
	env.inbound(t, "p-1", "hola, ¿tienen pizza?")
	env.mu.Lock()
	seen := strings.Contains(strings.Join(env.systems, "\n"), "The business is closed right now")
	env.mu.Unlock()
	if !seen {
		t.Fatal("the model prompt did not carry the closed line")
	}
	dir, _ := env.home.TenantDir(env.tid)
	if err := os.WriteFile(filepath.Join(dir, "business.json"), []byte(`{"hours": 7}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := env.rt.closedNotice(time.Now()); got != "" || !env.rt.hoursWarned.Load() {
		t.Fatalf("invalid hours must mean open and log once: %q warned=%v", got, env.rt.hoursWarned.Load())
	}
	// A good read re-arms the warning so a later breakage logs again.
	env.writeHours(t)
	env.rt.closedNotice(time.Now())
	if env.rt.hoursWarned.Load() {
		t.Fatal("a successful read must reset the warn-once flag")
	}
}

func TestBusinessHours_HandoffMarkedOutOfHours(t *testing.T) {
	env := salesRuntime(t)
	env.writeHours(t)
	env.escalate.Store(true)
	env.inbound(t, "p-1", "quiero hablar con alguien")
	prio, ooh, found := env.handoffRow(t)
	if !found || !ooh || prio != "normal" {
		t.Fatalf("handoff: found=%v out_of_hours=%v priority=%q", found, ooh, prio)
	}
	started := env.log.of(bus.HandoffStarted)
	if len(started) != 1 || !strings.Contains(started[0].Reason, "out_of_hours") || strings.Contains(started[0].Reason, "priority_high") {
		t.Fatalf("handoff.started = %+v", started)
	}
}

func TestBusinessHours_InHoursHandoffIsNotMarked(t *testing.T) {
	env := salesRuntime(t)
	env.escalate.Store(true)
	env.inbound(t, "p-1", "quiero hablar con alguien")
	prio, ooh, found := env.handoffRow(t)
	if !found || ooh || prio != "normal" {
		t.Fatalf("handoff: found=%v out_of_hours=%v priority=%q", found, ooh, prio)
	}
}

func TestUrgent_EventHasNoMessageText(t *testing.T) {
	env := salesRuntime(t)
	env.inbound(t, "p-0", "hola, ¿tienen pizza?")
	if n := len(env.log.of(bus.CustomerPriority)); n != 0 {
		t.Fatalf("ordinary message raised %d priority events", n)
	}
	env.inbound(t, "p-1", "Esto es una ESTAFA, quiero mi devolución. Mi tarjeta termina en 4111")
	got := env.log.of(bus.CustomerPriority)
	if len(got) != 1 || got[0].Reason != "urgent" || got[0].Conversation == "" || got[0].Identity.Tenant != env.tid {
		t.Fatalf("customer.priority = %+v", got)
	}
	requireContentFree(t, got[0], "estafa", "ESTAFA", "devoluci", "4111", "tarjeta", "cust-1")
	if got[0].Ref != "" {
		t.Fatalf("ref must stay empty: %+v", got[0])
	}
}

func TestUrgent_VIPContactRaisesPriorityEvent(t *testing.T) {
	env := salesRuntime(t)
	env.inbound(t, "p-0", "hola")
	if _, err := env.rt.db.ExecContext(t.Context(), "UPDATE contacts SET vip = 1"); err != nil {
		t.Fatal(err)
	}
	env.inbound(t, "p-1", "buenas tardes")
	got := env.log.of(bus.CustomerPriority)
	if len(got) != 1 || got[0].Reason != "vip" {
		t.Fatalf("customer.priority = %+v", got)
	}
	requireContentFree(t, got[0], "buenas", "cust-1")
}

func TestUrgent_EscalationGetsHighPriorityHandoff(t *testing.T) {
	env := salesRuntime(t)
	env.escalate.Store(true)
	env.inbound(t, "p-1", "Voy a poner una queja en la Superintendencia")
	prio, ooh, found := env.handoffRow(t)
	if !found || prio != "high" || ooh {
		t.Fatalf("handoff: found=%v priority=%q out_of_hours=%v", found, prio, ooh)
	}
	started := env.log.of(bus.HandoffStarted)
	if len(started) != 1 || !strings.Contains(started[0].Reason, "priority_high") {
		t.Fatalf("handoff.started = %+v", started)
	}
}

func TestBusinessHours_ClosedNoticeAsksNeedNameContactAndGivesHours(t *testing.T) {
	env := salesRuntime(t)
	env.writeHours(t)
	got := env.rt.closedNotice(time.Now())
	for _, want := range []string{"out of hours", "Business hours:", "09:00-18:00", "what they need", "name", "contact", "escalate_human"} {
		if !strings.Contains(got, want) {
			t.Errorf("closed notice lacks %q: %q", want, got)
		}
	}
}

func TestBusinessHours_HoursSummaryGroupsDays(t *testing.T) {
	day := config.DayHours{Open: "08:00", Close: "19:00"}
	w := config.WeekHours{Monday: day, Tuesday: day, Wednesday: day, Thursday: day, Friday: day, Saturday: day}
	if got := hoursSummary(w); got != "Monday-Saturday 08:00-19:00" {
		t.Fatalf("summary = %q", got)
	}
}

func TestBusinessHours_ClosedBackstopCreatesOneOutOfHoursHandoff(t *testing.T) {
	env := salesRuntime(t)
	env.writeHours(t)
	env.inbound(t, "p-1", "hola, quiero una pizza grande")
	if _, _, found := env.handoffRow(t); found {
		t.Fatal("the first closed message must only be answered, not handed off")
	}
	env.inbound(t, "p-2", "soy Ana, mi cel es 3001234567")
	prio, ooh, found := env.handoffRow(t)
	if !found || !ooh || prio != "normal" {
		t.Fatalf("handoff: found=%v out_of_hours=%v priority=%q", found, ooh, prio)
	}
	env.inbound(t, "p-3", "gracias")
	started := env.log.of(bus.HandoffStarted)
	if len(started) != 1 || !strings.Contains(started[0].Reason, "out_of_hours") {
		t.Fatalf("handoff.started = %+v", started)
	}
	var n int
	if err := env.rt.db.QueryRowContext(t.Context(), "SELECT COUNT(*) FROM handoffs").Scan(&n); err != nil || n != 1 {
		t.Fatalf("handoff rows = %d err=%v", n, err)
	}
}

func TestBusinessHours_OpenNoBackstopHandoff(t *testing.T) {
	env := salesRuntime(t)
	env.inbound(t, "p-1", "hola")
	env.inbound(t, "p-2", "una pizza")
	if _, _, found := env.handoffRow(t); found {
		t.Fatal("an open business must not create a handoff")
	}
}
