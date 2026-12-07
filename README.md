<div align="center">
  <picture>
    <source
      media="(prefers-color-scheme: dark)"
      srcset="docs/assets/logo-dark.svg"
    >
    <img
      src="docs/assets/logo.svg"
      alt="whosqu agents"
      width="320"
    >
  </picture>

  <p>
    <strong>
      A self-hosted, multi-tenant AI agent engine for customer chat:
      <br>
      one small Go daemon, many isolated agents, deny-by-default tools.
    </strong>
  </p>

  <p>
    whosqu agents runs many business agents (one per tenant) on a single cheap server.
    Each agent answers customers on a chat channel in their language, uses only
    the tools its profile allows, keeps its own encrypted data, and hands
    the conversation to a person when it should.
  </p>
</div>
## Features

- **Multi-tenant by construction.** One SQLite database, one age-encrypted secret vault and one confined file tree per agent. Identity always comes from the invocation, never from model output.
- **Trust lattice and deny-by-default tools.** Five trust tiers (untrusted, customer, staff, owner, system), a per-profile tool allowlist, tool definitions immutable per turn, fail-closed on anything unknown.
- **Rule-of-Two taint tracking and human approval.** Content from the web, documents, MCP servers or forwarded messages taints the turn; risky tools then need a human approval bound to the full origin (tenant, profile, chat, principal).
- **Budgets and rate limits.** Reserve-then-settle budgets per agent, plans, per-sender and per-tenant rate limits.
- **Knowledge base and memory.** Per-agent documents with full-text and vector search, price guard against invented prices, reviewed long-term memory.
- **Channels.** WhatsApp (linked-device bridge and Cloud API) and a web relay, behind one `Channel` interface.
- **Providers.** Gemini, Anthropic, OpenAI (chat completions), OpenAI Responses and OpenCode Go, plain `net/http`, no vendor SDKs.
- **Human handoff, consent and data-subject rights.** Handoff to a person, consent notice, opt-out, export and erasure (Colombian Ley 1581), recorded in a ledger that survives restoring an older backup.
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

Alternatively point `WHOSQU_ENV_FILE` at a 0600 `KEY=VALUE` file (`GEMINI_API_KEY` or `GOOGLE_API_KEY`) as a read-only fallback. Details and lookup order: [`docs/operator-secrets.md`](docs/operator-secrets.md).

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
| Health and installation checks | `whosqu doctor [--security]`, `whosqu health [AGENT]`, `whosqu status` |
| Agents | `whosqu agent create\|list\|reload\|pause\|resume\|delete\|check ...` |
| Admin tokens | `whosqu token create NAME [--role studio\|lead\|client] [--agent ID]`, `token list`, `token revoke` |
| Ask an agent offline | `whosqu ask AGENT --profile P [--sender S] MESSAGE` |
| Pre-deploy conversation gate | `whosqu fleet test [--agent ID] [--suite DIR] [--budget USD] [--pace DUR] [--concurrency N] [--json]` |
| Knowledge base | `whosqu kb add AGENT COLLECTION FILE`, `kb ingest`, `kb list` |
| Memory, contacts, handoff, media | `whosqu memory ...`, `contact ...`, `handoff ...`, `media ...` |
| Usage and logs | `whosqu usage`, `whosqu logs`, `whosqu report` |
| Upgrade a legacy home | `whosqu migrate v1 --src DIR [--dry-run]` |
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

Measured on a laptop-class CPU (AMD Ryzen 5 7520U) confined to a small VPS profile (2 CPUs via `taskset` and `CPUQuota=200%`, `MemoryMax=4G`, no swap), with a fake model provider, in-process fake channel and no brain. Two concurrent synthetic customers per agent, `GOMEMLIMIT=256MiB` as in the systemd unit. Selected rows (full table, method and caveats in [`docs/benchmarks.md`](docs/benchmarks.md)):

| Agents | Model latency | Startup | Peak RSS | Throughput | Turn latency p50 / p95 |
|---:|---:|---:|---:|---:|---:|
| 1 | 800 ms | 0.05 s | 32 MB | 0.3 msg/s | 1.6 s / 1.6 s |
| 20 | 800 ms | 0.65 s | 66 MB | 6.4 msg/s | 1.6 s / 1.6 s |
| 50 | 0 ms (engine only) | 1.9 s | 116 MB | 19.7 msg/s | 34 ms / 114 ms |
| 50 | 800 ms | 2.0 s | 122 MB | 16.2 msg/s | 1.6 s / 1.7 s |
| 250 | 800 ms | 80 s | 534 MB | 37 msg/s (saturated) | 9.8 s / 15.7 s |
| 500 | any | not ready after 10 min | 450 to 470 MB | n/a | n/a |

Takeaways: no run was OOM-killed (memory stays under 1 GB); engine overhead is tens of milliseconds up to 50 agents, so the model provider dominates latency; at 250 agents the engine saturates the two CPUs, and at 500 agents startup does not finish in 10 minutes. Treat tens of agents per small VPS as the supported size until this is improved. Re-run with `heavy make bench-capacity` (about 50 minutes).

## Templates

Twelve community templates (Colombian Spanish, generic and synthetic, every business fact is a placeholder): `barberia`, `cafeteria`, `distribuidora-pedidos`, `gimnasio`, `hotel`, `mesa-atencion`, `muebleria`, `restaurante`, `salon-belleza`, `shop-general`, `veterinaria`, `zapateria`. Add one with the `add-template` skill in `.claude/skills/`.

## Contributing

Read [`CONTRIBUTING.md`](CONTRIBUTING.md) and [`CLAUDE.md`](CLAUDE.md). The recipes in [`.claude/skills/`](.claude/skills) (`contribute`, `add-provider`, `add-channel`, `add-tool`, `add-template`, `security-review`, `release-check`) are plain Markdown and work with or without an AI assistant. Before opening a PR run `make predeploy` and `scripts/verify-scrub.sh`.

## License

[GNU AGPL-3.0](LICENSE).
