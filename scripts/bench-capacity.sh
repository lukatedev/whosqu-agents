#!/usr/bin/env bash
# Capacity benchmark: runs the engine (fake model, fake channel, temp home) confined
# like a small VPS and writes raw JSON under bench/results/ and docs/benchmarks.md.
#
#   heavy make bench-capacity          # full matrix (about 20 minutes)
#   BENCH_AGENTS="1 20" BENCH_DELAYS="0" BENCH_WINDOW=10 scripts/bench-capacity.sh   # quick try
#
# Confinement: systemd-run --user --scope -p CPUQuota=200% -p MemoryMax=4G
# -p MemorySwapMax=0, plus taskset -c 0,1. No network, no real model, no real home.
# Env: BENCH_AGENTS, BENCH_DELAYS (ms), BENCH_WINDOW (s), BENCH_GRACE (s),
#      BENCH_STARTUP_TIMEOUT (default 600s), BENCH_CUSTOMERS, BENCH_THINK_MS, BENCH_GOMEMLIMIT (default 256MiB, as deploy/whosqud.service).
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
agents=${BENCH_AGENTS:-"1 20 50 250 500"}
delays=${BENCH_DELAYS:-"0 800 2500"}
window=${BENCH_WINDOW:-45}
grace=${BENCH_GRACE:-30}
customers=${BENCH_CUSTOMERS:-2}
think=${BENCH_THINK_MS:-5000}
memlimit=${BENCH_GOMEMLIMIT:-256MiB}
export GOCACHE=${GOCACHE:-/tmp/whosqu-go-cache}

command -v systemd-run >/dev/null || { echo "bench-capacity: systemd-run is required" >&2; exit 1; }
command -v taskset >/dev/null || { echo "bench-capacity: taskset is required" >&2; exit 1; }

commit=$(git rev-parse --short HEAD)
stamp=$(date -u +%Y%m%dT%H%M%SZ)
out=bench/results/$stamp-$commit
mkdir -p "$out" dist

CGO_ENABLED=0 go build -tags bench -ldflags="-s -w" -o dist/whosqu-bench ./cmd/whosqu-bench

cat >"$out/meta.json" <<EOF
{"date_utc":"$stamp","commit":"$commit","go":"$(go env GOVERSION)","cpu":"$(lscpu | sed -n 's/^Model name:[[:space:]]*//p' | head -1)","host_cores":$(nproc),"host_mem_gb":$(awk '/^MemTotal:/{printf "%.1f", $2/1048576}' /proc/meminfo),"kernel":"$(uname -r)","window_s":$window,"customers_per_agent":$customers,"think_ms":$think,"gomemlimit":"$memlimit","command":"BENCH_AGENTS=\"$agents\" BENCH_DELAYS=\"$delays\" BENCH_WINDOW=$window BENCH_GRACE=$grace scripts/bench-capacity.sh"}
EOF

for n in $agents; do
	for d in $delays; do
		f=$out/agents$n-delay$d.json
		echo ">> agents=$n provider-delay=${d}ms" >&2
		set +e
		GOMEMLIMIT=$memlimit systemd-run --user --scope --quiet \
			-p CPUQuota=200% -p MemoryMax=4G -p MemorySwapMax=0 \
			taskset -c 0,1 ./dist/whosqu-bench -agents "$n" -delay-ms "$d" -customers "$customers" \
			-think-ms "$think" -startup-timeout "${BENCH_STARTUP_TIMEOUT:-600s}" -window "${window}s" -grace "${grace}s" -out "$f" >"$out/agents$n-delay$d.log" 2>&1
		rc=$?
		set -e
		if [ ! -s "$f" ]; then
			# No result file: the process died (exit 137 = SIGKILL, the cgroup OOM killer under MemoryMax=4G).
			printf '{"agents":%s,"provider_delay_ms":%s,"error":"no result, exit code %s (137 = killed, probably OOM at MemoryMax=4G)"}\n' "$n" "$d" "$rc" >"$f"
		fi
	done
done

python3 scripts/bench-capacity-render.py "$out" >docs/benchmarks.md
echo "raw results: $out; table: docs/benchmarks.md" >&2
