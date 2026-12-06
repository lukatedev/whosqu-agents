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
	"flag"
	"fmt"
	"io"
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
	calls int
	start time.Time
}

type bench struct {
	delay     time.Duration
	pending   sync.Map // platform id -> chan time.Time
	modelCall atomic.Int64
	inflight  atomic.Int64
	chMu      sync.Mutex
	channels  map[core.TenantID]*fake.Channel
}

func (b *bench) Generate(ctx context.Context, req ext.ModelRequest) (ext.ModelResponse, error) {
	b.modelCall.Add(1)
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
			return resp(model, core.Part{ToolCall: &core.ToolCall{ID: "c" + strconv.FormatInt(b.modelCall.Load(), 10), Name: "kb_search", Args: json.RawMessage(`{"query":"envio horario precio"}`)}}), nil
		}
	}
	return resp(model, core.Part{Text: "Hola, con gusto le ayudamos. Cuenteme en que podemos servirle."}), nil
}

func resp(model string, p core.Part) ext.ModelResponse {
	return ext.ModelResponse{Model: model, Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{p}},
		Usage: core.Usage{InputTokens: 900, OutputTokens: 60}}
}

func (b *bench) Embed(ctx context.Context, req ext.EmbedRequest) (ext.EmbedResponse, error) {
	vecs := make([][]float32, len(req.Texts))
	for i := range vecs {
		vecs[i] = make([]float32, 8)
		vecs[i][0] = 1
	}
	return ext.EmbedResponse{Model: req.Model, Dim: 8, Vectors: vecs}, nil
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
	f.b.chMu.Lock()
	f.b.channels[cfg.Tenant] = c
	f.b.chMu.Unlock()
	return c, nil
}

func (b *bench) channel(ctx context.Context, t core.TenantID) (*fake.Channel, error) {
	for {
		b.chMu.Lock()
		c := b.channels[t]
		b.chMu.Unlock()
		if c != nil {
			return c, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(20 * time.Millisecond):
		}
	}
}

func main() {
	var (
		agents    = flag.Int("agents", 1, "synthetic tenants")
		delayMs   = flag.Int("delay-ms", 0, "simulated provider latency per model call")
		customers = flag.Int("customers", 2, "concurrent customers per agent")
		thinkMs   = flag.Int("think-ms", 5000, "mean customer think time between messages")
		window    = flag.Duration("window", 45*time.Second, "measured load window")
		grace     = flag.Duration("grace", 30*time.Second, "extra time to drain after the window")
		startupTO = flag.Duration("startup-timeout", 10*time.Minute, "give up when the engine is not ready after this long")
		tmplID    = flag.String("template", "shop-general", "community template id")
		out       = flag.String("out", "", "write the JSON result here (default stdout)")
	)
	flag.Parse()
	res := result{Agents: *agents, ProviderDelayMs: *delayMs, CustomersPerAgt: *customers, ThinkMeanMs: *thinkMs,
		WindowSec: window.Seconds(), Template: *tmplID, GoVersion: runtime.Version(), GOMAXPROCS: runtime.GOMAXPROCS(0),
		GOMEMLIMIT: os.Getenv("GOMEMLIMIT"), LLMSlots: 8}
	err := run(&res, *agents, time.Duration(*delayMs)*time.Millisecond, *customers, time.Duration(*thinkMs)*time.Millisecond, *window, *grace, *startupTO, *tmplID)
	if err != nil {
		res.Error = err.Error()
	}
	res.RSSPeakMB = vmHWMMB()
	res.CgroupPeakMB = cgroupPeakMB()
	enc, _ := json.MarshalIndent(res, "", "  ")
	if *out != "" {
		_ = os.WriteFile(*out, enc, 0o644)
	} else {
		fmt.Println(string(enc))
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "whosqu-bench:", err)
	}
	// Exit explicitly: a saturated engine may be slow to stop and must not hold the run.
	os.Exit(0)
}

func run(res *result, n int, delay time.Duration, customers int, think, window, grace, startupTO time.Duration, tmplID string) error {
	base, err := os.MkdirTemp("", "whosqu-bench-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(base)
	home := config.Home(filepath.Join(base, "home"))
	if err := home.Init(); err != nil {
		return err
	}
	t0 := time.Now()
	if err := provision(home, n, tmplID); err != nil {
		return fmt.Errorf("provision: %w", err)
	}
	res.ProvisionSec = time.Since(t0).Seconds()

	b := &bench{delay: delay, channels: map[core.TenantID]*fake.Channel{}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	cpu0, t1 := cpuTime(), time.Now()
	inst, err := app.New(
		app.WithHome(home), app.WithDevelopment(true), app.WithGateway(b),
		app.WithSecrets(extfake.NewTenantSecretResolver()), app.WithChannelFactory(factory{b}),
		app.WithLogger(slog.New(slog.NewTextHandler(io.Discard, nil))),
	).Build(ctx)
	if err != nil {
		return fmt.Errorf("build: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- inst.Engine().Run(ctx) }()
	defer func() {
		cancel()
		// Bounded teardown: report the result even when a saturated engine is slow to stop.
		closed := make(chan struct{})
		go func() { <-done; _ = inst.Close(); close(closed) }()
		select {
		case <-closed:
		case <-time.After(20 * time.Second):
			fmt.Fprintln(os.Stderr, "whosqu-bench: engine did not stop within 20s")
		}
	}()
	select {
	case <-inst.Engine().Ready():
	case err := <-done:
		return fmt.Errorf("engine exited before readiness: %w", err)
	case <-time.After(startupTO):
		res.StartupSec = time.Since(t1).Seconds()
		return fmt.Errorf("engine not ready after %s with %d agents (startup timeout)", startupTO, n)
	}
	res.StartupSec = time.Since(t1).Seconds()
	fmt.Fprintf(os.Stderr, "ready after %.1fs\n", res.StartupSec)
	res.CPUPercentStart = 100 * (cpuTime() - cpu0).Seconds() / res.StartupSec
	var (
		mu        sync.Mutex
		turns     []turn
		delivErrs atomic.Int64
		timeouts  atomic.Int64
		sent      atomic.Int64
		replied   atomic.Int64
		loadStart = time.Now()
		loadEnd   = loadStart.Add(window)
	)
	cpuLoad0 := cpuTime()
	var wg sync.WaitGroup
	for a := 0; a < n; a++ {
		tid := core.TenantID(tenantName(a))
		for c := 0; c < customers; c++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				ch, err := b.channel(ctx, tid)
				if err != nil {
					return
				}
				rng := rand.New(rand.NewPCG(uint64(a), uint64(c)+1))
				sleep(ctx, time.Duration(rng.Float64()*float64(think)))
				for seq := 0; time.Now().Before(loadEnd) && ctx.Err() == nil; seq++ {
					calls := 1
					text := plainPhrases[rng.IntN(len(plainPhrases))]
					if seq%2 == 0 {
						calls, text = 2, lookupPhrases[rng.IntN(len(lookupPhrases))]
					}
					id := fmt.Sprintf("m-%d-%d-%d", a, c, seq)
					reply := make(chan time.Time, 1)
					b.pending.Store(id, reply)
					start := time.Now()
					sent.Add(1)
					b.inflight.Add(1)
					err := ch.Deliver(ctx, core.InboundMessage{PlatformID: id, ChatID: fmt.Sprintf("chat-%d", c),
						SenderID: fmt.Sprintf("customer-%d", c), Text: text, SentAt: start.UTC()})
					if err != nil {
						delivErrs.Add(1)
						b.pending.Delete(id)
						b.inflight.Add(-1)
						sleep(ctx, think)
						continue
					}
					select {
					case end := <-reply:
						replied.Add(1)
						b.inflight.Add(-1)
						mu.Lock()
						turns = append(turns, turn{lat: end.Sub(start), calls: calls, start: start})
						mu.Unlock()
					case <-time.After(grace + window):
						timeouts.Add(1)
						b.inflight.Add(-1)
						b.pending.Delete(id)
					case <-ctx.Done():
						return
					}
					sleep(ctx, time.Duration((0.5+rng.Float64())*float64(think)))
				}
			}()
		}
	}

	// Sampler: queue depth (messages delivered to the engine and not yet answered).
	var qSum, qN, qMax int64
	sampleDone := make(chan struct{})
	go func() {
		defer close(sampleDone)
		tk := time.NewTicker(250 * time.Millisecond)
		defer tk.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case now := <-tk.C:
				if now.After(loadEnd) {
					return
				}
				q := b.inflight.Load()
				qSum += q
				qN++
				qMax = max(qMax, q)
			}
		}
	}()
	time.Sleep(time.Until(loadEnd))
	<-sampleDone
	cpuLoad := cpuTime() - cpuLoad0
	callsAtEnd := b.modelCall.Load()
	// Drain: let in-flight turns finish.
	drained := make(chan struct{})
	go func() { wg.Wait(); close(drained) }()
	select {
	case <-drained:
	case <-time.After(grace):
	}
	res.Incomplete = b.inflight.Load()
	cancel()

	mu.Lock()
	all := slices.Clone(turns)
	mu.Unlock()
	var lat, over []float64
	for _, t := range all {
		if !t.start.Before(loadEnd) {
			continue
		}
		ms := float64(t.lat) / float64(time.Millisecond)
		lat = append(lat, ms)
		over = append(over, ms-float64(t.calls)*float64(delay)/float64(time.Millisecond))
		if t.calls == 2 {
			res.ToolTurns++
		}
	}
	res.TurnsTotal = len(all)
	res.Turns = len(lat)
	res.Throughput = float64(len(lat)) / window.Seconds()
	res.OfferedPerSec = float64(sent.Load()) / window.Seconds()
	res.LatP50Ms, res.LatP95Ms, res.LatP99Ms = pct(lat, 50), pct(lat, 95), pct(lat, 99)
	res.OverheadP50Ms, res.OverheadP95Ms, res.OverheadP99Ms = pct(over, 50), pct(over, 95), pct(over, 99)
	res.ModelCalls = callsAtEnd
	if qN > 0 {
		res.QueueMean = float64(qSum) / float64(qN)
	}
	res.QueueMax = qMax
	res.CPUPercent = 100 * cpuLoad.Seconds() / window.Seconds()
	res.DeliverErrors, res.Timeouts = delivErrs.Load(), timeouts.Load()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	res.HeapInuseMB = float64(ms.HeapInuse) / (1 << 20)
	return nil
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
	const runtimeYAML = "channels:\n  - type: fake\n    account: probe\nroutes:\n  - match: default\n    profile: customer\nrates:\n  per_minute: 100000\n  burst: 100000\n"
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
