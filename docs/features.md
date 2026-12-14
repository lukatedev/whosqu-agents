# Features and test IDs

A feature is done only when a test names it.

## Agent simulator "Prueba tu agente" (plan 7.3)

`POST /v1/agents/{agent}/simulate` (studio and client roles) and the panel page `/panel/agents/{agent}/simulate` run a sandboxed conversation of up to 10 messages. `Engine.Simulate` builds a throwaway pipeline (temp database deleted afterwards, same loop, hooks and policy as live traffic, fake channel, no outbox). The identity is a synthetic principal minted by the engine; only public and customer profiles can be tried. Every tool with an effect other than read is reported as `simulated` and never executed; tools refused by policy, trust or Rule-of-Two are reported as `blocked`; read tools run against the empty sandbox plus the read-only knowledge base. The `fake` model is offline and free; `real` is studio-only and spends the agent budget through the normal gateway. Limits: 10 messages, 2000 characters each, 12 calls a minute per agent. One `simulation` audit row per call.

Tests:
- `TestSimulator_NoPersistenceNoOutbox`, `TestSimulator_WriteToolsAreSimulatedNotExecuted`, `TestSimulator_IdentityFromInvocation`, `TestSimulator_LimitsEnforced` (`internal/engine/simulate_test.go`)
- `TestSimulator_RoleIsolation`, `TestSimulator_BodyCannotChooseIdentity`, `TestSimulator_LimitsEnforced` (`internal/admin/simulate_test.go`), route table in `TestF095RouteIsolation`
- `TestSimulatorPanel_CSRFRequiredAndNoAdminCallWithoutIt`, `TestSimulatorPanel_ClientNeverSendsRealModelAndPageIsSpanish`, `TestSimulatorPanel_HostileReplyIsEscapedAndInputIsBounded` (`internal/panel/simulate_screen_test.go`)

Not covered: MCP and extension tools are not registered in the sandbox; the delegate (subagent) tool is absent; the read tools see no memory, contacts or conversations of the real agent.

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

The business profile `hours` (client-editable key) and the agent `timezone` decide whether the business is open. `config.IsOpen(hours, tz, now)` is pure: closed days, overnight ranges (close before open ends the next day) and the next opening are computed. Hours never set (zero value, or every day closed) mean always open; invalid hours mean open and are logged once. While closed, the turn context gets one system line with the reopening time and the weekly hours: the agent keeps attending, says it is out of hours (with the hours), asks what the customer needs, their name and how to contact them, and calls `escalate_human` with those details once it has them; it promises human follow-up at reopening, never an immediate reply. A backstop (`ensureOutOfHoursHandoff`) creates the `out_of_hours` handoff itself from the customer's second message in a closed conversation if the model did not, with the customer's messages as the reason; an active handoff means no duplicate per message. The first message is only answered, so the bot is not paused before it has asked for the details; if the customer never replies, no handoff exists yet. An escalation or handoff request while closed is still created, stored with `out_of_hours` (migration 006), the `handoff.started` reason gets `,out_of_hours` and the operator alert carries a note. Push stays at the normal handoff priority; priority alerts such as `payment.priority` are never suppressed.

Tests:
- `TestBusinessHours_IsOpenOvernightAndClosedDays`, `TestBusinessHours_MissingOrInvalidMeansOpen` (`internal/config/hours_test.go`)
- `TestBusinessHours_ClosedAddsContextLine` (`internal/contextmgr/manager_test.go`)
- `TestBusinessHours_ClosedNoticeNamesReopeningAndInvalidMeansOpen`, `TestBusinessHours_ClosedNoticeAsksNeedNameContactAndGivesHours`, `TestBusinessHours_HoursSummaryGroupsDays`, `TestBusinessHours_ClosedBackstopCreatesOneOutOfHoursHandoff`, `TestBusinessHours_OpenNoBackstopHandoff`, `TestBusinessHours_HandoffMarkedOutOfHours`, `TestBusinessHours_InHoursHandoffIsNotMarked` (`internal/engine/salesrouting_test.go`)

`business.json` validation accepts overnight ranges (close before open ends the next day), consistent with `IsOpen`; open equal to close is rejected.

## VIP and urgent routing (plan 7.3)

A contact has a `vip` flag (migration 006), set with `PUT /v1/agents/{agent}/contacts/{contact}/vip` (studio and client roles) and shown in the panel contacts screen. Urgency is a deterministic detector (no model call): case and accent insensitive whole-word match, plural `s`/`es` accepted, default list reclamo, queja, estafa, demanda, urgente, devolución, superintendencia, SIC. `agent.yaml` `urgency.keywords` replaces the list. For customer-level contacts, a VIP or urgent inbound message publishes `customer.priority` (reason `vip` or `urgent`, ids only, never text) which SSE carries to studio and client and push sends at high priority like `payment.priority`. An escalation or handoff request raised in that turn, or for a VIP contact, is stored with handoff priority `high` and the `handoff.started` reason gets `,priority_high`. Staff and owner trust never raise it.

Tests:
- `TestUrgent_DefaultKeywordsAreDeterministic`, `TestUrgent_AgentConfigReplacesDefaults` (`internal/config/urgency_test.go`)
- `TestUrgent_KeywordRaisesPriorityPush` (`internal/push/customer_priority_test.go`)
- `TestUrgent_EventHasNoMessageText`, `TestUrgent_VIPContactRaisesPriorityEvent`, `TestUrgent_EscalationGetsHighPriorityHandoff` (`internal/engine/salesrouting_test.go`)
- `TestVIP_FlagRoleIsolation` (`internal/admin/vip_test.go`), `TestAgentMigration006_VIPAndHandoffPriority` (`internal/store/migrations/migrations_test.go`)

Open: urgency is judged per inbound message; a later escalation in a conversation whose urgent message came in an earlier turn is not raised unless the contact is VIP.


## Ley 1581 via WhatsApp (plan 7.3)

Deterministic direct-chat commands (no model call) let a customer exercise Ley 1581 data rights from WhatsApp. `router.DetectDataRight` matches Spanish phrases accent- and case-insensitively for opt-out (`no quiero recibir mas mensajes`, `darme de baja`, `STOP`, `BAJA`), access (`que datos tienen de mi`, `mis datos`), deletion (`borren mis datos`, `eliminar mis datos`, `suprimir mis datos`) and confirmation (`CONFIRMAR`), ignoring group chats and poll votes. `assemble.DataRightsHandler` runs strictly on `id.Principal` from the invocation (never from message text) and audits every outcome under stage `ley1581` without message content:
- Opt-out records `ledger.OptOut`, applies `router.DB.SetOptOut`, and returns a fixed Colombian Spanish confirmation without `usted`.
- Access summarizes held data as categories and counts only (no raw content), states that the full export is delivered by the business, and opens an operator `support_requests` record.
- Deletion stores a 10-minute confirmation bound to `(tenant, principal, channel, account, chat_id)` in `agent_state` and replies with `Para confirmar la eliminación escriba CONFIRMAR en los próximos 10 minutos.`. Confirmations from another chat/channel or after expiry are rejected and audited as `deny`. Valid confirmation runs `SubjectRegistry.Erase` (with `ledger.Erase`); contacts in active human handoff or with pending payments are still erased and an anonymized notice is raised for the operator.

Tests:
- `TestLey1581WA_DetectCommandsAccentAndCaseInsensitive`, `TestLey1581WA_CopyNeverUsesUsted` (`internal/router/ley1581_test.go`)
- `TestLey1581WA_OptOutImmediateAndLedgered`, `TestLey1581WA_AccessNoRawContentAndRaisesRequest`, `TestLey1581WA_DeletionRequiresConfirmationWithinWindow`, `TestLey1581WA_DeletionConfirmationRejectedOtherChatOrExpired`, `TestLey1581WA_DeletionWithHandoffAndPendingPaymentNotifiesOperator`, `TestLey1581WA_GroupsIgnored`, `TestLey1581WA_IdentityNeverFromText`, `TestLey1581WA_AuditedWithoutMessageContent` (`internal/assemble/ley1581_wa_test.go`)

Open: wiring `assemble.DataRightsHandler` into `internal/engine/pipeline.go` (before `rt.optOut` and in `mergeable`) was deferred while `internal/engine` is edited concurrently.

## Takeover learning (plan 7.3)

When a human operator returns a handoff conversation to the bot (`handoff.DB.Release`), a tainted one-shot scheduler job (`scheduler.KindTakeoverLearning`, `takeover_learning`) is atomically enqueued in the tenant `jobs` table for that handoff window `(conversation, started_at, released_at)`. The job handler (`scheduler.TakeoverLearningHandler`, wired in `internal/engine/runtime.go`) deterministically pairs customer messages with the next human operator reply (`handoff:` or `echo:` assistant messages on a `handoff` turn, ignoring bot replies) without calling any model. It strips secrets, emails, phone numbers (including bare 10-digit Colombian mobiles), card numbers (13-19 digits, optional spaces or dashes, `[CARD]`), document IDs (cue-prefixed, bare 6-10 digit runs, NITs with check digit), and amounts linked to a person (`scheduler.RedactTakeoverPII`, reusing `audit.Redact`). General prices with no person cue are kept on purpose: they are business knowledge. If the handler cannot be built at runtime start, a `PermanentFailureHandler` is registered so released jobs go straight to `dead` (logged at error level), and any job of an unregistered kind fails with `ErrPermanent` instead of retrying, and creates at most 3 knowledge drafts (`scheduler.MaxTakeoverDrafts`) in `kb_documents` + `kb_chunks` via `rag.CreateTakeoverDraft` with `status='draft'`, `provenance='untrusted'`, and `meta_json.source='takeover'`. Drafts are idempotent by `(collection_id, sha256)` on job retry, never overwrite an already-published document, and never reach prompts (`rag.DB.Search`/`Read` filter `status='ready'`) until a studio user publishes them. Each newly created draft publishes a `bus.KnowledgeProposal` (`knowledge.proposal`) event carrying ids only (tenant, profile, conversation, `reason="takeover"`, `ref=<doc_id>`).

Tests (`internal/scheduler/takeover_test.go`, `internal/bus/events_test.go`):
- `TestTakeoverLearning_CreatesDraftsOnReturnToBot`
- `TestTakeoverLearning_OnlyOperatorAnswers`
- `TestTakeoverLearning_AtMostThreeDrafts`
- `TestTakeoverLearning_PIIStripped`
- `TestTakeoverLearning_NeverPublishedAutomatically`
- `TestTakeoverLearning_TenantIsolation`
- `TestTakeoverLearning_IdempotentOnJobRetry`

Open: streaming `bus.KnowledgeProposal` over admin SSE (`GET /v1/events`) requires adding `bus.KnowledgeProposal` to the allowlist in `internal/admin/events.go` (deferred while `internal/admin` is edited concurrently).

## Orders and appointments (plan phase 5)

Structured orders and appointments for the business agent (migration 007, package `internal/orders`). Prices never come from the model: `orders.ParseCatalog` reads the agent's price list files (the same `price_guard.sources` markdown tables: code, product, price, plus optional variant, category and tags columns), and `order_draft_create` copies each unit price from it. With a catalog, an unknown SKU or variant is refused and a SKU with variants needs one; without a catalog, lines carry no price and a person quotes the order. Amounts are minor units (hundredths).

| Tool | Trust, effect | Behaviour |
| --- | --- | --- |
| `order_draft_create(items, notes)` | customer, write internal | New draft owned by the invoking principal (at most 5 open drafts). |
| `order_draft_update(order_id, items, notes, cancel)` | customer, write internal | Edits or cancels the caller's own drafts only. |
| `order_status(order_id?)` | customer, read | The caller's own orders; another contact's id is "not found", like an unknown id. Staff and above see every order. |
| `order_confirm(order_id)` | staff, write sensitive | Draft to confirmed; a tainted turn needs HITL. A customer cannot confirm: people confirm in chat or through the admin API. |
| `appointment_request(service, starts_at, duration_minutes, notes)` | customer, write internal | Needs a future time inside business hours (`config.IsOpen`, sampled every 15 minutes) with no overlap with a requested or confirmed appointment; at most 3 upcoming per customer. |
| `appointment_confirm`, `appointment_cancel` | staff, write sensitive | State machine moves. |
| `suggest_related(sku)` | customer, read | Up to 3 catalog products sharing tags or category. |

State machines: orders draft to confirmed or cancelled; confirmed to paid, shipped or cancelled; paid to shipped or cancelled; shipped to delivered. Appointments requested to confirmed or cancelled; confirmed to cancelled or done. When a customer has an open draft, the turn context gets one line inviting a single related-product offer with `suggest_related`. Events `order.created`, `order.status`, `appointment.requested` carry ids only. Admin routes are documented in docs/api-v0.0.2.md. Subject export includes an `orders` section (orders and appointments), and erasure and contact merge cover both tables.

Tests: `TestOrders_*` and `TestAppointments_*` in `internal/orders`, `internal/tools/builtin`, `internal/admin` and `internal/assemble`; `TestAgentMigration007_OrdersAndAppointments`.

Open: the order tools are not yet in the template tool allowlists (an agent profile must list them); order_confirm by a customer through HITL is not offered.
