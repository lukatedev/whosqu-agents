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

## Business hours (plan 7.2)

The business profile `hours` (client-editable key) and the agent `timezone` decide whether the business is open. `config.IsOpen(hours, tz, now)` is pure: closed days, overnight ranges (close before open ends the next day) and the next opening are computed. Hours never set (zero value, or every day closed) mean always open; invalid hours mean open and are logged once. While closed, the turn context gets one system line with the reopening time: the agent keeps answering but promises human follow-up at reopening. An escalation or handoff request while closed is still created, stored with `out_of_hours` (migration 006), the `handoff.started` reason gets `,out_of_hours` and the operator alert carries a note. Push stays at the normal handoff priority; priority alerts such as `payment.priority` are never suppressed.

Tests:
- `TestBusinessHours_IsOpenOvernightAndClosedDays`, `TestBusinessHours_MissingOrInvalidMeansOpen` (`internal/config/hours_test.go`)
- `TestBusinessHours_ClosedAddsContextLine` (`internal/contextmgr/manager_test.go`)
- `TestBusinessHours_ClosedNoticeNamesReopeningAndInvalidMeansOpen`, `TestBusinessHours_HandoffMarkedOutOfHours`, `TestBusinessHours_InHoursHandoffIsNotMarked` (`internal/engine/salesrouting_test.go`)

`business.json` validation accepts overnight ranges (close before open ends the next day), consistent with `IsOpen`; open equal to close is rejected.

## VIP and urgent routing (plan 7.3)

A contact has a `vip` flag (migration 006), set with `PUT /v1/agents/{agent}/contacts/{contact}/vip` (studio and client roles) and shown in the panel contacts screen. Urgency is a deterministic detector (no model call): case and accent insensitive whole-word match, plural `s`/`es` accepted, default list reclamo, queja, estafa, demanda, urgente, devolución, superintendencia, SIC. `agent.yaml` `urgency.keywords` replaces the list. For customer-level contacts, a VIP or urgent inbound message publishes `customer.priority` (reason `vip` or `urgent`, ids only, never text) which SSE carries to studio and client and push sends at high priority like `payment.priority`. An escalation or handoff request raised in that turn, or for a VIP contact, is stored with handoff priority `high` and the `handoff.started` reason gets `,priority_high`. Staff and owner trust never raise it.

Tests:
- `TestUrgent_DefaultKeywordsAreDeterministic`, `TestUrgent_AgentConfigReplacesDefaults` (`internal/config/urgency_test.go`)
- `TestUrgent_KeywordRaisesPriorityPush` (`internal/push/customer_priority_test.go`)
- `TestUrgent_EventHasNoMessageText`, `TestUrgent_VIPContactRaisesPriorityEvent`, `TestUrgent_EscalationGetsHighPriorityHandoff` (`internal/engine/salesrouting_test.go`)
- `TestVIP_FlagRoleIsolation` (`internal/admin/vip_test.go`), `TestAgentMigration006_VIPAndHandoffPriority` (`internal/store/migrations/migrations_test.go`)

Open: urgency is judged per inbound message; a later escalation in a conversation whose urgent message came in an earlier turn is not raised unless the contact is VIP.
