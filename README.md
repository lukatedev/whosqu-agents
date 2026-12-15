<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="docs/assets/logo-dark.svg">
    <img alt="whosqu agents" src="docs/assets/logo.svg" width="320">
  </picture>
</p>

<p align="center"><strong>A self-hosted, multi-tenant AI agent engine for customer chat: one small Go daemon, many isolated agents, deny-by-default tools.</strong></p>

<p align="center">whosqu agents runs many business agents (one per tenant) on a single cheap server. Each agent answers customers on a chat channel in their language, uses only the tools its profile allows, keeps its own encrypted data, and hands the conversation to a person when it should.</p>

## Features

- **Multi-tenant by construction.** One SQLite database, one age-encrypted secret vault and one confined file tree per agent. Identity always comes from the invocation, never from model output.
- **Trust lattice and deny-by-default tools.** Five trust tiers (untrusted, customer, staff, owner, system), a per-profile tool allowlist, tool definitions immutable per turn, fail-closed on anything unknown.
- **Rule-of-Two taint tracking and human approval.** Content from the web, documents, MCP servers or forwarded messages taints the turn; risky tools then need a human approval bound to the full origin (tenant, profile, chat, principal).
- **Budgets and rate limits.** Reserve-then-settle budgets per agent, plans, per-sender and per-tenant rate limits.
- **Knowledge base and memory.** Per-agent documents with full-text and vector search, price guard against invented prices, reviewed long-term memory.
- **Channels.** WhatsApp (linked-device bridge and Cloud API) and a web relay, behind one `Channel` interface.
- **Providers.** Gemini, Anthropic, OpenAI (chat completions), OpenAI Responses and OpenCode Go, plain `net/http`, no vendor SDKs.
- **Human handoff, consent and data-subject rights.** Handoff to a person, consent notice, opt-out, export and erasure (Colombian Ley 1581), recorded in a ledger that survives restoring an older backup.
- **Scales by activation.** Tenants start on their first message and are evicted when idle, so hundreds of registered agents cost almost nothing until they are used.
- **Operations.** Loopback admin API with scoped tokens, a control panel, hash-chained audit log, doctor and security checks, a pre-deploy conversation gate (`fleet test`), an offline upgrader from the legacy engine.
- **Community templates.** Twelve data-only business templates (see [Templates](#templates)).

## Architecture

```
 customer chat ──► channel adapter ──► router ──► session ──► turn loop ──► gateway ──► LLM provider
 (WhatsApp, web)   (fake, cloudapi,     trust &     history    prompt,       budget,      (Gemini, Anthropic,
                    wa-bridge, relay)   profile                tools, HITL   rate limits   OpenAI, ...)
                          ▲                                        │
                          └────────────── outbox ◄─────────────────┘
   per tenant: agent.db (SQLite) · secrets.age · files/ · profiles/<p>/persona.md, rules.md
   shared: engine.db · loopback admin API · control panel · optional Python brain over a Unix socket
```

Stack:

- **Go 1.27**, static binaries (`CGO_ENABLED=0`) for linux/amd64 and linux/arm64.
- **SQLite** through `modernc.org/sqlite` (pure Go, FTS5 and vector search, no CGO).
- **age** (`filippo.io/age`) for per-tenant secret vaults, keyed by a master key.
- **bubblewrap** (`bwrap`) sandbox for stdio MCP helpers and document parsers. If it is unavailable those routes stay off rather than running unisolated.
- **WhatsApp bridge**: `cmd/whosqu-wa-bridge`, a separate Go module and process that speaks to the engine over a Unix socket.
- **Python brain** (`brain/`, uv-locked, Python 3.11 or newer): a stateless helper for document parsing and embeddings. Embeddings use a pinned `llama-server` (llama.cpp) with local GGUF models. The protocol is in `brain/PROTOCOL.md`.

The package map and the contract-freeze rules are in [`CLAUDE.md`](CLAUDE.md).

## Requirements

- Linux (amd64 or arm64).
- Go 1.27 to build from source.
- `bubblewrap` for MCP helpers and document parsing (`bwrap --ro-bind / / true` must succeed).
- Optional, for the knowledge-base brain: [uv](https://docs.astral.sh/uv/) and a `llama-server` build with the embedding models (see [`docs/dependencies.md`](docs/dependencies.md)).
- A model provider key (for example Gemini).

## Releases & Installation

> [!WARNING]
> **Do not compile from `main` for regular use.** All active work happens directly on `main`, so `main` always contains unfinished or experimental changes that may break.
>
> **Use [GitHub Releases](https://github.com/lukatedev/whosqu-agents/releases)** for approved builds marked safe for use:
> - **Precompiled packages** (recommended): ready-to-install packages for **Arch Linux** (`.pkg.tar.zst`), **Debian / Ubuntu** (`.deb`), and **Fedora / RHEL** (`.rpm`), plus `SHA256SUMS.txt`.
> - **Compile from source**: if you want to build from source, download the **`whosqu-agents-<version>-src.tar.gz`** attached to the release instead of cloning `main`.
>
> We do not use separate pre-releases; each GitHub Release is an approved milestone as we iterate toward a stable `1.0.0`. See [`docs/releases.md`](docs/releases.md) for install commands and checksum verification. For the combined engine and SuperDash package, see [`docs/desktop-package.md`](docs/desktop-package.md).

## Setup

Build:

```sh
make build          # writes dist/whosqu
make release        # static linux/amd64 and linux/arm64 builds under dist/
```

Install and create a home. The home is `WHOSQU_HOME` (default `~/.local/share/whosqu-agents`) or `--home DIR`:

```sh
sudo install -m 0755 dist/whosqu /usr/local/bin/whosqu
export WHOSQU_HOME=/var/lib/whosqu-agents
```

Master key (64 hex characters, mode 0600, kept outside the home):

```sh
sudo install -d -m 0700 /etc/whosqu-agents
head -c 32 /dev/urandom | od -An -tx1 | tr -d ' \n' | sudo tee /etc/whosqu-agents/master.key >/dev/null
sudo chmod 0600 /etc/whosqu-agents/master.key
export WHOSQU_MASTER_KEY_FILE=/etc/whosqu-agents/master.key
```

### Operator secrets

Provider keys that belong to the operator are stored in the vault, value from stdin only:

```sh
whosqu secret set-operator OPERATOR_GEMINI     # type or pipe the value
whosqu secret list-operator                    # names only
```

Alternatively point `WHOSQU_ENV_FILE` at a 0600 `KEY=VALUE` file (`GEMINI_API_KEY` or `GOOGLE_API_KEY`) as a read-only fallback. Details and lookup order: [`docs/operator-secrets.md`](docs/operator-secrets.md). Per-profile tool restrictions (path jail, exec guard, egress, quotas) are documented in [`docs/policy-spec.md`](docs/policy-spec.md).

### First agent from a community template

```sh
whosqu template list                                   # ids of the embedded community templates
whosqu agent create my-shop --name "My shop" --timezone America/Bogota --plan starter
```

A template is a data bundle under `templates/community/<id>/`: `template.yaml` (required business facts, tools, limits, consent), `profiles/customer/persona.md` and `rules.md`, `knowledge/*.md`, a consent notice and synthetic evals. To use `shop-general`, copy its persona and rules into `$WHOSQU_HOME/agents/my-shop/profiles/customer/`, replace every `{{fact:key}}` placeholder with your real business data, and list the tools, channels and models the profile may use in `agent.yaml` (the sample in `e2e/harness_test.go` shows a minimal one). Then:

```sh
whosqu agent check my-shop                             # validates agent.yaml and runtime.yaml
whosqu doctor                                          # installation health
whosqu ask my-shop --profile customer "Hola, ¿qué horario tienen?"
```

Templates ship paused with handoff enabled and a draft consent text; the business must review its own notice before serving real customers.

## Operating it

Commands (`whosqu help` prints the full list; admin commands use `WHOSQU_ADMIN_TOKEN` against the loopback admin API, default `http://127.0.0.1:7878`):

| Task | Command |
|---|---|
| Run the daemon (admin API and optional panel) | `whosqu run [--admin ADDR\|off] [--panel ADDR\|off] [--allow-channel-errors]` |
| Health and installation checks | `whosqu doctor [--security]`, `whosqu health [AGENT]` (reports `brain_state`: running, starting, idle, failed, stopped or unconfigured; the brain starts lazily, so idle is normal), `whosqu status` |
| Agents | `whosqu agent create\|list\|reload\|pause\|resume\|delete\|check ...` |
| Admin tokens | `whosqu token create NAME [--role studio\|lead\|client] [--agent ID]`, `token list`, `token revoke`. Roles: `studio` (unscoped, or tenant-scoped with `--agent`), `client` (always tenant-scoped, needs `--agent`), `lead` (read-only and strictly global: it cannot be scoped, so `--role lead --agent ID` is rejected). |
| Devices | `whosqu device pair --role studio\|client [--tenant ID] [--scopes a,b]`, `device list [--tenant ID] [--all]`, `device revoke ID`. Client devices require a tenant. |
| Ask an agent | `whosqu ask AGENT --profile P [--sender S] [--json] MESSAGE`. Offline it opens the home directly; with `--admin URL` and `WHOSQU_ADMIN_TOKEN` it goes through the running daemon (needed while `run` holds the home). The result can be `pending_approval` or `handoff`. |
| Pre-deploy conversation gate | `whosqu fleet test [--agent ID] [--suite DIR] [--budget USD] [--pace DUR] [--concurrency N] [--json]`. `--pace` is the minimum time between question starts, `--concurrency` the number of workers (default 1), to stay inside a provider rate limit. With `--admin URL` it runs against the daemon via `WHOSQU_ADMIN_TOKEN`. |
| Knowledge base | `whosqu kb add AGENT COLLECTION FILE`, `kb ingest`, `kb list` |
| Semantic search | `whosqu kb embeddings set --agent AGENT [--dim 768] MODEL` (for example `gemini/gemini-embedding-2`). Saves the model in `runtime.yaml` and embeds existing memories and documents; if the model does not answer, the previous configuration stays. If the engine is running, run `whosqu agent reload AGENT` afterwards. |
| Memory, contacts, handoff, media | `whosqu memory ...`, `contact ...`, `handoff ...`, `media ...` |
| Usage and logs | `whosqu usage`, `whosqu logs`, `whosqu report` |
| Upgrade a legacy home | `whosqu migrate v1 --src DIR [--dry-run] [--plan T=P] [--drop-profile T/P] [--enable-consent T] [--replace-provider OLD=NEW]`. Profiles that use a built-in provider without a `providers` block get an operator-key block automatically. See [`docs/operator-secrets.md`](docs/operator-secrets.md). |
| Backups | `whosqu backup check FILE...` verifies SQLite images; after restoring a home run `whosqu privacy apply` to re-apply erasures and opt-outs |

The control panel is the `--panel ADDR` option of `run` (or `WHOSQU_PANEL_ADDR`); it is off by default.

## Deploying on a VPS

Systemd units are in [`deploy/`](deploy): `whosqud.service` (the daemon, hardened with `ProtectSystem=strict`, `NoNewPrivileges`, a systemd credential for the master key and `GOMEMLIMIT=256MiB`) and `whosqu-wa-bridge.service` (the WhatsApp bridge).

```sh
sudo useradd --system --home /var/lib/whosqu-agents --shell /usr/sbin/nologin whosqu
sudo install -d -o whosqu -g whosqu -m 0700 /var/lib/whosqu-agents
sudo install -m 0755 dist/whosqu dist/whosqu-wa-bridge /usr/local/bin/   # from make release, matching architecture
sudo cp deploy/whosqud.service deploy/whosqu-wa-bridge.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now whosqud.service
```

Requirements on the host: `bubblewrap` installed and unprivileged user namespaces enabled (check with `bwrap --ro-bind / / true`), the master key at `/etc/whosqu-agents/master.key`, and, if you run the knowledge-base brain, the `brain/` directory at `WHOSQU_BRAIN_DIR`. Run `whosqu doctor --security` after deploying.

## Security model

- Fail closed: unknown trust, effect, tool, provider, hook error, missing secret or invalid config denies.
- Tenant isolation: per-tenant database, vault and files; paths are confined with `os.Root` (no symlinks, no `..`); no tenant ever reads another's data.
- Tool trust and taint: tools run only at or above their minimum trust; tainted turns need human approval for external or sensitive effects.
- Secrets never reach logs, errors or prompts; audit goes through a redactor and is hash-chained.
- Outbound: files leave only through confinement; HTTP fetches and HTTP MCP pass an SSRF guard.
- MCP helpers and document parsers run in a bubblewrap sandbox without the host environment.
- A 28-check security matrix (`scripts/security-gate.sh`) must pass before a release.

## Benchmarks

Measured on a laptop-class CPU (AMD Ryzen 5 7520U) confined to a small VPS profile (2 CPUs via `taskset` and `CPUQuota=200%`, `MemoryMax=4G`, no swap, `GOMEMLIMIT=256MiB` as in the systemd unit), with a scripted model provider behind the normal gateway, an in-process fake channel and no brain. Each active tenant has two closed-loop customers. Tenants activate on their first message, so "ready" means the engine accepts traffic with zero tenants active. Selected rows, medians of 3 runs (full table, method and caveats in [`docs/benchmarks.md`](docs/benchmarks.md)):

| Registered | Active | Model latency | Ready | Peak RSS | Replies/s | Warm turn p50 / p95 | Errors |
|---:|---:|---:|---:|---:|---:|---:|---:|
| 1 | 1 | 800 ms | 0.03 s | 32 MiB | 0.3 | 832 ms / 1.6 s | 0 |
| 20 | 20 | 800 ms | 0.03 s | 60 MiB | 6.7 | 879 ms / 1.8 s | 0 |
| 50 | 50 | 800 ms | 0.05 s | 104 MiB | 15.8 | 1.6 s / 3.1 s | 0 |
| 250 | 250 | 800 ms | 0.13 s | 408 MiB | 23.4 | 12.7 s / 22.9 s | 0 |
| 500 | 25 (5%) | 800 ms | 0.25 s | 82 MiB | 8.3 | 827 ms / 2.0 s | 0 |
| 500 | 50 (10%) | 800 ms | 0.24 s | 116 MiB | 15.8 | 1.6 s / 3.3 s | 0 |
| 500 | 125 (25%) | 800 ms | 0.23 s | 233 MiB | 24.7 | 4.0 s / 9.1 s | 0 |
| 500 | 500 (100%) | 800 ms | 0.27 s | 769 MiB | 15.6 | 22.7 s / 49.3 s | 0 |

Takeaways:

- 500 registered agents are ready in about 0.25 s because tenants activate lazily and idle ones are evicted. With 5, 10 and 25% of them active (on demand) there were 0 errors and memory stayed between 80 and 235 MiB.
- Engine overhead is tens of milliseconds per warm turn; the model provider dominates latency.
- The limit is concurrent model calls, not registered agents. All tenants are served through shared LLM slots (see below), so a slow provider caps throughput: with a 2500 ms provider and 250 or 500 agents all active, replies queue past their timeout (425 and 2718 errors in the benchmark). Size the slots and the active set for your provider, not for the registered count.
- Re-run with `heavy make bench-capacity` (about 50 minutes).

### Scaling knobs

| Environment variable | Default | Meaning |
|---|---|---|
| `WHOSQU_LLM_SLOTS` | 16 per Go CPU, capped at 128 | Concurrent model calls shared across all tenants by the gateway. |
| `WHOSQU_MAX_OPEN_TENANT_DBS` | 32 per Go CPU, bounded to 16 to 128 and by the file-descriptor limit | Size of the open tenant database cache. In-use handles can exceed it. |
| `WHOSQU_AGENT_IDLE` | `10m` | Go duration after which an idle tenant runtime is evicted. Queued or in-flight work, scheduled jobs and provider backoff keep it alive. |

`WHOSQU_DEFAULT_EMBEDDINGS=MODEL:DIM` (for example `gemini/gemini-embedding-2:768`) gives every agent without its own `embeddings` block a model for semantic search. Unset, embeddings stay optional per agent.

Tenants are activated lazily on their first inbound message, scheduled job or pending queue item, and evicted after the idle timeout; state stays on disk, so the next message re-activates them. Details in [`docs/perf-notes.md`](docs/perf-notes.md).

## Provider behaviour

- A retryable 429 is retried on the same model (`Retry-After` header, or the Gemini `retryDelay` in the body, else 1 s, 2 s, 4 s; at most 3 retries, never waiting more than 60 s) before the model chain moves on.
- A response cut off by the output limit (`MAX_TOKENS`, common with reasoning models) is retried once with a larger output budget; if it stays truncated the agent sends a safe fallback reply instead of failing the turn.
- A provider that stays rate limited or down surfaces as 429 or 503 from the admin API.

## Templates

Twelve community templates (Colombian Spanish, generic and synthetic, every business fact is a placeholder): `barberia`, `cafeteria`, `distribuidora-pedidos`, `gimnasio`, `hotel`, `mesa-atencion`, `muebleria`, `restaurante`, `salon-belleza`, `shop-general`, `veterinaria`, `zapateria`. Add one with the `add-template` skill in `.claude/skills/`.

## Contributing

Read [`CONTRIBUTING.md`](CONTRIBUTING.md) and [`CLAUDE.md`](CLAUDE.md). The recipes in [`.claude/skills/`](.claude/skills) (`contribute`, `add-provider`, `add-channel`, `add-tool`, `add-template`, `security-review`, `release-check`) are plain Markdown and work with or without an AI assistant. Before opening a PR run `make predeploy` and `scripts/verify-scrub.sh`.

## License

[GNU AGPL-3.0](LICENSE).
