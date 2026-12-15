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
| `owner_sales_report()` | The latest daily sales report of the background sales analyst (see below): counts, product codes and the review average; empty until the analyst has run. |

Tests (`internal/tools/builtin/owner_exec_test.go`):
- `TestOwnerExec_SummaryCountsTenantOnly`
- `TestOwnerExec_DeniedBelowOwnerTrust`
- `TestOwnerExec_NoContactPIIInOutput`
- `TestOwnerExec_PendingItemsCappedAtTen`
- `TestOwnerExec_TenantIsolation`

The daily briefing is below (Daily owner briefing).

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

## Daily owner briefing (plan phase 5)

Opt-in per agent, default off: `briefing: {enabled: true, time: "08:00"}` in agent.yaml (HH:MM in the agent `timezone`; invalid times fail the load). The scheduler job `briefing` (`scheduler.KindBriefing`, `scheduler.BriefingHandler`, wired in `internal/engine/business_jobs.go`, scheduled daily with `EnsureNamed` in the agent time zone) sends the owner one short Spanish message built by `builtin.OwnerBriefing` from the same queries as `owner_business_summary` (last 24 hours) and `owner_pending_items`: counts and ids (payment reviews, conversations with an advisor, approvals), never customer names, phone numbers or message text. It goes only to the most recently active direct chat of a contact with owner trust (never a group, never a customer), through `rt.send` (pre-outbound hooks, outbox) and the plan quota (reserved before sending, refunded if the send fails). It is idempotent per local day (`agent_state` key `briefing:sent_day`, outbox key `briefing:<day>`). With no owner direct chat, or on Cloud API outside the 24h window (no template is configured for it), it audits one `briefing` deny row per day and sends nothing.

Tests:
- `TestBriefing_DisabledByDefaultAndTimeValidated` (`internal/config/briefing_reviews_test.go`)
- `TestBriefing_SendsOwnerSummaryOncePerDayWithoutCustomerText`, `TestBriefing_NoOwnerChatIsAuditedOnceAndNeverGoesToCustomers`, `TestBriefing_DisabledSendsNothing`, `TestBriefing_CloudAPIOutsideWindowIsSkippedOnce`, `TestBriefing_EnsureNamedRunsAtConfiguredLocalTime` (`internal/scheduler/briefing_test.go`)

## Post-sale review requests (plan phase 5)

Opt-in per agent, default off: `reviews: {enabled: true, delay_hours: 48, text: "...", template: "resena_pedido", template_language: "es_CO"}` (`delay_hours` 1 to 720, default 48; `text` defaults to a Colombian Spanish request for a rating from 1 to 5). The scheduler job `review_request` (every 30 minutes; `scheduler.ReviewsHandler`) finds orders delivered, and appointments done, at least `delay_hours` ago and sends one request to the customer's own direct conversation. Migration 008 `reviews` has a unique `ref` (`order:<id>` or `appointment:<id>`), so there is at most one request per order or appointment, and a skipped one is final (state `skipped` with a reason code, one audit row `review_request`). The shared `scheduler.Outreach` rules are the follow-up rules: trusted channel, never a group, never during a handoff, never an unknown or opted-out contact (the Ley 1581 opt-out lives in `contacts.opt_out_at`, which the privacy ledger restores); free text only inside the 24h service window, otherwise (Cloud API only) the configured template and only when the opt-in check (accepted notice, no opt-out) says yes: with consent off or no check, template sends are denied. Plan quota is charged once per request (intent saved first) and refunded when the send fails.

A customer's reply is captured in the pipeline before the model (`engine.captureReview`): while a request awaits (at most 7 days), in a direct chat, a message starting with 1 to 5 (optionally "4/5", then a comment) is the rating, and a short message without a question mark is a comment; longer text and questions stay ordinary conversation. The answer is stored once in `reviews` (rating, comment up to 500 bytes), acknowledged with a fixed thanks, and audited as `review` with the rating only. Ley 1581: `SubjectRegistry` export has a `reviews` section (reviews, campaign sends, tags) and erasure deletes them (`reviewsSubjectHandler`, `reviews.EraseSubject`); a contact merge moves them.

Tests:
- `TestReviews_ConfigDefaultsAndBounds` (`internal/config/briefing_reviews_test.go`)
- `TestReviews_RequestedOncePerOrderAfterTheDelay`, `TestReviews_AppointmentDoneIsAsked`, `TestReviews_OptedOutContactIsNeverAskedAndAuditedOnce`, `TestReviews_ConsentOffDeniesTemplateOutsideWindow`, `TestReviews_TemplateGoesOutsideWindowOnlyWhenOptedIn`, `TestReviews_GroupAndHandoffConversationsAreNotAsked`, `TestReviews_DisabledAndOtherTenantSendNothing` (`internal/scheduler/reviews_test.go`)
- `TestReviews_ParseReplyRatingAndComment`, `TestReviews_StoreOneReviewPerRefAndOneAnswer` (`internal/reviews/reviews_test.go`)
- `TestReviews_AnswerIsStoredAcknowledgedAndNeverReachesTheModel` (`internal/engine/campaign_test.go`)
- `TestReviews_SubjectExportAndErasureCoverReviewsSendsAndTags` (`internal/assemble/reviews_subject_test.go`), `TestAgentMigration008_ReviewsTagsCampaigns` (`internal/store/migrations/migrations_test.go`)

Open: outside the 24h window only Cloud API can send (a template); on WhatsApp bridge and web relay a request is skipped (`outside_window_unsupported_channel`), like follow-ups, so a delay above 24 hours needs the customer to have written in the last day or a Cloud API template.

## Segmented campaigns (plan phase 5)

`POST /v1/agents/{agent}/campaigns` (studio only; `docs/api-v0.0.2.md`) sends one message to a segment: filters `vip`, `order_status`, `contacted_within_days` and `tag` (contact tags are set with `PUT .../contacts/{contact}/tags`, table `contact_tags`). `dry_run` returns only the recipient count; sending needs `confirm: true`. `campaigns.Select` puts the exclusions in the SQL, so a dry run counts exactly what a send reaches: opted-out contacts, contacts who have not accepted the configured privacy notice version (no `consent` configured selects nobody), and staff, owner or system contacts are never selected; at most 500 per campaign. `Engine.StartCampaign` stores the campaign and one `campaign_sends` row per recipient (primary key = idempotency; a repeated `key` resumes and never sends twice), then for each recipient re-checks `scheduler.Outreach` (opt-out, consent, handoff, group, trusted channel, 24h window, template opt-in), charges the plan quota (the first quota refusal ends the batch), and sends through `rt.send` and the outbox; the outbox pump paces delivery. The recipient cap, the 24h-window and template rules, and the plan quota are the outbound limits that apply: the `outbound.per_hour` cap belongs to model-initiated `send_message` and is not used. Results and the audit row (`campaigns.send`) carry counts only.

Tests:
- `TestCampaigns_SelectNeverReturnsOptedOutOrContactsWithoutConsent` (negative control: dropping `opt_out_at IS NULL` from `Select` makes it fail), `TestCampaigns_SegmentFiltersCombineWithAnd`, `TestCampaigns_SegmentValidation`, `TestCampaigns_CreateIsIdempotentAndStatusHasCountsOnly` (`internal/campaigns/campaigns_test.go`)
- `TestCampaigns_DryRunReturnsTheCountOnlyAndSendsNothing`, `TestCampaigns_SendNeedsExplicitConfirm`, `TestCampaigns_ConfirmQueuesOnlyForConsentedContactsAndNeverOptedOut`, `TestCampaigns_RepeatedKeyNeverSendsTwice`, `TestCampaigns_OptOutAfterSelectionIsSkippedOnResume`, `TestCampaigns_ContactsWithoutConsentConfigAreNeverSelected` (`internal/engine/campaign_test.go`)
- `TestCampaigns_OutreachDeniesTemplatesWithoutOptInAndNeverMessagesOptedOut` (`internal/scheduler/outreach_test.go`)
- `TestCampaigns_ClientAndLeadTokensAreForbidden`, `TestCampaigns_TenantIsolation`, `TestCampaigns_DryRunReturnsTheCountOnly`, `TestCampaigns_BadRequestsAreRefused`, `TestCampaigns_ConfirmIsIdempotentAndAuditedWithCountsOnly` (`internal/admin/campaigns_test.go`), route table in `TestF095RouteIsolation`

Open: a send runs inside the request (at most 500 messages); there is no pause or cancel of a running campaign, and a message that fails to queue is recorded as skipped `send_failed`, not retried.

## WhatsApp interactive messages and order PDFs (plan phase 5, P5.8)

**Interactive messages**: additive `core.Interactive` field on `core.OutboundMessage` supporting reply buttons (1–3 buttons, title <= 20 runes), list menus (up to 10 rows across sections), and HTTPS CTA URL buttons. Validation and plain numbered-text fallback formatting live in `internal/channels/interactive.go`. `internal/channels/cloudapi` sends native WhatsApp Cloud API `type: "interactive"` payloads within the 24h service window; `internal/channels/wabridge` and `internal/channels/webrelay` fall back to plain numbered text. Cloud API inbound webhooks map `interactive.button_reply` and `interactive.list_reply` (both title and id) to normal customer text (never granting trust). The built-in tool `send_options` (`EffectWriteSensitive`, `TrustCustomer`) validates all WhatsApp limits and restricts `cta_url` to HTTPS URLs whose host matches the agent's configured `outbound.cta_domains` allowlist (`safehttp.Allowlist`), failing closed when empty.

**Order PDF quotes and receipts**: `orders.RenderOrderPDF` (`internal/orders/pdf.go`) generates a stdlib-only PDF 1.4 quote (`COTIZACION` for drafts) or receipt (`COMPROBANTE DE PEDIDO` for confirmed/paid/shipped/delivered orders) containing business name, order id, date, status, items and totals in COP taken solely from the stored catalog-priced order. The built-in tool `send_order_pdf(order_id)` (`EffectWriteSensitive`, `TrustCustomer`) enforces ownership in SQL (`ownerScope` -> `orders.Store.Get`: customers only see their own orders, staff/owner see any; closed schema rejects price overrides), writes the PDF only inside the tenant's `files/` directory via `outbound.WriteTenantFile` (`os.Root` + `O_NOFOLLOW`, symlink-free, sniffed `application/pdf`, sealed with `OutboundGuard`), and delivers it through the channel's document send.

Tests:
- `TestOutboundMessage_InteractiveZeroValueAndJSON` (`pkg/core/core_test.go`)
- `TestInteractive_CloudAPISendsNativePayloads`, `TestInteractive_CloudAPIValidatesLimits`, `TestInteractive_CloudAPIInboundButtonAndListReplyMapping` (`internal/channels/cloudapi/interactive_test.go`)
- `TestInteractive_BridgeFallsBackToNumberedText` (`internal/channels/wabridge/interactive_test.go`)
- `TestInteractive_WebRelayFallsBackToNumberedText` (`internal/channels/webrelay/interactive_test.go`)
- `TestInteractive_SendOptionsToolContractsAndLimits`, `TestInteractive_CTAAllowlistFailsClosed` (`internal/tools/builtin/interactive_test.go`)
- `TestOrderPDF_ValidHeaderTrailerAndCatalogPrices` (`internal/orders/pdf_test.go`)
- `TestOrderPDF_WriteConfinedToTenantFilesDirAndRejectsSymlinks` (`internal/outbound/write_test.go`)
- `TestOrderPDF_OwnOrderOnlyAndStaffCanSendAny` (negative control verified by removing `owner` from `st().Get`), `TestOrderPDF_CatalogPricesAndClosedSchema`, `TestOrderPDF_FileConfinedToTenantDirAndTenantIsolation` (`internal/tools/builtin/order_pdf_test.go`)

Open: `send_options` and `send_order_pdf` are registered in `CompiledToolNames` but not yet added to default template tool allowlists (an agent profile must list them explicitly); `orders.RenderOrderPDF` renders a single page (orders with more items than fit on one Letter page truncate with a note).

## Multi-advisor handoff routing (plan phase 5, P5.15)

Opt-in per agent, default off: `advisors` in runtime.yaml, next to `staff`:

```yaml
advisors:
  strategy: least_open        # round_robin | least_open (default) | by_tag
  list:
    - {platform: whatsapp, id: "573000000001", name: Ana, tags: [vip, ventas], max_open: 5}
```

An advisor is named by the same `platform` and `id` as a `staff` entry, not by the internal principal id (the engine resolves it to the staff contact when a handoff starts; an advisor who never wrote to the agent has no contact yet and is skipped). Only staff can be advisors: `ParseRuntime` fails the load (fail closed) when an advisor is not in `staff`, is also an owner, is duplicated, has a bad strategy, tags (at most 10, 1 to 32 characters) or `max_open` (0 to 1000, 0 means no cap), or when a strategy is set with no advisors. The same rule is repeated in SQL when assigning (`contacts.trust = 'staff'`), so a contact that is not staff in the database never receives a handoff.

When a handoff starts by escalation or by a customer keyword (not by an echo from the business phone, where a person already has the chat), `engine.assignAdvisor` writes `handoffs.assigned_to` (migration 009) through `advisors.Router.Assign`. Eligible advisors are staff with fewer open assigned handoffs than `max_open`; the capacity check and the write are one atomic statement, so concurrent handoffs never overfill an advisor. A handoff with priority `high` (VIP or urgent) prefers eligible advisors tagged `vip`, and falls back to the others when none is free. `round_robin` goes to the next advisor after the last one assigned (kept in `agent_state` `advisors:rr`); `least_open` to the fewest open (ties in config order); `by_tag` to an advisor sharing a tag with the contact (`contact_tags`), least open among them, and otherwise `least_open`. Nobody available leaves the handoff unassigned and audited (`handoff` deny row); the owner alert still goes out. Returning the conversation to the bot deletes the handoff row and so frees the advisor's capacity.

The assignment is audited without text, published as the bus event `handoff.assigned` (reason `auto`, ref the advisor's principal id; SSE for studio and client, push at the normal handoff priority), and the advisor gets a content-free message in their latest direct chat when they have one (conversation id, priority and the reply/release commands). Cloud API chats are skipped for lack of a service window (push still reaches them). Manual route: `PUT /v1/agents/{agent}/handoffs/{conversation}/assign` (studio only, like the other handoff routes; the principal must be a staff contact). The handoff list carries `assigned_to`.

Tests:
- `TestAdvisors_RoundRobinRotatesInConfigOrder`, `TestAdvisors_LeastOpenPicksFewestAndReleaseFreesCapacity`, `TestAdvisors_ByTagMatchesContactTagThenFallsBack`, `TestAdvisors_HighPriorityPrefersVIPTaggedAdvisor`, `TestAdvisors_MaxOpenIsRespected`, `TestAdvisors_OnlyStaffContactsAreAssigned`, `TestAdvisors_TenantIsolation`, `TestAdvisors_NoAdvisorsOrAlreadyAssignedChangesNothing`, `TestAdvisors_NewRejectsBadConfig` (`internal/advisors/advisors_test.go`)
- `TestAdvisors_ConfigIsOffByDefaultAndStaffOnly` (`internal/engine/advisors_config_test.go`), `TestAdvisors_HandoffIsAssignedNotifiedAndPublished` (`internal/engine/advisors_test.go`)
- `TestAdvisors_ManualAssignRequiresStaffAndShowsInList` (`internal/handoff/assign_test.go`), `TestAdvisors_AssignRouteStaffOnlyAndStudioOnly` (`internal/admin/advisors_test.go`), `TestAgentMigration009_AdvisorsAndSalesReports`

## Background sales analyst (plan phase 5, P5.14)

Opt-in per agent, default off: `analyst: {enabled: true, time: "23:55"}` in agent.yaml (HH:MM in the agent `timezone`, default 23:55 so the report covers the whole local day; invalid times fail the load). The scheduler job `sales_analyst` (`scheduler.KindSalesAnalyst`, `scheduler.AnalystHandler`, wired in `internal/engine/business_jobs.go`, `EnsureNamed` daily) computes the metrics of the local day so far with SQL only (`analyst.Compute`; no model call, no plan quota) and stores one row in `sales_reports` (migration 009, primary key `day`). A repeated or retried run the same local day stores nothing (`ON CONFLICT DO NOTHING`) and audits nothing.

Metrics: `conversations` with a customer message in the day; `drafts` (orders started) and `confirmed` (confirmed, paid, shipped or delivered) with `conversion_percent`; `top_products` (catalog SKU, name, units of confirmed orders, top 5); `unanswered` (direct conversations active in the day whose last message is the customer's, older than one hour, with no person on them); `abandoned` (drafts of the day still draft after two hours); `handoffs_started`, `handoffs_returned` (from the audit log) and `handoffs_open`; `reviews` answered and their `review_avg`. The report holds counts, product codes and one average: no message text, customer names, contact ids, order notes or review comments.

Read it with the owner-only tool `owner_sales_report` (EffectRead, MinTrust owner, not for jobs or subagents; the profile must list it) or `GET /v1/agents/{agent}/reports/sales` (studio, client). When a report younger than 36 hours exists, the owner briefing appends one line from it (`analyst.Line`). Sales reports hold no personal data, so subject erasure does not touch them.

Tests:
- `TestSalesAnalyst_MetricsAreCorrectOnSyntheticData`, `TestSalesAnalyst_EmptyDayIsZeroNotAnError`, `TestSalesAnalyst_SaveIsIdempotentPerDay`, `TestSalesAnalyst_ReportHoldsNoMessageTextOrContactData` (`internal/analyst/analyst_test.go`)
- `TestSalesAnalyst_HandlerStoresOneReportPerLocalDay`, `TestSalesAnalyst_DisabledHandlerStoresNothing` (`internal/scheduler/analyst_test.go`), `TestSalesAnalyst_ConfigDisabledByDefaultAndTimeValidated` (`internal/config/analyst_test.go`)
- `TestSalesAnalyst_OwnerToolReturnsLatestReportOwnerOnly`, `TestSalesAnalyst_BriefingGetsOneLineOnlyWhenReportIsFresh` (`internal/tools/builtin/owner_sales_report_test.go`), `TestSalesAnalyst_ReportRouteRolesAndIsolation` (`internal/admin/reports_test.go`)

## Media reaches the model (attachments)

Inbound files that `internal/media` stores (images, voice notes, PDFs) now reach the model. Gateway providers serialize `core.Part.Attachment` through `httpx.ResolveAttachment`; `core.Attachment` carries only a tenant-relative `Path`, and the bytes are read at call time by `media.Reader` (wired by the engine as `gateway.Config.Attachments`). The reader opens only `files/in/<principal>/<sha256>.<ext>` of the calling identity's own tenant and principal, through the tenant root (no symlinks, no `..`), with a size limit. Nothing else is readable, and an attachment the reader refuses becomes a text note.

Per provider: Gemini sends `inlineData` (mimeType, base64) for images, audio and PDFs. OpenAI chat sends `image_url` data URLs for images and `input_audio` for `audio/wav` and `audio/mpeg` only (other audio, PDFs: note). Responses sends `input_image` and `input_file` (PDF); audio becomes a note. Anthropic sends `image` and `document` (PDF) base64 blocks; audio becomes `[audio omitted]`. Caps: images 5 MiB, PDFs 15,000,000 bytes, audio 15 MiB (the same limits as `catmedia` and `media`). Fail closed: an unknown type becomes `[attachment omitted: unsupported type]`, a missing reader, oversize or unreadable file becomes `[image omitted]`, `[audio omitted]` or `[pdf omitted]`, and an image whose bytes do not match its declared type is omitted; raw bytes are never sent as text. Media parts stay untrusted, so a turn that carries them stays tainted. The budget reservation adds the base64 size of every attachment.

Tests: `TestGateway_SerializesAudioAndImageAttachments_gemini`, `_openai`, `_responses`, `_anthropic`, `TestGateway_AttachmentsWithoutReaderBecomeNotes` (`internal/gateway/attachments_test.go`), `TestMedia_TranscriptionSendsAudioBytes`, `TestMedia_ReaderConfinesToOwnPrincipalFiles` (`internal/media/transcription_bytes_test.go`).

## Reply language (agent.yaml)

Two optional top-level keys in `agent.yaml` (templates may set them too): `language` (a BCP-47 tag such as `es-CO`, `en`, `pt-BR`; default empty, which keeps the current Spanish behaviour and adds nothing to the prompt) and `reply_in_customer_language` (bool, default false). The context manager adds one line to the static system prompt after the output rule: `Always reply in language <tag> (BCP-47).` for a fixed language, `Reply in the customer's language.` when `reply_in_customer_language` is true, or `Reply in the customer's language; use <tag> when it is unclear.` when both are set. The tag is validated at config load against a conservative BCP-47 shape (language, script, region, variants; no spaces, underscores or free text), so junk fails the load and nothing reaches the prompt. Client-facing owner copy and templates are unchanged; set `language` only for agents that must answer in another language.

Tests: `TestAgentConfig_LanguageValidatedFailClosed` (`internal/config/briefing_reviews_test.go`), `TestContext_AgentLanguageInstruction` (`internal/contextmgr/manager_test.go`).

## Catalog tags and autotagging (plan phase 5, P5.7)

Catalog items (`internal/catmedia`, `media/index.yaml`) take an optional `tags` list (additive: old indexes load unchanged). `Library.Find` scores tags together with product, id, keywords and caption, so a customer photo described as "blue backpack with zipper" finds an item tagged that way. Tags are not returned to the model by `find_media`; the tool description tells the model to look at the customer's photo, describe it in a few words and search with them (no image embeddings, no extra field).

Opt-in per agent, default off: `catalog_autotag: {enabled: true}` in agent.yaml (unknown keys fail the load). The scheduler job `catalog_tag` (`scheduler.KindCatalogTag`, `scheduler.CatalogTagHandler`, wired in `internal/engine/business_jobs.go`, `EnsureNamed` hourly) runs `catmedia.Tagger`: for each image without owner tags it sends the image to the gateway with `Purpose: "catalog_tag"` (reserve-then-settle budget, plan quota, like any model call), at most 20 images per run, and stores up to 8 tags. The first profile model that has a price is used; with none, nothing is sent (`TagReport.NoModel`). The job identity is the scheduler job identity, and `media.Reader` lets only an `OriginJob` identity read `media/<image>` (jpg, jpeg, png, webp) of its own tenant.

Tags are data: `catmedia.SanitizeTags` keeps lowercase letters, digits, spaces and hyphens, at most 3 words and 24 characters per tag, drops any candidate with a URL, path, mention or markup, and the image part is untrusted. Idempotent: `tags_hash` (SHA-256 of the file) is stored with the tags; the same hash is never described again, a changed file is re-tagged, and owner-declared tags (no `tags_hash`) are never overwritten. Videos are tagged from a poster frame (see "Agent E2: orders and catalog"); a video whose frame cannot be extracted is skipped and reported in the run report and the log. A model error ends the run and the next run retries; a run that tagged, failed or skipped videos writes one `catalog_tag` audit event.

Tests:
- `TestCatalog_TagsImproveFind`, `TestCatalogAutotag_SanitizesAndIsIdempotent` (`internal/catmedia/autotag_test.go`), `TestCatalogAutotag_ChargesBudget` (`internal/catmedia/autotag_budget_test.go`, real gateway and budget)
- `TestCatalogAutotag_OffByDefault` (`internal/config/catalog_autotag_test.go`), `TestCatalogAutotag_DisabledHandlerNeverCallsTheModelRunner` (`internal/scheduler/catalogtag_test.go`)
- `TestMediaReader_CatalogImageReadableOnlyByTaggerJob` (`internal/media/catalog_reader_test.go`): the tagger calls the model as `catmedia.TaggerPrincipal` (`system:catalog-tagger`), and only that principal on a job turn reads `media/<image>`; other jobs and contacts are refused.

## Voice replies (plan v0.0.2 §7.2)

On by default with Google TTS (owner decision 2026-12-14): an agent.yaml without `voice_replies` gets `{enabled: true, model: gemini/gemini-3.8-flash-tts, voice: Kore}` (`config.DefaultSpeechModel`, `config.DefaultSpeechVoice`); `voice_replies: {enabled: false}` opts out, and `model`/`voice` override the defaults. Model and voice are validated even when disabled. Only `gemini/` models are accepted; the voice must be a prebuilt voice name; unknown keys fail the load. When a turn's inbound message carried audio (customer or owner voice note), the engine (`internal/engine/voice_reply.go`) synthesizes the redacted reply with the turn identity through `gateway.Service.Speak` (`Purpose: "speech"`, pre/post-model hooks, plan AI quota, reserve-then-settle budget, text capped at 1,500 bytes, audio at 15 MiB), wraps PCM in a WAV header (`ownermedia.SpeechWAV`), converts it to Ogg Opus with the sandboxed ffmpeg (`ownermedia.Prepare`), seals it with `outbound.Seal` in the contact's `files/in/<contact>` directory (so Ley 1581 erasure and retention remove it) and sends it with the usual `reply:<turn>` idempotency key. Gemini call: the Interactions API (`POST /v1beta/interactions`, key in the `x-goog-api-key` header, never in the URL), body `{model, input: [{type: user_input, content: [{type: text, text}]}], response_format: {type: audio}, generation_config: {speech_config: [{voice}]}, store: false}` as documented at https://aistudio.google.com/docs/speech-generation; the audio is the last `audio` content of a `model_output` step (`steps[].content[].data`, `mime_type`, unary default `audio/wav` 24 kHz mono 16-bit; raw `audio/L16` is handled too) and usage comes from `usage.total_input_tokens`/`total_cached_tokens`/`total_output_tokens`/`total_thought_tokens` (https://aistudio.google.com/api-reference/interactions-api). `store: false` keeps no retrievable copy of the customer text at Google. The transcript keeps the text reply.

The configured speech model is a tenant shared model in the policy hook only while voice replies are enabled; it is in no profile model list, so `Generate` never picks it. `Engine.Reload` (admin config edits, `whosqu` ops reload) builds a new tenant slot, so a changed `voice_replies` or `language` applies to the next turn without a restart (`TestVoiceReplies_ReloadAppliesLanguageAndVoiceRepliesWithoutRestart`). The simulator sandbox builds its policy with the same shared speech model (`speechModels`), and it never sends, so it never synthesizes audio (`TestVoiceReplies_SimulatorPolicyMirrorsRuntimeSpeechModel`). `TestVoiceReplies_PolicyAllowsTheSpeechModelOnlyWhenEnabled`.

Prices: `gateway.DefaultPrices` carries `gemini/gemini-3.8-flash-tts` ($0.50 text input, $9.00 audio output per 1M tokens) and `gemini/gemini-3.8-flash-lite-tts` ($0.50 / $6.00), Standard tier, dated 2026-12-14 from https://aistudio.google.com/docs/pricing; Google doubles both from 2027-01-01, so the entries must be updated then. Any other speech model without a price gets `ErrPrice` from `Speak` before any provider call. Any failure (no price, budget or plan refusal, provider error, too long text, missing ffmpeg or bubblewrap, sealing or enqueue error) is logged through the redactor and the reply goes out as text.

Owner executive mode on the same number: owner voice notes are transcribed like any voice note and run as an owner turn; the transcript stays untrusted (a forwarded voice note cannot be told apart), so sensitive tools still need approval. Approval notices carry WhatsApp reply buttons whose ids are the exact `aprobar CODE`/`denegar CODE` commands; Cloud API flattens a tap to `Title (id)` and `hitl.ParseCommand` reads the id, so the decision goes through the same origin-bound `DecideFromMessage` (direct chat only). A transcript never decides an approval: only message text is parsed. Channels without buttons render the prompt as text. Tests: `TestOwnerExecutive_ApprovalPromptCarriesExactCommandButtons`, `TestOwnerExecutive_ApprovalButtonReplyDecidesInDirectChatOnly` (`internal/engine/stream_events_test.go`), `TestHITL_ParseCommandAcceptsFlattenedButtonReply` (`internal/hitl/approvals_test.go`).

Tests: `TestVoiceReplies_ConfigOnByDefaultWithGoogleTTSAndValidated`, `TestVoiceReplies_ConfigReachesTenantSnapshot` (`internal/config/voice_replies_test.go`), `TestVoiceReplies_SpeakRefusedWithoutPriceAndNeverCallsProvider`, `TestVoiceReplies_SpeakReservesAndSettlesBudget`, `TestVoiceReplies_DefaultSpeechPricesAreDatedAndPositive` (`internal/gateway/speech_test.go`), `TestVoiceReplies_GeminiSpeechInteractionsRequestShape`, `TestVoiceReplies_GeminiSpeechKeyNeverInURLOrError` (`internal/gateway/gemini/speech_test.go`), `TestVoiceReplies_SpeechWAVHeader` (`internal/ownermedia/wav_test.go`), `TestVoiceReplies_SendsSealedOggWhenEnabledAndInboundIsAudio`, `TestVoiceReplies_FallsBackToTextOnAnyFailure`, `TestVoiceReplies_ReloadAppliesLanguageAndVoiceRepliesWithoutRestart`, `TestVoiceReplies_SimulatorPolicyMirrorsRuntimeSpeechModel` (`internal/engine/voice_reply_test.go`).

## Agent E2: orders and catalog

- Paginated order PDFs: `orders.RenderOrderPDF` writes as many Letter pages as the items need (pure Go, no new module). Every page repeats the business name, heading, order metadata and table header and carries "Pagina N de M"; no item is dropped. Test: `TestOrderPDF_PaginatesLongOrdersWithHeaderAndPageNumbers` (`internal/orders/pdf_test.go`).
- Order PDF cleanup: sent PDFs live in `files/orders/<order prefix>-<16 hex>.pdf` (`orders.PDFDir`, `orders.PDFPrefix`). The retention sweep (`engine.Retain`, when `retention_days` > 0) removes `files/orders` files older than the window like `files/in`, and skips any file a pending or claimed outbox message still names. Ley 1581 erasure (`ordersSubjectHandler`) removes the PDFs of the subject's orders (`orders.EraseSubjectPDFs`) before it deletes the order rows. Tests: `TestRetention_RemovesOldOrderPDFsButKeepsQueuedOnes` (`internal/engine/retention_test.go`), `TestOrders_EraseSubjectPDFsRemovesOnlyTheSubjectsPDFs` (`internal/orders/orders_test.go`), `TestLey1581_ErasureRemovesOrderPDFs` (`internal/assemble/subjects_orders_test.go`).
- Catalog video autotag: `ownermedia.PosterFrame` copies the video into a private staging directory (under the tenant's `owner-send` spool) and extracts one JPEG frame with ffmpeg in the bubblewrap sandbox (file protocol and demuxer whitelists, 1 minute timeout, at most 5 MiB). The tagger stores it as `media/<item id>.poster.jpg`, a name the media reader already lets only the tagger job read (the reader is not widened), and tags it like an image, keyed by the video's content hash. Removing the video removes its poster. Without ffmpeg or bubblewrap, or when extraction fails, the video is skipped and logged as before; the run does not fail. Tests: `TestOwnerMedia_PosterFrameRunsConfinedAndReturnsJPEG`, `TestOwnerMedia_PosterFrameRealFFmpeg` (`internal/ownermedia/poster_test.go`, skips without ffmpeg or bubblewrap), `TestCatalogAutotag_TagsVideosFromPosterFrame`, `TestCatalogAutotag_SkipsVideosWhenPosterUnavailable` (`internal/catmedia/autotag_test.go`), `TestCatalogAutotag_PosterNameIsReadableByTaggerOnly` (`internal/catmedia/poster_reader_test.go`).
- Autotag writes check the media quota: the tag index rewrite and the poster write run `storage.CheckQuota` with the plan enforcer (`Tagger.Quota`, the same check as catalog uploads) under the media write lock. A refusal writes nothing and ends the run (counted as failed). Test: `TestCatalogAutotag_TagWritesCheckMediaQuota`.

## Agent E3: Google TTS default, reload, simulator, template tools

- Google TTS default: voice replies are on by default with `gemini/gemini-3.8-flash-tts` and voice `Kore`, through the Gemini Interactions API, with dated prices for `gemini-3.8-flash-tts` and `gemini-3.8-flash-lite-tts` (see "Voice replies"). Tests: `TestVoiceReplies_ConfigOnByDefaultWithGoogleTTSAndValidated`, `TestVoiceReplies_DefaultSpeechPricesAreDatedAndPositive`, `TestVoiceReplies_GeminiSpeechInteractionsRequestShape`, `TestVoiceReplies_GeminiSpeechKeyNeverInURLOrError`.
- Reload applies `language` and `voice_replies`: `Engine.Reload` swaps in a new tenant slot whose runtime rebuilds the context manager and the policy hook (shared speech model) from the new snapshot. Test: `TestVoiceReplies_ReloadAppliesLanguageAndVoiceRepliesWithoutRestart`.
- Simulator parity: the sandbox policy gets the same shared speech model as the runtime; the sandbox still sends nothing. Test: `TestVoiceReplies_SimulatorPolicyMirrorsRuntimeSpeechModel` (negative control: without the shared model the enabled case fails).
- Template tools: shop templates (`shop-general`, `zapateria`, `muebleria`, `cafeteria`, `distribuidora-pedidos`) list `order_draft_create`, `order_draft_update`, `order_status` and `suggest_related`; appointment templates (`salon-belleza`, `barberia`, `veterinaria`, `gimnasio`) list `appointment_request`; each adds a rules section on using them (a person still confirms). Only customer-tier read or internal-write tools: `send_options` and `send_order_pdf` are `EffectWriteSensitive` and `PublicToolEffectHook` denies them on public profiles, and staff/owner tools (`order_confirm`, `appointment_*` confirm/cancel, `owner_*`) have no profile in these templates. `hotel`, `restaurante` and `mesa-atencion` are unchanged. The template tests now parse against the real `assemble.CompiledToolCatalog`. Test: `TestCommunityTemplates_AllPassSchemaAndSyntheticEvals`.

## Agent E1: messaging reach

Review requests and campaigns (`scheduler.Outreach.Compose`): the 24h service window and the template requirement apply only to the Cloud API. On the linked-device bridge (`wa-bridge`) and the web relay the message goes out as text at any time; opt-out, consent, handoff, plan quota and dedup checks are unchanged. `DefaultTrustedFollowUpChannels` now keys the bridge by its real kind `wa-bridge` (it listed `wabridge`, so the bridge was never a trusted outreach channel). Follow-ups use the same rule. Tests: `TestReviews_LinkedDeviceAndWebRelayAskOutsideTheWindowWithoutTemplate` (`internal/scheduler/reviews_test.go`), `TestFollowUp_LinkedDeviceAndWebRelaySendOutsideTheWindowWithoutTemplate` (`internal/scheduler/followup_test.go`).

Campaigns send in the background: `StartCampaign` stores one pending row per recipient, adds a one-shot scheduler job `campaign_send` and returns the counts (`status: sending`). The job (`runtime.sendCampaignJob`) checks each row at send time (opt-out, consent, window/template per channel, plan quota) and hands it to the outbox, which retries delivery. A transient send failure keeps the row pending and fails the job, so the scheduler retries it with backoff; at 4 failures (`campaignSendAttempts`; column `campaign_sends.attempts`, migration `010_campaign_send_attempts.sql`) the row is skipped as `send_failed`. Opt-out is `opted_out`, a policy refusal `send_denied`. Job and rows are in the agent database, so a restart resumes. Progress: `GET /v1/agents/{agent}/campaigns/{campaign}`. Tests: `TestCampaigns_StartReturnsPendingAndTheBackgroundWorkerSends`, `TestCampaigns_TransientSendFailureIsRetriedUpToTheCap`, `TestCampaigns_PendingCampaignResumesAfterRestart`, `TestCampaigns_UntrustedChannelIsSkippedWithReasonCountsOnly`, `TestCampaigns_RepeatedKeyWhileSendingSchedulesOneJob` (`internal/engine/campaign_test.go`), `TestCampaigns_TransientFailureRetriesUntilTheCapThenSkips` (`internal/campaigns`), `TestAgentMigration010_CampaignSendAttempts`.

Advisor notices: an advisor without a direct chat is written to at the phone known for their contact, on the first enabled `wa-bridge` channel (text) or else the Cloud API. On the Cloud API (also after hybrid routing) only the approved template `advisors.notice_template` (optional `notice_language`, default `es_CO`; its one body parameter is the conversation id) is sent; without it the advisor gets push only and the engine logs once per tenant. Notices carry the conversation id and priority only. Tests: `TestAdvisors_NoticeReachesAdvisorWithoutADirectChat`, `TestAdvisors_NoticeTemplateIsValidatedAsACloudAPITemplate`.

## Read takeover and typing on the linked device

- A chat read on the business phone is left to the person who read it; the agent takes it back when a later message stays unread for one minute (`internal/engine/read_takeover.go`, `whatsapp.read_handoff`, default true; rules in `docs/whatsapp-topologies.md`). Reads live in `chat_reads` (agent migration `011_read_takeover.sql`) and leave with their conversation. Tests: `TestReadTakeover_UnreadMessageIsAnsweredAtOnce`, `TestReadTakeover_ReadBeforeTheAnswerLeavesTheChatToThePerson`, `TestReadTakeover_ReadDuringTheAnswerDropsIt`, `TestReadTakeover_ReadAfterTheAnswerHoldsTheNextMessage`, `TestReadTakeover_WaitRunsFromTheOldestUnreadMessage`, `TestReadTakeover_ReadWhileWaitingForAnApprovalDropsTheReply`, `TestReadTakeover_EchoHoldsTheChatUntilAMessageStaysUnread`, `TestReadTakeover_ManualHandoffIsNeverResumed`, `TestReadTakeover_IgnoredReads`, `TestReadTakeover_ConcurrentReadsAndMessages` (`internal/engine/read_takeover_test.go`), `TestRead_BridgeReadReachesTheObserver`, `TestRead_QueuedReadIsHandledBeforeALaterMessage` (`internal/channels/wabridge`), `TestReadReceipt_OnlyOwnDirectReadsReachTheCore`, `TestReadReceipt_NotAcknowledgedWhileTheCoreIsAway` (`cmd/whosqu-wa-bridge`), `TestAgentMigration011_ReadTakeover`.
- The typing indicator shows while the agent writes, is repeated every 10 seconds and is cleared at the end (`internal/engine/typing.go`). Only channels that implement `ext.Typer` show it: the bridge does, the Cloud API adapter does not. Tests: `TestTyping_ShownWhileTheAgentWritesAndClearedAfter`, `TestTyping_NotShownWhileAPersonHasTheChat` (`internal/engine/read_takeover_test.go`), `TestTyping_GoesOnlineAndOfflineAgain` (`cmd/whosqu-wa-bridge`).

## Hosted embeddings

`whosqu kb embeddings set` saves an embedding model in `runtime.yaml` and embeds the existing memories and documents; if the model does not answer, the previous configuration is restored. A model with a provider prefix (`gemini/gemini-embedding-2`) goes through the gateway with its budget; any other name uses the local brain. At activation, and then on the backfill interval, the runtime embeds in the background what has no vector yet, at most 32 knowledge chunks per run so that a large knowledge base does not use up the daily allowance. `WHOSQU_DEFAULT_EMBEDDINGS=MODEL:DIM` applies a model to every agent that does not configure one; an agent's own incomplete block is never replaced. `doctor` then fails for an agent with an incomplete block or whose provider or price is missing, and an invalid value stops the engine. A model that does not answer never blocks a reply: that search uses keywords only. Each query embedding counts as one daily AI request of the plan; one turn embeds its message once for both memory and documents. The search threshold for `gemini-embedding` is a proposed value, not a calibrated one. Tests: `internal/engine/embeddings_test.go`, `internal/rag/backfill_test.go`, `internal/gateway/embedding_model_test.go`, `cmd/whosqu/embeddings_test.go`.
