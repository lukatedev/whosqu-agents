package engine

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/bus"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
)

func TestLey1581WA_PipelineBypassesModel(t *testing.T) {
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return ext.ModelResponse{}, nil }
	_, rt := parityRuntime(t, p8Routes, func(o *Options) { o.Gateway = gw })
	ctx := t.Context()
	msg := p8Message("quiero darme de baja")
	if retry, err := rt.handle(ctx, bus.Item{ID: "dr1", Message: msg}); retry || err != nil {
		t.Fatalf("handle: retry=%v err=%v", retry, err)
	}
	if n := len(gw.GenerateCalls()); n != 0 {
		t.Fatalf("model called %d times for a data-rights command", n)
	}
	contact, err := rt.router.Find(ctx, msg.Channel, msg.SenderID)
	if err != nil {
		t.Fatal(err)
	}
	c, err := rt.router.Consent(ctx, contact)
	if err != nil || c.OptOutAt.IsZero() {
		t.Fatalf("opt-out not recorded: %+v err=%v", c, err)
	}
	var out string
	if err := rt.db.QueryRowContext(ctx, `SELECT payload_json FROM outbox WHERE idempotency_key = 'ley1581:dr1'`).Scan(&out); err != nil || out == "" {
		t.Fatalf("reply not queued: %v", err)
	}
}

func TestLey1581WA_CommandsNotMerged(t *testing.T) {
	_, rt := parityRuntime(t, p8Routes+"debounce:\n  delay: 3s\n  max_hold: 12s\n", nil)
	mk := func(id, text string, at time.Time) bus.Item {
		m := p8Message(text)
		m.PlatformID = id
		return bus.Item{ID: id, ReceivedAt: at, Message: m}
	}
	now := time.Now()
	for _, cmd := range []string{"darme de baja", "quiero ver mis datos", "eliminar mis datos", "confirmar", "stop"} {
		if rt.mergeable(mk("c", cmd, now)) {
			t.Errorf("mergeable(%q) = true, want false", cmd)
		}
		units := planUnits([]bus.Item{mk("a", "hola", now), mk("b", cmd, now.Add(time.Second))},
			rt.mergeable, rt.rtCfg.Debounce.Delay, rt.rtCfg.Debounce.MaxHold)
		if len(units) != 2 {
			t.Errorf("%q merged with a neighbour: %d units", cmd, len(units))
		}
	}
	if !rt.mergeable(mk("o", "hola, baja el precio", now)) {
		t.Error("ordinary text must stay mergeable")
	}
}

func TestLey1581WA_SimulatorNeverRunsCommands(t *testing.T) {
	e, tid := simEngine(t, func(int32) ext.ModelResponse { return text("respuesta simulada") })
	if _, err := e.Simulate(t.Context(), tid, SimRequest{Messages: []string{"hola"}}); err != nil {
		t.Fatal(err)
	}
	tables := []string{"contacts", "conversations", "messages", "outbox", "agent_state"}
	before := map[string]int{}
	for _, tb := range tables {
		before[tb] = countRows(t, e, tid, tb)
	}
	res, err := e.Simulate(t.Context(), tid, SimRequest{Messages: []string{"quiero darme de baja", "eliminar mis datos", "confirmar", "mis datos"}})
	if err != nil || len(res.Turns) != 4 {
		t.Fatalf("simulate: %+v err=%v", res, err)
	}
	for _, turn := range res.Turns {
		if !strings.Contains(turn.Reply, "respuesta simulada") && turn.Reply == "" {
			t.Errorf("turn %q has no model reply", turn.Message)
		}
	}
	for _, tb := range tables {
		if got := countRows(t, e, tid, tb); got != before[tb] {
			t.Errorf("table %s changed by simulation: %d -> %d", tb, before[tb], got)
		}
	}
}

func TestLey1581WA_DisabledWithoutHomeLedger(t *testing.T) {
	gw := extfake.NewGateway()
	gw.GenerateFn = func(context.Context, ext.ModelRequest) (ext.ModelResponse, error) { return ext.ModelResponse{}, nil }
	_, rt := parityRuntime(t, p8Routes, func(o *Options) { o.Gateway = gw })
	rt.e.opts.Home = ""
	msg := p8Message("quiero darme de baja")
	// The empty scripted model may still fail the normal pipeline; the feature
	// being off must not surface as an error of its own.
	if _, err := rt.handle(t.Context(), bus.Item{ID: "nh1", Message: msg}); errors.Is(err, assemble.ErrDataRightsNoHome) {
		t.Fatalf("missing home surfaced as an error instead of switching the feature off: %v", err)
	}
	var n int
	if err := rt.db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM outbox WHERE idempotency_key = 'ley1581:nh1'`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("data-rights reply queued without a ledger: n=%d err=%v", n, err)
	}
	if contact, err := rt.router.Find(t.Context(), msg.Channel, msg.SenderID); err == nil {
		if c, err := rt.router.Consent(t.Context(), contact); err == nil && !c.OptOutAt.IsZero() {
			t.Fatal("opt-out recorded without a privacy ledger")
		}
	}
}
