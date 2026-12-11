# Dependencies

Verified against the module cache with Go 1.27.4, `CGO_ENABLED=0`, linux/amd64 and linux/arm64. Add a module to `go.mod` only at the version listed here.

## Go modules (root `github.com/lukatedev/whosqu-agents`)

`google.golang.org/genai` is intentionally excluded (LLM providers use plain `net/http`). WhatsApp Web protocol support lives in the isolated `cmd/whosqu-wa-bridge` submodule rather than the root module.

| Module | Version | Licence | Why |
|---|---|---|---|
| `modernc.org/sqlite` (+ `/vec`) | v1.63.0 | BSD-3-Clause; SQLite public domain; sqlite-vec MIT | Storage, FTS5, vector search without CGO |
| `modernc.org/libc` | v1.80.1 (pinned by the driver) | BSD-3-Clause | Required exact match |
| `github.com/mdp/qrterminal/v3` | v3.2.1 | MIT | Pairing QR code rendering in the CLI |
| `rsc.io/qr` | v0.2.0 | BSD-3-Clause | PNG QR code drawn server-side by the panel for WhatsApp linked-device pairing (no JavaScript); also required by qrterminal |
| `github.com/modelcontextprotocol/go-sdk` | v1.8.0 | Apache-2.0 / MIT (in transition) | MCP client; negotiated protocol 2026-07-28 in memory |
| `github.com/google/jsonschema-go` | v0.4.3 (the version the MCP SDK requires) | MIT | Tool argument and template schema validation |
| `github.com/robfig/cron/v3` | v3.0.1 (2020) | MIT | Cron expression parser only |
| `golang.org/x/time` | v0.16.0 | BSD-3-Clause | Rate limiting |
| `filippo.io/age` | v1.3.2 | BSD-3-Clause | Per-tenant secret vault |
| `code.dny.dev/ssrf` | v0.3.0 | MIT | SSRF guard for outbound fetches and HTTP MCP |
| `go.yaml.in/yaml/v3` | v3.0.6 | MIT and Apache-2.0 | Configuration and YAML templates |
| `golang.org/x/net` | v0.62.0 (raised by minimum version selection) | BSD-3-Clause | HTML tokenizer and charset detection for `web_fetch` |
| `golang.org/x/sys` | v0.50.0 (already required indirectly; now imported directly) | BSD-3-Clause | `unix.Openat` with `O_NOFOLLOW` for the knowledge-base directory walk in `internal/rag` |
| `mvdan.cc/sh/v3` | v3.15.0 | BSD-3-Clause | AST shell parsing for PolicySpec exec rules |

Other linked indirect modules carry Apache-2.0, MIT, BSD or ISC-style licences (checked from each LICENSE file).

## Python brain (`brain/pyproject.toml`, locked in `brain/uv.lock`)

Python 3.11 or newer. The brain has one third-party runtime dependency. Everything else (HTTP server, ZIP/XML, CSV, HTML, JSON, chunking, HMAC) is the standard library.

| Package | Version | Licence | Why |
|---|---|---|---|
| `pypdf` | 7.2.0 (the version the live engine locks; sdist SHA-256 `b2c637b6…`) | BSD-3-Clause | PDF text extraction. Pure Python, no native code. Imported only by the sandboxed parser worker, which gets the package directory mounted read-only; without bubblewrap or without the package the PDF route fails closed |
| `pytest` (dev group) | locked | MIT | Brain tests |
| `ruff` (dev group) | 0.17.6 | MIT | `make py-lint` (lint and format check) |

Not approved: `markitdown` (large dependency tree). Office documents stay on the stdlib parsers for `.docx`, `.xlsx` and `.pptx`; legacy `.doc`, `.xls` and `.ppt` are not supported and documents that relied on them must be re-ingested from another format.

## System tools

| Tool | Binary | Licence | Probe | Why |
|---|---|---|---|---|
| `bubblewrap` | `bwrap` | LGPL-2.0-or-later | `bwrap --ro-bind / / true` | Unprivileged sandbox for stdio MCP subprocesses and Python document parsers (fail closed if unavailable) |

## Security checks

- `govulncheck` v1.10.0: verify zero reachable vulnerabilities for linux/amd64 and linux/arm64.
- MCP go-sdk: the four high advisories published in 2026 are fixed in 1.4.1 or earlier.
- `age`: GHSA-32gq-x56h-299c is fixed in 1.2.1.

## Notes

- `go mod tidy` is owned by R0 and the orchestrator. Later packages may only import modules already listed in `go.mod` and must not prune `require` entries (a package-local tidy would drop modules other packages still need).
- `cron`: use `ParseStandard` with `CRON_TZ=`; import `time/tzdata` if the host may lack zone data.
- `ssrf`: attach `Guardian.Safe` to `net.Dialer.Control`. Defaults allow only ports 80 and 443; loopback, private, link-local, CGNAT and IPv4-mapped loopback are blocked.
- `bubblewrap`: if `bwrap --ro-bind / / true` fails on the host kernel (for example due to restricted user namespaces), stdio MCP and parser routes must remain switched OFF rather than running unisolated.

## External artifacts

| Artifact | Version | Licence |
|---|---|---|
| llama.cpp `llama-server` | b12774 (stable v1.1.0) | MIT |
| `ggml-org/embeddinggemma-2-GGUF` Q8_0 | 6ea3e3a3 | Apache-2.0 |
| `nomic-ai/nomic-embed-text-v2-moe-GGUF` Q8_0 | ffbcf4c9 | Apache-2.0 |
| SearXNG (unmodified upstream container) | Digest pinned in deploy config | AGPL-3.0 |
