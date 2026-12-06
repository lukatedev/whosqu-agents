#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."

python3 - <<'PY'
import os
from pathlib import Path
import re
import subprocess
import sys

module = b"github.com/lukatedev/whosqu-agents"
private_labels = (
    b"lu" + b"kate", b"nei" + b"va", b"whosqu-" + b"studio",
    b"mel" + b"any", b"hui" + b"la",
)
owner_label = re.compile(rb"(?i)\b" + b"lu" + b"is" + rb"\b")
blocked_extensions = (
    b"." + b"env", b".age", b".db", b".sqlite", b".sqlite3", b".pem",
    b".key", b".p12", b".pfx", b".identity",
)
credential_patterns = (
    rb"-----BEGIN (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----",
    rb"\b(?:AKIA|ASIA)[A-Z0-9]{16}\b",
    rb"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})\b",
    rb"\b(?:sk-(?:proj-|ant-)?[A-Za-z0-9_-]{32,}|AIza[A-Za-z0-9_-]{35})\b",
    rb"\b(?:xox[baprs]-[A-Za-z0-9-]{20,}|AGE-SECRET-KEY-1[A-Z0-9]{58})\b",
    rb"""(?im)^\s*(?:export\s+)?(?:[\w-]*(?:api[_-]?key|secret|password|access[_-]?token))\s*[:=]\s*["']?[A-Za-z0-9_+/=-]{32,}["']?\s*$""",
    rb"(?i)\b(?:postgres(?:ql)?|mysql|redis|https?)://[^/\s:@]+:[^/\s@]+@",
)
credentials = [re.compile(pattern) for pattern in credential_patterns]
errors = []
listed = subprocess.check_output(["git", "ls-files", "-z", "--cached", "--others", "--exclude-standard"])
paths = set(filter(None, listed.split(b"\0")))

def private_identifier(data):
    return any(label in data.lower() for label in private_labels) or owner_label.search(data)


def forbidden_name(raw):
    base = raw.rsplit(b"/", 1)[-1].lower()
    return (
        any(base.endswith(ext) or ext + b"." in base for ext in blocked_extensions)
        or base.startswith((blocked_extensions[0], b"id_rsa", b"id_ed25519"))
        or base.endswith((b".db-wal", b".db-shm", b".sqlite-wal", b".sqlite-shm"))
        or base in (b"privacy-ledger.jsonl", b"credentials.json")
    )

# A local artifact with a forbidden name fails even if Git ignores it.
for root, dirs, files in os.walk(b"."):
    dirs[:] = [d for d in dirs if d != b".git"]
    for name in dirs + files:
        path = os.path.relpath(os.path.join(root, name), b".")
        if forbidden_name(path):
            errors.append((path, "forbidden data filename"))

for raw in sorted(paths):
    path = Path(os.fsdecode(raw))
    if path.is_symlink():
        errors.append((raw, "symlink in publication inputs"))
        continue
    if not path.exists():
        errors.append((raw, "tracked file absent from worktree"))
        continue
    if forbidden_name(raw):
        continue
    if private_identifier(raw):
        errors.append((raw, "private identifier in filename"))
        continue
    if not path.is_file():
        errors.append((raw, "non-file publication input"))
        continue
    data = path.read_bytes()
    if private_identifier(data.lower().replace(module, b"")):
        errors.append((raw, "private identifier in content"))
    credential_data = data
    if raw.endswith(b"_test.go"):
        # Exact public synthetic URLs used to assert rejection of URL userinfo.
        for example in (b"https://u:" + b"p@x.test", b"https://user:" + b"pass@example.invalid",
                        b"https://user:" + b"pass@lookaside.fbsbx.com/file"):
            credential_data = credential_data.replace(example, b"")
    if any(pattern.search(credential_data) for pattern in credentials):
        errors.append((raw, "credential signature"))
    if data.startswith((b"SQLite format 3\x00", b"age-encryption.org/v1\n")):
        errors.append((raw, "database or encrypted vault content"))

if b"whatsmeow" in Path("go.mod").read_bytes().lower():
    errors.append((b"go.mod", "bridge dependency in core module"))
for raw, reason in sorted(set(errors)):
    # Never print matched content or private identifiers.
    label = os.fsdecode(raw)
    if private_identifier(raw):
        label = "[private path]"
    print(f"verify-scrub: {reason} in {label!r}", file=sys.stderr)
if errors:
    sys.exit(1)
print("verify-scrub: publication files passed")
PY

export GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local
dependencies=$(go list -deps ./...)
if [[ ${dependencies,,} == *whatsmeow* ]]; then
    echo "verify-scrub: bridge dependency in core dependency graph" >&2
    exit 1
fi

# The vuln target covers the online check. An explicit database enables the offline check.
if [[ ! -v GOVULNDB ]]; then
    echo "verify-scrub: vulnerability check covered by the vuln target"
    exit 0
fi
if [[ $GOVULNDB != file:///* || ! -d ${GOVULNDB#file://} ]]; then
    echo "verify-scrub: set GOVULNDB to a local file:// vulnerability database" >&2
    exit 1
fi
if command -v govulncheck >/dev/null; then
    govulncheck ./...
else
    go run golang.org/x/vuln/cmd/govulncheck@v1.10.0 ./...
fi
