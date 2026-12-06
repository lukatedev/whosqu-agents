#!/usr/bin/env bash
# Starts a private benchmark brain, runs the command given as arguments with
# WHOSQU_BENCH_BRAIN set to its socket, and always stops the brain afterwards.
#
#   scripts/bench-brain.sh go test -run RetrievalBenchmark ./internal/memory
#
# The brain uses the pinned llama.cpp build and the two GGUF models cached under
# ~/.cache/whosqu-agent (the same files as the live deploy; nothing is downloaded
# and the live engine, its socket and its home are never touched). Override the
# paths with WHOSQU_LLAMA_SERVER, WHOSQU_EMBEDDINGGEMMA_MODEL and WHOSQU_NOMIC_MODEL.
#
# Isolation: a fresh 0700 socket directory under TMPDIR, an empty environment (no
# API keys), a fixed TEST-ONLY key on fd 3 (32 ASCII B bytes, the benchKey in
# internal/memory/retrieval_test.go), and llama-server on a Unix socket with --offline.
# The brain and its llama-server child are killed on every exit path.
set -euo pipefail

[ "$#" -gt 0 ] || { echo "usage: $0 command [args...]" >&2; exit 2; }

root=$(cd "$(dirname "$0")/.." && pwd)
cache=${WHOSQU_AGENT_CACHE:-$HOME/.cache/whosqu-agent}
case "$(uname -m)" in
x86_64) arch=x64 ;;
aarch64 | arm64) arch=arm64 ;;
*) echo "bench-brain: unsupported architecture $(uname -m)" >&2; exit 1 ;;
esac
llama=${WHOSQU_LLAMA_SERVER:-$cache/llama/b12774/$arch/llama-b12774/llama-server}
gemma=${WHOSQU_EMBEDDINGGEMMA_MODEL:-$cache/models/embeddinggemma-2/embeddinggemma-2-Q8_0.gguf}
nomic=${WHOSQU_NOMIC_MODEL:-$cache/models/nomic-embed-text-v2-moe/nomic-embed-text-v2-moe.Q8_0.gguf}
for f in "$llama" "$gemma" "$nomic"; do
	[ -f "$f" ] || { echo "bench-brain: missing $f" >&2; exit 1; }
done
[ -x "$llama" ] || { echo "bench-brain: $llama is not executable" >&2; exit 1; }

python=$root/brain/.venv/bin/python
[ -x "$python" ] || python=$(command -v python3)

dir=$(mktemp -d "${TMPDIR:-/tmp}/whosqu-bench-XXXXXX")
chmod 0700 "$dir"
sock=$dir/brain.sock
pid=

stop() {
	trap - EXIT INT TERM
	if [ -n "$pid" ]; then
		kill -TERM -- "-$pid" 2>/dev/null || kill -TERM "$pid" 2>/dev/null || true
		for _ in $(seq 1 50); do
			kill -0 "$pid" 2>/dev/null || break
			sleep 0.1
		done
		kill -KILL -- "-$pid" 2>/dev/null || kill -KILL "$pid" 2>/dev/null || true
		wait "$pid" 2>/dev/null || true
	fi
	rm -rf "$dir"
}
trap stop EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

cd "$root/brain"
# setsid gives the brain its own process group, so the llama-server child dies with it.
setsid env -i PATH=/usr/bin:/bin LANG=C.UTF-8 PYTHONPATH="$root/brain" \
	WHOSQU_LLAMA_SERVER="$llama" WHOSQU_EMBEDDINGGEMMA_MODEL="$gemma" WHOSQU_NOMIC_MODEL="$nomic" \
	"$python" -B -m whosqu_brain.server --socket "$sock" --key-fd 3 --idle-timeout 600 \
	3< <(printf 'B%.0s' $(seq 1 32)) &
pid=$!

for _ in $(seq 1 300); do
	[ -S "$sock" ] && break
	kill -0 "$pid" 2>/dev/null || { echo "bench-brain: the brain exited before listening" >&2; exit 1; }
	sleep 0.1
done
[ -S "$sock" ] || { echo "bench-brain: the brain did not start" >&2; exit 1; }

cd "$root"
status=0
WHOSQU_BENCH_BRAIN=$sock "$@" || status=$?
exit "$status"
