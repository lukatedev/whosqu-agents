#!/usr/bin/env bash
# Capacity benchmark for a 2 vCPU / 4 GB VPS. Run the matrix via heavy make bench-capacity.
# BENCH_AGENTS, BENCH_DELAYS (ms), BENCH_ACTIVE_PCTS and BENCH_REPS select cells.
# BENCH_WINDOW and BENCH_GRACE are seconds. BENCH_STARTUP_TIMEOUT is a Go duration.
# BENCH_CELL_TIMEOUT bounds the entire cell including startup and teardown.
# BENCH_PROFILE=1 captures pprof profiles per cell. BENCH_WRITE_DOCS=0 preserves the report.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
agents=${BENCH_AGENTS:-"1 20 50 250 500"}
delays=${BENCH_DELAYS:-"0 800 2500"}
active_pcts=${BENCH_ACTIVE_PCTS:-}
reps=${BENCH_REPS:-3}
window=${BENCH_WINDOW:-45}
grace=${BENCH_GRACE:-30}
customers=${BENCH_CUSTOMERS:-2}
think=${BENCH_THINK_MS:-5000}
memlimit=${BENCH_GOMEMLIMIT:-256MiB}
startup_timeout=${BENCH_STARTUP_TIMEOUT:-600s}
cell_timeout=${BENCH_CELL_TIMEOUT:-20m}
cpus=${BENCH_CPUS:-0,1}
export GOCACHE=${GOCACHE:-/tmp/whosqu-go-cache}

(( reps > 0 )) || { echo "bench-capacity: BENCH_REPS must be positive" >&2; exit 1; }
command -v systemd-run >/dev/null || { echo "bench-capacity: systemd-run is required" >&2; exit 1; }
command -v taskset >/dev/null || { echo "bench-capacity: taskset is required" >&2; exit 1; }
systemctl --user show-environment >/dev/null || { echo "bench-capacity: a reachable systemd user manager is required" >&2; exit 1; }
taskset -c "$cpus" true

commit=$(git rev-parse --short HEAD)
stamp=$(date -u +%Y%m%dT%H%M%SZ)
out=${BENCH_OUT:-bench/results/$stamp-$commit}
mkdir -p "$out" dist
CGO_ENABLED=0 go build -tags bench -o dist/whosqu-bench ./cmd/whosqu-bench

python3 - "$stamp" "$commit" "$out" "$agents" "$delays" "$active_pcts" "$reps" "$window" "$grace" "$customers" "$think" "$memlimit" "$startup_timeout" "$cell_timeout" "$cpus" <<'PY'
import json
import os
import subprocess
import sys

date, commit, out, agents, delays, pcts, reps, window, grace, customers, think, memory, startup, cell, cpus = sys.argv[1:]
with open("/proc/meminfo") as f:
    mem = int(f.readline().split()[1]) / 1048576
cpu = subprocess.check_output(["lscpu"], text=True)
with open(os.path.join(out, "meta.json"), "w") as f:
    json.dump(dict(date_utc=date, commit=commit, go=subprocess.check_output(["go", "env", "GOVERSION"], text=True).strip(),
                   cpu=next((line.split(":", 1)[1].strip() for line in cpu.splitlines() if line.startswith("Model name:")), ""),
                   host_cores=os.cpu_count(), host_mem_gb=round(mem, 1), kernel=os.uname().release, cpus=cpus,
                   agents=agents, delays_ms=delays, active_pcts=pcts or "5 10 25 100 for 500 agents, 100 otherwise",
                   repetitions=int(reps), window_s=int(window), grace_s=int(grace), customers_per_agent=int(customers),
                   think_ms=int(think), gomemlimit=memory, startup_timeout=startup, cell_timeout=cell,
                   llm_slots=os.getenv("WHOSQU_LLM_SLOTS"), agent_idle=os.getenv("WHOSQU_AGENT_IDLE"),
                   max_open_tenant_dbs=os.getenv("WHOSQU_MAX_OPEN_TENANT_DBS")), f, indent=2)
PY

unit=
run_tmp=
scope_pid=
cleanup_cell() {
	if [[ -n $scope_pid ]]; then
		kill "$scope_pid" 2>/dev/null || true
		wait "$scope_pid" 2>/dev/null || true
	fi
	if [[ -n $unit ]]; then
		# The launcher can exit while a descendant is still running.
		timeout 8s systemctl --user stop "$unit" >/dev/null 2>&1 ||
			timeout 5s systemctl --user kill --kill-whom=all --signal=SIGKILL "$unit" >/dev/null 2>&1 || true
	fi
	if [[ -n $run_tmp ]]; then
		rm -rf -- "$run_tmp"
	fi
	unit= scope_pid= run_tmp=
}
trap cleanup_cell EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

for n in $agents; do
	pcts=$active_pcts
	if [[ -z $pcts ]]; then
		pcts=100
		[[ $n != 500 ]] || pcts="5 10 25 100"
	fi
	for pct in $pcts; do
		for d in $delays; do
			for ((rep=1; rep<=reps; rep++)); do
				base=$out/agents$n-active$pct-delay$d-rep$rep
				unit=whosqu-bench-$$-$n-$pct-$d-$rep.scope
				run_tmp=$(mktemp -d "${TMPDIR:-/tmp}/whosqu-capacity.XXXXXXXX")
				profile_args=()
				[[ ${BENCH_PROFILE:-0} != 1 ]] || profile_args=(-profile-dir "$base-profiles")
				echo ">> agents=$n active=$pct% provider-delay=${d}ms repetition=$rep/$reps" >&2
				systemd-run --user --scope --unit "$unit" --quiet \
					-p CPUQuota=200% -p MemoryMax=4G -p MemorySwapMax=0 -p KillMode=control-group -p "RuntimeMaxSec=$cell_timeout" \
					env TMPDIR="$run_tmp" GOMEMLIMIT="$memlimit" GOMAXPROCS=2 \
					taskset -c "$cpus" ./dist/whosqu-bench \
					-agents "$n" -active-pct "$pct" -delay-ms "$d" -customers "$customers" -think-ms "$think" \
					-startup-timeout "$startup_timeout" -window "${window}s" -grace "${grace}s" \
					-out "$base.json" "${profile_args[@]}" >"$base.log" 2>&1 &
				scope_pid=$!
				rc=0
				wait "$scope_pid" || rc=$?
				scope_pid=
				cleanup_cell
				if [[ ! -s $base.json ]]; then
					printf '{"agents":%s,"active_pct":%s,"provider_delay_ms":%s,"error":"no result, exit code %s"}\n' "$n" "$pct" "$d" "$rc" >"$base.json"
				fi
			done
		done
	done
done

python3 scripts/bench-capacity-render.py "$out" >"$out/summary.md"
if [[ ${BENCH_WRITE_DOCS:-1} == 1 ]]; then
	cp "$out/summary.md" docs/benchmarks.md
fi
echo "raw results and median summary: $out" >&2
