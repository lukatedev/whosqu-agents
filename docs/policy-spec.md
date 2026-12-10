# Policy spec (policy.yaml v2)

`agents/<tenant>/profiles/<profile>/policy.yaml` restricts what a profile's tools may do. It can only
narrow: it applies to tools already in the profile allowlist and never widens the allowlist or the
trust ceiling. With no file, a permissive default spec is still evaluated and audited.

## Schema

```yaml
version: 2                  # only supported value
default_decision: allow     # allow | ask_human | deny (tools without a rule)
tools:                      # exact tool name, or "mcp:<server>:*"
  read_file:
    decision: allow
    paths:                  # jail string args to roots (relative to the tenant dir, below files/)
      args: [path]
      roots: [files/public]
  web_fetch:
    egress:
      args: [url]
      allow_hosts: [example.com, "*.example.org"]
      allow_ports: [443]
    quotas:
      max_calls_per_turn: 3
      max_calls_per_hour: 60
      max_cost_micro_usd_per_turn: 50000
  pc_exec:
    decision: ask_human
    exec:
      arg: command          # string argument holding the shell command
      allow:
        git: {deny_flags: [--no-pager]}
        ls: {}
  send_file:
    decision: deny
    reason: files are not sent by this profile
```

## Decisions and reason codes

Decisions: `allow`, `ask_human`, `deny`. Precedence is deny > ask_human > allow. The zero value is
deny. A tainted turn calling an `EffectExternal` or `EffectWriteSensitive` tool is at least
`ask_human` (`taint.requires_hitl`). A tool that executes on the host with no `exec` section is at
least `ask_human`. Every evaluation is written to the hash-chained audit log (tool, args hash,
decision, reason; never raw args).

| Code | Meaning |
| --- | --- |
| `policy.default`, `policy.tool_rule` | decided by `default_decision` or the tool rule |
| `policy.not_allowlisted` | tool outside the profile allowlist |
| `policy.invalid_spec`, `policy.bad_args` | stored spec invalid, or governed argument missing or wrong type |
| `path.outside_root`, `path.forbidden`, `path.symlink` | path jail |
| `egress.host`, `egress.port`, `egress.private`, `egress.scheme` | egress allowlist |
| `exec.*` (`exec.parse`, `exec.construct`, `exec.expansion`, `exec.argv0`, `exec.flag`, `exec.no_rule`) | exec guard |
| `quota.turn`, `quota.hour`, `quota.cost`, `quota.unavailable` | quotas |
| `taint.requires_hitl` | tainted turn needs approval |

## Path jail

Governed args must resolve below one of `roots`: no `..`, no absolute escape, no NUL, no symlink in
any existing component (`path.symlink`). These path components are never reachable
(`path.forbidden`), matched case-insensitively: `.env`, `.env.*`, `id_rsa*`, `id_ed25519*`,
`id_ecdsa*`, `*.pem`, `*.key`, `secrets.age`, `*.age`, `*.db`, `*.db-*`, `*.sqlite*`,
`authorized_keys`, `known_hosts`, `.ssh`. A governed key spelled with different case is denied.

## Exec guard

The command string must be one simple command (no pipes, lists, redirects, substitution or
expansion). The executable must be a bare name listed in `exec.allow`. These are always denied:
shells, interpreters (`python`, `perl`, `node`...), `env`, `xargs`, `sudo`, `ssh`, `sed`, `awk`,
editors, pagers, `eval`, `exec` and similar. Built-in flag denials: `find` (`-exec`, `-delete`...),
`tar` (`--to-command`, `-I`...), `git` (`-c`, `-C`, `--exec-path`..., config-writing and hook
subcommands), `rsync` (`-e`), `zip` (`-T`). Per-binary `deny_flags` add to these; matching also
catches unique long-flag abbreviations, attached `=value` and flags after `--`. Approved argv
runs in a bwrap sandbox with all namespaces unshared, network included.

## Egress

`allow_hosts` (exact or `*.suffix`), `allow_ports`, http/https only. Private, loopback and
link-local targets are denied (`egress.private`) on top of the SSRF guard in `tools/safehttp`.

## Quotas

Enforced by the policy hook (state lives in the agent DB table `policy_tool_calls`, in-memory spend
for cost). Zero means unlimited.
- `max_calls_per_turn`, `max_calls_per_hour`: a call is counted when the policy hook admits it.
  Calls denied by a later hook, by HITL or by a tool failure still count. A (turn, call id) pair
  already admitted is not counted twice (resume or retry). Missing turn or call id denies with
  `quota.unavailable`.
- `max_cost_micro_usd_per_turn`: compares the settled model spend of the current turn, kept in
  memory by the gateway (`budget.TurnSpend`, TTL 2 h, bounded). A turn with no settled spend yet, an
  unknown turn, an external gateway or an evicted entry denies with `quota.cost` (fail closed).
  Estimate-charged calls (usage lost) are not added.

## Redaction scope

Credentials (`RedactSecrets`: provider keys, `wsq_` tokens, bearer tokens) are removed from tool
result `Content` before it reaches the model, and from outbound message `Text` and poll question
and options. Attachments (files, media) and template parameters are not redacted.

## Endpoints

Loopback admin API, role `studio` with no tenant scope:
- `GET /v1/agents/{agent}/profiles/{profile}/policy`: stored spec.
- `PUT /v1/agents/{agent}/profiles/{profile}/policy`: validate, atomic write, reload.
- `POST /v1/agents/{agent}/profiles/{profile}/policy/simulate`: body `{"tool","args","tainted","trust","spec"}`
  (`spec` overrides the stored one). Returns `{"decision","reason","tool_known"}`. It writes nothing
  but an admin audit row. Tool definitions come from the tenant's already-loaded registry
  (builtin, MCP, extensions); simulating never activates an idle tenant, so for an idle tenant or
  an unknown tool `tool_known` is false and the zero definition (external effect) is used, which
  fails closed. Quotas are not simulated.
