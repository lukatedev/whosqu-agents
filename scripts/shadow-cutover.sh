#!/usr/bin/env bash
set -euo pipefail
exec /usr/bin/python3 -I -B "$(dirname -- "${BASH_SOURCE[0]}")/shadow-home.py" cutover "$@"
