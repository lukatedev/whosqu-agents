#!/usr/bin/env bash
set -euo pipefail
if [[ $# -gt 1 ]]; then
    echo "usage: $0 [private-edition-checkout]" >&2
    exit 2
fi
if [[ $# == 1 ]]; then
    export WHOSQU_EDITION_ROOT
    WHOSQU_EDITION_ROOT=$(realpath -e -- "$1")
fi
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
export GOCACHE=/tmp/whosqu-go-cache CGO_ENABLED=1 GOPROXY=off GOSUMDB=off GOTOOLCHAIN=local
report=$(mktemp /tmp/whosqu-security.XXXXXXXX)
trap 'rm -f -- "$report"' EXIT
go test -race -count=1 -v -tags e2e -run '^TestSecurityGate_EndToEnd28Matrix$' ./e2e/... | tee "$report"
awk '
    $2 ~ /^[0-9][0-9]$/ && $3 == "PASS" { passes[$2]++ }
    END {
        for (i = 1; i <= 28; i++) {
            number = sprintf("%02d", i)
            if (passes[number] != 1) {
                print number " MISSING unique passing evidence"
                failed = 1
            }
        }
        exit failed
    }' "$report"
