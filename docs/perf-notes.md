# Capacity investigation

## Baseline profiles

The baseline was commit `71e1937` with profiling added to the harness. The diagnostic cells used CPU affinity 0 and 1, `GOMAXPROCS=2`, `GOMEMLIMIT=256MiB`, two customers per agent and a zero-delay scripted model. They ran under the shared benchmark lock. The sandbox could not connect to the systemd user bus, so these captures used CPU affinity. The historical results in [benchmarks.md](benchmarks.md) used a dedicated 2 vCPU / 4 GB scope.

The original startup path timed out at 110 seconds in both baseline captures. A repeat at 250 agents also timed out at 240 seconds. To capture steady state at both sizes, a temporary baseline copy constructed all eager runtimes before starting their pumps. It then used the original dispatch, outbox, scheduler, model override and closed-loop traffic. The 10-second load window had an 8-second drain. The temporary change isolates steady-state cost from startup starvation. Its startup times are diagnostic figures.

| Phase | Agents | Ready | SQLite prepare CPU | Inbox pump CPU | Outbox pump CPU | Sampled Go heap |
|---|---:|---:|---:|---:|---:|---:|
| Original startup | 250 | Timed out | 53.4% | 41.2% | 46.8% | 18.2 MiB |
| Original startup | 500 | Timed out | 52.6% | 41.9% | 46.4% | 21.8 MiB |
| Steady diagnostic | 250 | 4.36 s | 49.6% | 26.1% | 26.5% | 19.7 MiB |
| Steady diagnostic | 500 | 8.55 s | 58.3% | 27.0% | 24.6% | 37.2 MiB |

CPU columns use cumulative profile time and overlap. In the steady diagnostic, peak process RSS reached 596 MiB and 1,183 MiB at 250 and 500, respectively. Go heap pprof omits SQLite allocations outside Go's heap and other process memory. The old load harness reported 163 and 885 outstanding replies after drain.

- Eager startup let the 200 ms inbox and outbox ticks run while the engine was still opening other tenants. The two pumps accounted for about 88% of startup CPU at both sizes. Polls repeatedly prepared SQLite statements for empty claims and pause reads. Pause checks alone used about 21% of startup CPU and 22% to 30% in the steady diagnostic.
- Block profiles showed blocking in SQL query and execution paths, along with expected channel and timer waits. At startup, mutex profiles attributed over 97% of contention delay to `database/sql.(*DB).retry`. In the 500-agent steady capture, about 40% of mutex delay passed through the shared global pause query. Delay profiles accumulate time across goroutines.
- The LRU's 16-entry limit applied to handles that could be evicted. Eager runtimes each held a reference to their own database, so the startup profiles point to repeated SQL work on open databases. They provide little evidence of LRU reopen churn in this workload. Runtime assembly accounted for about 46% of sampled steady-state Go heap at both sizes, including tool registration. Tenant configuration and instructions are read into registration snapshots. The workload used no real embeddings.
- The existing SQLite settings already use WAL, `synchronous=NORMAL`, foreign keys, a 5-second busy timeout and immediate write transactions. SQL preparation was prominent enough to reuse the global and tenant pause statements and remove empty polling. The captures did not establish a benefit from changing mmap, page-cache size, busy timeout or durability.
- The old harness injected a gateway override. Its JSON advertised eight LLM slots, but the scripted model never passed through that limiter or provider budget accounting. The privacy ledger's explicit fsyncs belong to privacy and restore operations. The baseline profiles did not establish fsync or per-turn JSON/YAML parsing as a leading cost. The new harness uses the normal gateway with a scripted provider, so its overhead includes budget and plan checks.

## Runtime behavior

Readiness follows tenant registration and receiver launch. A new tenant keeps its validated configuration and its configured receiver endpoints. Its first inbound message or API action builds the runtime, including opening the database. Recovery discovers existing databases after readiness and activates tenants with queued work. Configured jobs may also activate a tenant without inbound traffic. A dormant tenant with existing data can wake for a scheduled job, an approval decision, a handoff reply or a housekeeping deadline.

Idle eviction waits for borrowers, turns and delivery or scheduler work, and keeps a runtime available for pending unpaused queues. A message arriving during teardown waits for teardown to finish before acquiring a runtime. Rate buckets keep any debt across eviction. Outstanding provider grounding backoff delays eviction until the backoff expires. Queue claims, audit writes, retry state and outbound delivery progress still use durable storage. Batching covers tenant registration and release of deferred inbox claims.

| Setting | Default |
|---|---|
| `WHOSQU_AGENT_IDLE` | `10m`, a Go duration |
| `WHOSQU_MAX_OPEN_TENANT_DBS` | 32 per Go CPU, bounded to 16–128 before the file-descriptor limit is applied. In-use handles can exceed the cache limit. |
| `WHOSQU_LLM_SLOTS` | 16 per Go CPU, capped at 128. The gateway shares the slots across tenants. |

Cold construction runs concurrently up to the Go CPU budget, capped at eight. Set the environment variables for the daemon or use the corresponding options in an app builder.

## Harness

`heavy make bench-capacity` runs the confined matrix. At 500 registrations the default cohorts are 25, 50, 125 and 500 active tenants. `BENCH_ACTIVE_PCTS` overrides the cohorts. `BENCH_REPS` controls repetitions and defaults to three. `BENCH_STARTUP_TIMEOUT` defaults to `600s`. `BENCH_CELL_TIMEOUT` covers the whole cell, including provisioning and teardown. Each repetition gets a systemd scope and private temporary directory. The script stops the entire scope before cleaning the directory.

Set `BENCH_PROFILE=1` to capture startup and steady CPU, heap, block and mutex profiles for each repetition. Heap is a sampled snapshot. Block and mutex profiles accumulate from startup, so use `go tool pprof -base startup-block.pprof steady-block.pprof` and the corresponding mutex command for a steady-only comparison. `BENCH_WRITE_DOCS=0` keeps the published historical report and still writes the run's median summary.

A smoke run without the systemd bus used CPU affinity 0 and 1 and the benchmark's Go memory setting. Each case used 50 registrations, two customers per active agent, zero provider delay, 1-second mean think time and an 8-second load window plus an 8-second drain.

| Active agents | Ready | Cold activation p50 / p95 | Warm turn p50 / p95 | Replies/s in window | Peak RSS | Errors |
|---:|---:|---:|---:|---:|---:|---:|
| 13 of 50 | 54 ms | 222 / 419 ms | 20 / 72 ms | 26.1 | 58 MiB | 0 |
| 50 of 50 | 44 ms | 1,100 / 2,911 ms | 116 / 516 ms | 75.1 | 111 MiB | 0 |

These smoke cases verify activation and warm traffic at a small scale. The orchestrator's confined 500-agent runs remain to be measured. Local profiles and JSON from the investigation are in `/tmp/whosqu-perf-500/`.

## Implementation by file

| File | Change |
|---|---|
| [engine.go](../internal/engine/engine.go) | Batch registration, limit concurrent construction and share the configurable model pool. Launch receivers before background recovery. |
| [activation.go](../internal/engine/activation.go) | Discover persisted work, arm cold deadlines and evict idle runtimes with a teardown barrier for concurrent ingress. |
| [runtime.go](../internal/engine/runtime.go) | Own prepared pause reads and maintenance deadlines for one active runtime. Release resources on teardown and activation failure. |
| [work.go](../internal/engine/work.go) | Run queue and scheduler work on wakeups and deadlines. |
| [pipeline.go](../internal/engine/pipeline.go) | Arm retry and debounce deadlines, batch deferred claims and retry approval-resume database errors. |
| [state.go](../internal/engine/state.go) | Read pause flags without creating a new database during health checks. Wake work when pause state changes. |
| [reload.go](../internal/engine/reload.go) | Discover work on the replacement slot after reload. |
| [bus/inbox.go](../internal/bus/inbox.go) | Look up pending retry and lease deadlines, continue past unreadable rows and return deferred claims in a single write. |
| [outbox/db.go](../internal/outbox/db.go) | Find the next retry, lease or ready item while honoring alert delivery during pause. |
| [scheduler/db.go](../internal/scheduler/db.go) | Find the next persisted job deadline and signal job changes. |
| [store/lru.go](../internal/store/lru.go) | Size the idle database cache against CPU and file-descriptor limits and register tenants transactionally. |
| [gateway/service.go](../internal/gateway/service.go) | Expose the grounding cooldown deadline used by idle eviction. |
| [limits/rate.go](../internal/limits/rate.go) | Discard fully refilled buckets and preserve outstanding token debt. |
| [admin/server.go](../internal/admin/server.go), [admin/handlers.go](../internal/admin/handlers.go) | Expose the tenant wakeup through the admin interface and signal decisions and committed handoff replies. |
| [app/app.go](../pkg/app/app.go), [app/scaling.go](../pkg/app/scaling.go) | Wire programmatic options and validate environment configuration. |
| [whosqu-bench/main.go](../cmd/whosqu-bench/main.go), [profile.go](../cmd/whosqu-bench/profile.go) | Drive demand bursts through the real gateway and capture phase latency, resources and pprof data. |
| [bench-capacity.sh](../scripts/bench-capacity.sh), [bench-capacity-render.py](../scripts/bench-capacity-render.py) | Run repetitions in separate scopes and report medians with failed repetitions visible. |

The new tests cover first-message activation, contention during teardown, duplicate inbound delivery after eviction, audit chain verification, claimed inbox recovery, outbox retries and scheduled reactivation. Additional tests cover token debt and environment configuration. [Activation tests](../internal/engine/activation_test.go) · [Limiter test](../internal/limits/limits_test.go) · [Configuration tests](../pkg/app/scaling_test.go)
