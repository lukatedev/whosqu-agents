---
name: add-tool
description: Add a built-in agent tool to whosqu-agents. MinTrust and Effect are mandatory; sensitive tools need HITL. Use for any new tool the model can call.
---

# Add a tool

Code lives in `internal/tools/builtin` (see `define[...]` in `builtin.go`, `outbound.go`, `media.go`). Tools are added in `Tools(d Deps)`, only when their dependencies are present.

1. Fill every `core.ToolDef` field deliberately: `Name`/`Permission` (same string; profiles allowlist by it), `Schema` (closed JSON schema, `additionalProperties: false`), `Timeout`.
2. **Effect is mandatory**; the zero value is `EffectExternal` (most restricted). Choose: `EffectRead` (pure read), `EffectWriteInternal` (idempotent, reversible, internal), `EffectWriteSensitive` (sends files or messages, escalations), `EffectExternal` (external IO, destructive, cross-agent). Tainted turns need HITL for the last two.
3. **MinTrust is mandatory**: the lowest tier that may call it. Default to the highest sensible tier, not `TrustUntrusted`. Owner-only actions use `TrustOwner`; use `AlwaysApprove: true` for actions that must always be confirmed.
4. Decide `AllowInSubagent` and `AllowInJob` explicitly (default false). Subagents are read-only.
5. Identity comes from `core.Invocation`/the context, never from arguments. Confine paths and URLs (outbound guard, safehttp). Return errors without secrets or foreign-tenant detail, and no existence oracle.
6. Add the tool name to the template tool catalog checks if templates may use it (templates validate tools against the compiled catalog).
7. Tests: allowed and denied trust tiers, tainted turn requires HITL, cross-tenant and cross-profile isolation, schema rejection of extra fields. Reference `TestTaintedTurn_BlocksSensitiveWriteToolsWithoutHITL`.
8. Gates: `go test -race ./internal/tools/... ./internal/loop/...`, `scripts/security-gate.sh`, `make predeploy`.
