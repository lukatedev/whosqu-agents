# whosqu-agents (AI contributor guide)

Open-source (AGPL-3.0) multi-tenant agent engine: Go core plus a stateless Python brain. Reply to humans in their language; code, comments, commits and docs are English. Skills for common tasks live in `.claude/skills/`; start with `contribute`.

## Architecture map
- `pkg/core`: frozen domain types. Identity, Trust (5-tier lattice), Effect (4 classes), ToolDef, Message, errors.
- `pkg/ext`: frozen extension contracts: Provider, Channel, ChannelFactory, ApprovalGate, hooks, store and secret seams; `pkg/ext/extfake` has fail-closed fakes for tests.
- `pkg/app`: public builder that composes the engine and editions from `ext.Extension` hooks.
- `cmd/whosqu`: daemon and CLI (migrate, doctor, config edit, ops). `cmd/whosqu-wa-bridge`: separate Go module for the WhatsApp linked-device bridge.
- `internal/*`, what each owns:
  - Wiring and runtime: `assemble` (default components, channel/provider registries), `engine` (per-tenant runtimes activated lazily on first inbound work and evicted after `WHOSQU_AGENT_IDLE`, event-driven inbox/outbox pumps, reload, runtime.yaml), `config` (disk layout, agent.yaml, hot reload, path confinement), `bus`, `scheduler`, `agentjob`.
  - Turn pipeline: `router` (message to profile and trust, clamped to the profile ceiling), `session`, `contextmgr` (prompt assembly, taint propagation), `loop` (one turn, tool journal, Rule-of-Two), `policy` (deny-by-default allowlist, trust ceiling), `hooks` (fail-closed 6-stage hooks), `hitl` (origin-bound approvals), `subagent`, `handoff`.
  - Models: `gateway` (+ `gateway/gemini|anthropic|openai|responses|opencodego|httpx|fakellm`, prices, budget reserve/settle, shared LLM slots `WHOSQU_LLM_SLOTS`, 429 retry with Retry-After), `budget`, `plan`, `limits`, `priceguard`, `replyguard`.
  - Tools and knowledge: `tools` (immutable registry, scoping), `tools/builtin` (compiled-in tools), `tools/safehttp`, `mcp` (+ `mcp/sandbox`, bwrap namespaces), `memory`, `rag`, `skills`, `media`, `catmedia`, `ownermedia`.
  - Delivery: `channels` (+ `cloudapi`, `wabridge`, `webrelay`, `fake`), `outbox`, `outbound` (file confinement for sends).
  - Data and ops: `store` (hardened SQLite, embedded migrations), `secrets` (per-tenant age vaults), `audit` (hash-chained), `ledger` (erasure/opt-out record), `admin` (loopback API, RBAC, Ley 1581), `panel` (HTML control panel), `templates`, `fleet` (pre-deploy conversation gate; `--pace`, `--concurrency`, runs via `--admin` with `WHOSQU_ADMIN_TOKEN`), `brainclient` (Unix-socket client of the brain), `migratev1` (offline upgrader from the legacy engine).
- `brain/`: Python brain (protocol in `brain/PROTOCOL.md`, tests in `brain/tests`, uv-locked).
- `e2e/`: build-tagged (`e2e`) end-to-end tests, including the 28-check security gate and the fleet run.
- `templates/community/`: embedded data-only agent templates. `testdata/fleet/`: synthetic fleet agents and templates. `scripts/`: gates (`security-gate.sh`, `verify-scrub.sh`). `docs/dependencies.md`: allowed modules. `docs/benchmarks.md` and `docs/perf-notes.md`: capacity results and scaling knobs (`WHOSQU_LLM_SLOTS`, `WHOSQU_MAX_OPEN_TENANT_DBS`, `WHOSQU_AGENT_IDLE`).

## Contract freeze
`pkg/core` and `pkg/ext` are frozen: do not rename, remove or change the meaning of exported identifiers, fields or zero values. Additive, backward-compatible changes need an issue first and a test in `pkg/core` or `pkg/ext`. Zero values fail closed (TrustUntrusted, EffectExternal); keep it that way.

## Security invariants (never weaken; each has a test)
- Trust lattice: untrusted < customer < staff < owner < system. Effective trust is clamped to the profile ceiling. A tool runs only if `id.EffectiveTrust() >= MinTrust`.
- Taint: content from the web, documents, MCP, guests or forwards taints the turn. A tainted turn needs HITL for `EffectExternal` and `EffectWriteSensitive` tools (Rule-of-Two, `Effect.RequiresApprovalWhenTainted`). Memory proposed on a tainted turn is forced untrusted.
- HITL: approvals are direct-chat only and bound to the full origin (tenant, profile, chat, principal); group approvals are rejected.
- Fail closed: unknown trust, effect, tool, provider, hook error, missing secret or invalid config denies. Tool definitions are immutable per turn.
- Tenant isolation: identity always comes from the invocation, never from tool arguments or model output. Paths are confined (no symlinks, no `..`); one tenant never reads another tenant's DB, vault, files, memory or transcripts.
- Secrets are never logged, echoed, put in errors or prompts. Audit goes through the mandatory redactor.
- Outbound: files leave only through `internal/outbound` confinement; HTTP fetches and HTTP MCP go through the SSRF guard (`tools/safehttp`, `code.dny.dev/ssrf`); no existence oracles.
- Operator secrets: set with `whosqu secret set-operator REF` (stdin only). `WHOSQU_ENV_FILE` is an optional 0600, user-owned, non-symlink KEY=VALUE file; only an allowlist (`GEMINI_API_KEY`/`GOOGLE_API_KEY` -> `OPERATOR_GEMINI`) is a read-only fallback for built-in provider calls and is never exported to child environments (`docs/operator-secrets.md`).
- MCP helpers run in the bwrap sandbox (`internal/mcp/sandbox`); the host environment is not inherited.
- Ley 1581 (Colombia): subject export, complete erasure and opt-out are honoured and recorded in `internal/ledger`, which survives restoring an older snapshot.
- Budgets: reserve-then-settle; owner headroom is reserved; quotas cannot be bypassed.

## Testing rules
- Name tests after the feature or security ID they prove (for example `TestHITL_RejectsGroupApprovalAndBindsFullOrigin`). Write the failing test first.
- Never delete, skip or weaken a test to go green. A failing test is a finding; fix the code.
- Concurrency code needs race tests (`make test-race` uses `-race`).
- Security changes need a negative control: show the test fails when the guard is removed, then restore it.
- Gates: `make predeploy` (fmt-check, vet incl. tags e2e/live/eval, race tests, vuln, py-lint, py-test, build, e2e, fleet-e2e, verify-scrub). `scripts/security-gate.sh` runs the 28-check matrix in `e2e/security_gate_test.go`; every number needs exactly one passing evidence. `make fleet-e2e` runs the fleet conversations. Check 7 needs `WHOSQU_EDITION_ROOT` pointing at a compatible external edition checkout.
- Use only synthetic fixtures. No real customer data, keys or numbers.

## Dependencies
Only modules listed in `docs/dependencies.md`, at the listed versions. LLM providers use plain `net/http` (no vendor SDKs). Do not run `go mod tidy` in a way that prunes required modules; review the `go.mod`/`go.sum` diff by hand. A new dependency needs a docs entry (version, licence, why) in the same PR. The bridge has its own `go.mod`.

## Migrations
SQL migrations in `internal/store/migrations/{engine,agent}` are append-only and numbered contiguously (`NNN_name.sql`). Never edit or renumber a shipped file; add a new one and extend `migrations_test.go`. `migratev1` never drops data silently: anything it cannot carry is reported as skipped or defaulted, and database rows are kept.

## Scrub rule
No private or customer data in the repo: no real names, numbers, keys, databases, vault or env files. Run `scripts/verify-scrub.sh` (part of `make predeploy`) before every PR.

## Commits
Conventional Commits in English (`feat(scope): ...`, `fix`, `test`, `docs`, `refactor`, `chore`), small and focused, body explains why. Keep `gofmt` clean. Do not commit generated binaries (`dist/`).
