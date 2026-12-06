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
owner_label = re.compile(rb"(?i)(?<![A-Za-z])" + b"lu" + b"is" + rb"(?![A-Za-z])")
blocked_extensions = (
    b"." + b"env", b".age", b".db", b".sqlite", b".sqlite3", b".pem",
    b".key", b".p12", b".pfx", b".identity",
)
sqlite_sidecars = (
    b".db-wal", b".db-shm", b".db-journal",
    b".sqlite-wal", b".sqlite-shm", b".sqlite-journal",
    b".sqlite3-wal", b".sqlite3-shm", b".sqlite3-journal",
)
credential_patterns = (
    rb"-----BEGIN (?:(?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY|PGP PRIVATE KEY BLOCK)-----",
    rb"\b(?:AKIA|ASIA)[A-Z0-9]{16}\b",
    rb"\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})\b",
    rb"(?<![A-Za-z0-9_-])(?:sk-(?:proj-|ant-)?[A-Za-z0-9_-]{32,}|AIza[A-Za-z0-9_-]{35})(?![A-Za-z0-9_-])",
    rb"(?<![A-Za-z0-9_-])(?:xox[baprs]-[A-Za-z0-9-]{20,}|AGE-SECRET-KEY-1[A-Z0-9]{58})(?![A-Za-z0-9_-])",
    rb"""(?i)(?:["'`]?[\w-]*(?:api[_-]?key|master[_-]?key|private[_-]?key|secret|password|passwd|token)["'`]?)\s*(?::=|:|=)\s*["'`]?[A-Za-z0-9_+/=-]{32,}["'`]?(?![A-Za-z0-9_+/=-])""",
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
        or base.endswith(sqlite_sidecars)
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

dependencies=$(GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local go list -deps ./...)
if [[ ${dependencies,,} == *whatsmeow* ]]; then
    echo "verify-scrub: bridge dependency in core dependency graph" >&2
    exit 1
fi

if [[ ${WHOSQU_SCRUB_VULN_DONE:-} == 1 ]]; then
    echo "verify-scrub: vulnerability check already completed by caller"
    exit 0
fi

if [[ -v GOVULNDB ]]; then
    if [[ $GOVULNDB == file://* ]]; then
        if [[ $GOVULNDB != file:///* || ! -d ${GOVULNDB#file://} ]]; then
            echo "verify-scrub: GOVULNDB file:// path must be an existing local directory" >&2
            exit 1
        fi
    elif [[ $GOVULNDB != https://* ]]; then
        echo "verify-scrub: set GOVULNDB to a local file:/// directory or https:// URL" >&2
        exit 1
    fi
fi

if command -v govulncheck >/dev/null 2>&1; then
    govulncheck ./...
else
    go run "${GOVULNCHECK:-golang.org/x/vuln/cmd/govulncheck@v1.10.0}" ./...
fi
