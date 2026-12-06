---
name: security-review
description: Review a whosqu-agents change against the 28 security tests and invariants. Use for any change touching trust, tools, channels, storage, secrets, admin or outbound paths.
---

# Security review

The matrix is `securityChecks` in `e2e/security_gate_test.go`; run it with `scripts/security-gate.sh`. Map the change to the checks, then confirm each still passes and add a negative control.

| Area | Checks (number: test) |
|---|---|
| Secrets and tenant isolation | 1 vault isolation, 2 webrelay binds tenant, 3 path confinement, 4-5 cloudapi webhook and upload, 6 brain auth, 8 store backup 0600 |
| Memory and history | 9 history per principal, 10-12 memory decide/visible/delete, 13 RAG import trust |
| Outbound files | 14 send_file confinement and no existence oracle |
| Trust and taint | 15 profile trust ceiling, 16-17 taint and untrusted memory, 18-19 loop taint and HITL, 21 subagent copy guard, 22 tool defs immutable |
| HITL | 20 group approval rejected, origin bound |
| Admin and panel | 23 scoped admin, 24 panel traversal and tokens |
| Budgets and limits | 25 quota and budget, 26 noisy tenant |
| Audit and privacy | 27 mandatory redactor, 28 Ley 1581 complete erasure |
| External edition | 7 isolation check (runs when `WHOSQU_EDITION_ROOT` is set) |

Checklist:
- Identity from invocation only; tenant and profile checked on every read and write.
- New tool or channel has Effect, MinTrust, tenant binding, and tainted-turn HITL (see `add-tool`, `add-channel`).
- No new path to the filesystem or network outside the outbound guard, SSRF guard or bwrap sandbox.
- Errors, logs, audit and prompts carry no secrets; the redactor is applied.
- Unknown or invalid input denies; zero values stay fail-closed.
- Erasure and opt-out cover any new table or file (`internal/admin`, `internal/ledger`).
- No test deleted, skipped or weakened. Negative control: remove the guard, see the named test fail, restore it.
