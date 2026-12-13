# Features and test IDs

A feature is done only when a test names it.

## Owner executive assistant (plan 7.3)

Read-only tools the owner calls from the owner chat on WhatsApp. Both are `EffectRead`, `MinTrust` owner, denied to subagents and jobs, and read only the agent database of the invoking tenant. The closed schema has no tenant, agent or contact selector. Output holds ids, counts, ages and amounts: no contact names or phone numbers. A profile must list the tool in `tools` to use it, so only owner profiles get it by convention; `whosqu doctor` rejects them on public profiles.

| Tool | Returns |
| --- | --- |
| `owner_business_summary(period: today\|7d\|30d)` | Active conversations, inbound and outbound messages, new contacts, handoffs open and closed, pending approvals, payments pending, priority and confirmed (sum per currency), model cost in USD. `today` starts at midnight in the agent time zone. |
| `owner_pending_items()` | Up to 10 each: pending payment reviews (high priority first), open handoffs, pending approvals. |

Tests (`internal/tools/builtin/owner_exec_test.go`):
- `TestOwnerExec_SummaryCountsTenantOnly`
- `TestOwnerExec_DeniedBelowOwnerTrust`
- `TestOwnerExec_NoContactPIIInOutput`
- `TestOwnerExec_PendingItemsCappedAtTen`
- `TestOwnerExec_TenantIsolation`

Open: the daily briefing (an owner-directed scheduled job with an opt-in agent flag) needs a new field in `internal/config/agent.go` and is not implemented.
