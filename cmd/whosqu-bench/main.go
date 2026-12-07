//go:build bench

// Command whosqu-bench is the capacity harness behind scripts/bench-capacity.sh.
//
// It builds N synthetic tenants from a community template inside a temporary
// home (never the real one), runs the real engine with a scripted fake model
// provider that sleeps a configurable latency per call, drives it through the
// fake channel's ingress path with closed-loop synthetic customers, and prints
// one JSON result. No network and no real model are involved.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/lukatedev/whosqu-agents/internal/assemble"
	"github.com/lukatedev/whosqu-agents/internal/channels/fake"
	"github.com/lukatedev/whosqu-agents/internal/config"
	"github.com/lukatedev/whosqu-agents/internal/templates"
	"github.com/lukatedev/whosqu-agents/pkg/app"
	"github.com/lukatedev/whosqu-agents/pkg/core"
	"github.com/lukatedev/whosqu-agents/pkg/ext"
	"github.com/lukatedev/whosqu-agents/pkg/ext/extfake"
	"github.com/lukatedev/whosqu-agents/templates/community"
)

// lookupPhrases make the fake model call kb_search first (two model calls per turn).
var lookupPhrases = []string{
	"Hola, cuanto cuesta el envio a Medellin y cuanto demora?",
	"Buenas tardes, tienen disponible el producto de la referencia 1042 en talla M?",
	"Quisiera saber los metodos de pago que aceptan y si hay descuento por pago de contado.",
	"Hasta que hora atienden hoy y donde queda el local?",
}

// plainPhrases are answered with one model call.
var plainPhrases = []string{
	"Gracias, muy amable.",
	"Perfecto, quedo atento.",
	"Hola, buenos dias.",
	"Ok, entonces lo pienso y les escribo mas tarde.",
}

type result struct {
	Agents          int     `json:"agents"`
	ActivePct       int     `json:"active_pct"`
	ActiveAgents    int     `json:"active_agents"`
	ProviderDelayMs int     `json:"provider_delay_ms"`
	CustomersPerAgt int     `json:"customers_per_agent"`
	ThinkMeanMs     int     `json:"think_mean_ms"`
	WindowSec       float64 `json:"window_sec"`
	Template        string  `json:"template"`
	GoVersion       string  `json:"go_version"`
	GOMAXPROCS      int     `json:"gomaxprocs"`
	GOMEMLIMIT      string  `json:"gomemlimit"`
	LLMSlots        int     `json:"llm_slots"`

	ProvisionSec float64 `json:"provision_sec"`
	StartupSec   float64 `json:"startup_sec"`
	Ready        bool    `json:"ready"`
	Activations  int     `json:"cold_activations"`
	ColdP50Ms    float64 `json:"cold_activation_p50_ms"`
	ColdP95Ms    float64 `json:"cold_activation_p95_ms"`
	FirstP50Ms   float64 `json:"first_reply_p50_ms"`
	FirstP95Ms   float64 `json:"first_reply_p95_ms"`
	WarmTurns    int     `json:"warm_turns"`

	Turns           int     `json:"turns_completed_in_window"`
	TurnsTotal      int     `json:"turns_completed_total"`
	Throughput      float64 `json:"throughput_msgs_per_sec"`
	OfferedPerSec   float64 `json:"offered_msgs_per_sec"`
	LatP50Ms        float64 `json:"turn_latency_p50_ms"`
	LatP95Ms        float64 `json:"turn_latency_p95_ms"`
	LatP99Ms        float64 `json:"turn_latency_p99_ms"`
	OverheadP50Ms   float64 `json:"engine_overhead_p50_ms"`
	OverheadP95Ms   float64 `json:"engine_overhead_p95_ms"`
	OverheadP99Ms   float64 `json:"engine_overhead_p99_ms"`
	ModelCalls      int64   `json:"model_calls"`
	ToolTurns       int     `json:"tool_turns"`
	QueueMean       float64 `json:"queue_depth_mean"`
	QueueMax        int64   `json:"queue_depth_max"`
	CPUPercent      float64 `json:"cpu_percent_of_one_core_window"`
	CPUPercentStart float64 `json:"cpu_percent_of_one_core_startup"`
	RSSPeakMB       float64 `json:"rss_peak_mb"`
	CgroupPeakMB    float64 `json:"cgroup_peak_mb"`
	HeapInuseMB     float64 `json:"go_heap_inuse_end_mb"`
	DeliverErrors   int64   `json:"deliver_errors"`
	Timeouts        int64   `json:"reply_timeouts"`
	Incomplete      int64   `json:"unanswered_at_end"`
	Error           string  `json:"error,omitempty"`
}

type turn struct {
	lat   time.Duration
	end   time.Time
	calls int
	first bool
}

type timingKey struct{}
type deliveryTiming struct{ activation time.Duration }

type bench struct {
	delay     time.Duration
	pending   sync.Map // reply platform ID -> chan time.Time
	modelCall atomic.Int64
	inflight  atomic.Int64
	channels  map[core.TenantID]*fake.Channel
}

func (*bench) Name() string { return "scripted" }

func (b *bench) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	callID := b.modelCall.Add(1)
	if b.delay > 0 {
		t := time.NewTimer(b.delay)
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ext.ModelResponse{}, ctx.Err()
		}
	}
	model := "fake/scripted"
	text := ""
	if n := len(req.Messages); n > 0 {
		last := req.Messages[n-1]
		for _, p := range last.Parts {
			if p.ToolResult != nil {
				return resp(model, core.Part{Text: "Con gusto. Segun la informacion disponible, le confirmo lo solicitado."}), nil
			}
			text += p.Text
		}
	}
	for _, p := range lookupPhrases {
		if strings.Contains(text, p) {
			return resp(model, core.Part{ToolCall: &core.ToolCall{ID: "c" + strconv.FormatInt(callID, 10), Name: "kb_search", Args: json.RawMessage(`{"query":"envio horario precio"}`)}}), nil
		}
	}
	return resp(model, core.Part{Text: "Hola, con gusto le ayudamos. Cuenteme en que podemos servirle."}), nil
}

func resp(model string, p core.Part) ext.ModelResponse {
	return ext.ModelResponse{Model: model, Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{p}},
		Usage: core.Usage{InputTokens: 900, OutputTokens: 60}}
}

type providerFactory struct{ b *bench }

func (providerFactory) Kind() string { return "scripted" }
func (f providerFactory) New(context.Context, ext.ProviderConfig) (ext.Provider, error) {
	return f.b, nil
}

type factory struct{ b *bench }

func (factory) Kind() string { return fake.Kind }
func (f factory) New(_ context.Context, cfg ext.ChannelConfig) (ext.Channel, error) {
	c := fake.New(cfg.Account)
	c.SetTenant(cfg.Tenant)
	c.OnSend = func(m core.OutboundMessage) {
		if v, ok := f.b.pending.LoadAndDelete(m.ReplyTo); ok {
			v.(chan time.Time) <- time.Now()
		}
	}
	f.b.channels[cfg.Tenant] = c
	return c, nil
}

func main() {
	var (
		agents    = flag.Int("agents", 1, "synthetic tenants")
		active    = flag.Int("active-pct", 100, "percent of registered tenants in the simultaneous burst")
		delayMs   = flag.Int("delay-ms", 0, "simulated provider latency per model call")
		customers = flag.Int("customers", 2, "concurrent customers per agent")
		thinkMs   = flag.Int("think-ms", 5000, "mean customer think time between messages")
		window    = flag.Duration("window", 45*time.Second, "measured load window")
		grace     = flag.Duration("grace", 30*time.Second, "extra time to drain after the window")
		startupTO = flag.Duration("startup-timeout", 10*time.Minute, "give up when the engine is not ready after this long")
		tmplID    = flag.String("template", "shop-general", "community template id")
		out       = flag.String("out", "", "write the JSON result here (default stdout)")
		profile   = flag.String("profile-dir", "", "write startup and steady-state pprof profiles here")
	)
	flag.Parse()
	if *agents < 1 || *active < 1 || *active > 100 || *customers < 1 || *delayMs < 0 || *thinkMs < 0 || *window <= 0 || *grace < 0 || *startupTO <= 0 {
		fmt.Fprintln(os.Stderr, "whosqu-bench: invalid load or timing flags")
		os.Exit(2)
	}
	res := result{Agents: *agents, ActivePct: *active, ActiveAgents: (*agents**active + 99) / 100,
		ProviderDelayMs: *delayMs, CustomersPerAgt: *customers, ThinkMeanMs: *thinkMs,
		WindowSec: window.Seconds(), Template: *tmplID, GoVersion: runtime.Version(), GOMAXPROCS: runtime.GOMAXPROCS(0),
		GOMEMLIMIT: os.Getenv("GOMEMLIMIT")}
	err := run(&res, *agents, time.Duration(*delayMs)*time.Millisecond, *customers, time.Duration(*thinkMs)*time.Millisecond, *window, *grace, *startupTO, *tmplID, *profile)
	if err != nil {
		res.Error = err.Error()
	}
	res.RSSPeakMB = vmHWMMB()
	res.CgroupPeakMB = cgroupPeakMB()
	if writeErr := writeResult(*out, res); writeErr != nil {
		fmt.Fprintln(os.Stderr, "whosqu-bench:", writeErr)
		os.Exit(1)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "whosqu-bench:", err)
	}
	// Exit explicitly: a saturated engine may be slow to stop and must not hold the run.
	os.Exit(0)
}

func writeResult(path string, res result) error {
	if path == "" {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(res)
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".whosqu-result-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	enc := json.NewEncoder(f)
	enc.SetIndent("", "  ")
	if err := errors.Join(enc.Encode(res), f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}

func run(res *result, n int, delay time.Duration, customers int, think, window, grace, startupTO time.Duration, tmplID, profile string) error {
	base, err := os.MkdirTemp("", "whosqu-bench-")
	if err != nil {
		return err
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.RemoveAll(base)
		}
	}()
	home := config.Home(filepath.Join(base, "home"))
	if err := home.Init(); err != nil {
		return err
	}
	t0 := time.Now()
	if err := provision(home, n, tmplID); err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	res.ProvisionSec = time.Since(t0).Seconds()

	b := &bench{delay: delay, channels: make(map[core.TenantID]*fake.Channel, n)}
	secrets := extfake.NewTenantSecretResolver()
	for a := range n {
		secrets.SetTenantSecret(core.TenantID(tenantName(a)), "SCRIPTED_KEY", "synthetic")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopStartup, err := profilePhase(profile, "startup")
	if err != nil {
		return err
	}
	cpu0, started := cpuTime(), time.Now()
	startup := time.NewTimer(startupTO)
	defer startup.Stop()
	type built struct {
		inst *app.Instance
		err  error
	}
	builtCh := make(chan built, 1)
	go func() {
		inst, err := app.New(
			app.WithHome(home), app.WithDevelopment(true), app.WithSecrets(secrets),
			app.WithProviderFactory(providerFactory{b}), app.WithChannelFactory(factory{b}),
			app.WithActivationObserver(func(ctx context.Context, _ core.TenantID, elapsed time.Duration) {
				if timing, ok := ctx.Value(timingKey{}).(*deliveryTiming); ok {
					timing.activation = elapsed
				}
			}),
			app.WithLogger(slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))),
		).Build(ctx)
		builtCh <- built{inst, err}
	}()
	finishStartup := func() {
		res.StartupSec = time.Since(started).Seconds()
		res.CPUPercentStart = 100 * (cpuTime() - cpu0).Seconds() / res.StartupSec
		stopStartup()
	}
	timeoutErr := fmt.Errorf("engine not ready after %s with %d agents (startup timeout)", startupTO, n)
	var inst *app.Instance
	select {
	case result := <-builtCh:
		if result.err != nil {
			finishStartup()
			return fmt.Errorf("build: %w", result.err)
		}
		inst = result.inst
	case <-startup.C:
		cancel()
		cleanup = false // the enclosing scope will clean up the private TMPDIR
		finishStartup()
		return timeoutErr
	}
	done := make(chan error, 1)
	go func() { done <- inst.Engine().Run(ctx) }()
	defer func() {
		cancel()
		closed := make(chan struct{})
		go func() { <-done; _ = inst.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(20 * time.Second):
			cleanup = false
			fmt.Fprintln(os.Stderr, "whosqu-bench: engine did not stop within 20s")
		}
	}()
	select {
	case <-inst.Engine().Ready():
		select {
		case err := <-done:
			done <- err
			finishStartup()
			return fmt.Errorf("engine exited before readiness: %w", err)
		default:
		}
	case err := <-done:
		done <- err
		finishStartup()
		return fmt.Errorf("engine exited before readiness: %w", err)
	case <-startup.C:
		finishStartup()
		return timeoutErr
	}
	res.Ready = true
	res.LLMSlots = inst.Engine().LLMSlots()
	finishStartup()
	fmt.Fprintf(os.Stderr, "ready after %.3fs\n", res.StartupSec)
	for a := range res.ActiveAgents {
		if b.channels[core.TenantID(tenantName(a))] == nil {
			return fmt.Errorf("missing fake channel for %s", tenantName(a))
		}
	}

	stopSteady, err := profilePhase(profile, "steady")
	if err != nil {
		return err
	}
	b.load(ctx, res, customers, think, window, grace, stopSteady)
	return nil
}

func (b *bench) load(ctx context.Context, res *result, customers int, think, window, grace time.Duration, stopSteady func()) {
	var (
		mu        sync.Mutex
		turns     []turn
		cold      []float64
		delivErrs atomic.Int64
		timeouts  atomic.Int64
		sent      atomic.Int64
		wg        sync.WaitGroup
	)
	loadEnd := time.Now().Add(window)
	cpuLoad0 := cpuTime()
	load, stopLoad := context.WithDeadline(ctx, loadEnd.Add(grace))
	defer stopLoad()

	for a := range res.ActiveAgents {
		ch := b.channels[core.TenantID(tenantName(a))]
		firstIngress := make(chan struct{})
		for c := range customers {
			wg.Go(func() {
				rng := rand.New(rand.NewPCG(uint64(a), uint64(c)+1))
				if c != 0 {
					select {
					case <-firstIngress:
					case <-load.Done():
						return
					}
				}
				chatID, sender := fmt.Sprintf("chat-%d", c), fmt.Sprintf("customer-%d", c)
				for seq := 0; time.Now().Before(loadEnd) && load.Err() == nil; seq++ {
					calls, text := 1, plainPhrases[rng.IntN(len(plainPhrases))]
					if seq%2 == 0 {
						calls, text = 2, lookupPhrases[rng.IntN(len(lookupPhrases))]
					}
					id := fmt.Sprintf("m-%d-%d-%d", a, c, seq)
					reply := make(chan time.Time, 1)
					b.pending.Store(id, reply)
					start := time.Now()
					sent.Add(1)
					b.inflight.Add(1)
					timing := &deliveryTiming{}
					err := ch.Deliver(context.WithValue(load, timingKey{}, timing), core.InboundMessage{PlatformID: id, ChatID: chatID,
						SenderID: sender, Text: text, SentAt: start.UTC()})
					first := c == 0 && seq == 0
					if first {
						close(firstIngress)
					}
					if timing.activation > 0 {
						mu.Lock()
						cold = append(cold, float64(timing.activation)/float64(time.Millisecond))
						mu.Unlock()
					}
					switch {
					case err != nil:
						delivErrs.Add(1)
					default:
						select {
						case end := <-reply:
							mu.Lock()
							turns = append(turns, turn{lat: end.Sub(start), calls: calls, end: end, first: timing.activation > 0})
							mu.Unlock()
						case <-load.Done():
							timeouts.Add(1)
						}
					}
					b.pending.Delete(id)
					b.inflight.Add(-1)
					if !time.Now().Before(loadEnd) {
						return
					}
					sleep(load, time.Duration((0.5+rng.Float64())*float64(think)))
				}
			})
		}
	}

	// Sample the number of messages awaiting replies during the offered load.
	tick := time.NewTicker(250 * time.Millisecond)
	untilEnd := time.NewTimer(time.Until(loadEnd))
	var qSum, qN, qMax int64
measure:
	for {
		select {
		case <-tick.C:
			q := b.inflight.Load()
			qSum += q
			qN++
			qMax = max(qMax, q)
		case <-untilEnd.C:
			break measure
		}
	}
	tick.Stop()
	cpuLoad := cpuTime() - cpuLoad0
	res.ModelCalls = b.modelCall.Load()
	stopSteady()
	wg.Wait()

	var first, warm, over []float64
	for _, t := range turns {
		if t.end.Before(loadEnd) {
			res.Turns++
		}
		ms := float64(t.lat) / float64(time.Millisecond)
		if t.first {
			first = append(first, ms)
		} else {
			warm = append(warm, ms)
			over = append(over, ms-float64(t.calls)*float64(b.delay)/float64(time.Millisecond))
		}
		if t.calls == 2 {
			res.ToolTurns++
		}
	}
	res.Activations, res.WarmTurns = len(cold), len(warm)
	res.ColdP50Ms, res.ColdP95Ms = pct(cold, 50), pct(cold, 95)
	res.FirstP50Ms, res.FirstP95Ms = pct(first, 50), pct(first, 95)
	res.LatP50Ms, res.LatP95Ms, res.LatP99Ms = pct(warm, 50), pct(warm, 95), pct(warm, 99)
	res.OverheadP50Ms, res.OverheadP95Ms, res.OverheadP99Ms = pct(over, 50), pct(over, 95), pct(over, 99)
	res.TurnsTotal = len(turns)
	res.Throughput = float64(res.Turns) / window.Seconds()
	res.OfferedPerSec = float64(sent.Load()) / window.Seconds()
	if qN > 0 {
		res.QueueMean = float64(qSum) / float64(qN)
	}
	res.QueueMax = qMax
	res.CPUPercent = 100 * cpuLoad.Seconds() / window.Seconds()
	res.DeliverErrors, res.Timeouts = delivErrs.Load(), timeouts.Load()
	res.Incomplete = res.Timeouts
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	res.HeapInuseMB = float64(ms.HeapInuse) / (1 << 20)
}

func tenantName(i int) string { return fmt.Sprintf("bench-%04d", i) }

func sleep(ctx context.Context, d time.Duration) {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

func pct(v []float64, p float64) float64 {
	if len(v) == 0 {
		return 0
	}
	s := slices.Clone(v)
	slices.Sort(s)
	i := int(float64(len(s))*p/100+0.5) - 1
	return s[min(max(i, 0), len(s)-1)]
}

func cpuTime() time.Duration {
	var ru syscall.Rusage
	_ = syscall.Getrusage(syscall.RUSAGE_SELF, &ru)
	return time.Duration(ru.Utime.Nano() + ru.Stime.Nano())
}

func vmHWMMB() float64 { return statusKB("/proc/self/status", "VmHWM:") / 1024 }

func statusKB(path, key string) float64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, key) {
			f := strings.Fields(l)
			if len(f) >= 2 {
				v, _ := strconv.ParseFloat(f[1], 64)
				return v
			}
		}
	}
	return 0
}

// cgroupPeakMB is the peak memory of the cgroup the harness runs in (the
// systemd scope when confined), including page cache and kernel memory.
func cgroupPeakMB() float64 {
	b, err := os.ReadFile("/proc/self/cgroup")
	if err != nil {
		return 0
	}
	_, p, ok := strings.Cut(strings.TrimSpace(string(b)), "::")
	if !ok {
		return 0
	}
	v, err := os.ReadFile(filepath.Join("/sys/fs/cgroup", p, "memory.peak"))
	if err != nil {
		return 0
	}
	n, _ := strconv.ParseFloat(strings.TrimSpace(string(v)), 64)
	return n / (1 << 20)
}

// provision writes n synthetic tenants from a community template.
func provision(home config.Home, n int, tmplID string) error {
	src := &templates.FSSource{FS: community.FS, Root: ".", Label: "community"}
	reg := templates.NewRegistry(assemble.CompiledToolCatalog{}, src)
	if _, err := reg.Reload(context.Background()); err != nil {
		return err
	}
	tpl, ok := reg.Get(tmplID)
	if !ok {
		return fmt.Errorf("unknown template %q", tmplID)
	}
	facts := map[string]string{}
	for _, k := range tpl.Spec.RequiredFacts {
		facts[k] = "Synthetic " + k
	}
	files, err := tpl.Instantiate(facts)
	if err != nil {
		return err
	}
	plans := "plans:\n  bench:\n    daily_ai_requests: 100000000\n    daily_tool_calls: 100000000\n    daily_cost_micro_usd: 1000000000000\n    db_max_mb: 1024\n    media_max_mb: 64\n    max_profiles: 4\n"
	if err := os.WriteFile(home.PlansFile(), []byte(plans), 0o600); err != nil {
		return err
	}
	const agentYAML = "name: %q\nplan: bench\nprofiles:\n  customer:\n    kind: public\n    channels: [fake]\n    models: [fake/scripted]\n    tools: [kb_search, kb_read, escalate_human]\n"
	const runtimeYAML = "providers:\n  fake: {kind: scripted, secretref: SCRIPTED_KEY}\nprices:\n  fake/scripted: {input: 0.001, output: 0.001}\nchannels:\n  - type: fake\n    account: probe\nroutes:\n  - match: default\n    profile: customer\nrates:\n  per_minute: 100000\n  burst: 100000\n"
	for i := 0; i < n; i++ {
		tid := core.TenantID(tenantName(i))
		if err := home.InitTenant(tid, "customer"); err != nil {
			return err
		}
		dir, err := home.TenantDir(tid)
		if err != nil {
			return err
		}
		put := func(rel string, data []byte) error {
			p := filepath.Join(dir, rel)
			if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
				return err
			}
			return os.WriteFile(p, data, 0o600)
		}
		if err := put("agent.yaml", fmt.Appendf(nil, agentYAML, string(tid))); err != nil {
			return err
		}
		if err := put("runtime.yaml", []byte(runtimeYAML)); err != nil {
			return err
		}
		for name, data := range files {
			if strings.HasPrefix(name, "profiles/") || strings.HasPrefix(name, "knowledge/") {
				if err := put(name, data); err != nil {
					return err
				}
			}
		}
	}
	return nil
}
