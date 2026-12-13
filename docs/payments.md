# Payment reconciliation

A business can take payment proofs (screenshot or PDF) through the agent. The engine never approves a payment by itself: every proof goes to a person. A bank email can only make a review more urgent.

## Flow

1. The business configures the `payments:` block in `agent.yaml` and lists `payment_proof_submit` in the `tools` of the customer profile.
2. The agent asks the customer for the proof. When the customer has sent it, the agent calls `payment_proof_submit` with the method, amount, date, reference (when the proof shows one) and optionally `proof_ref`.
3. The tool stores a review with status `pending` and priority `normal`, and publishes `payment.review`. It tells the model only that the proof is waiting for a person; the model must not say the payment is confirmed.
4. A person decides in the panel (Payments tab) or through the admin API: `confirmed` or `rejected`. This is the only way a review leaves `pending`.
5. A confirmation email from a trusted bank sender is parsed by the operator (or a mail connector, for example a future Gmail MCP) and sent to `POST /v1/agents/{agent}/payments/confirmations`. If it matches a pending review, that review becomes `priority: high` and `payment.priority` is published (SSE and push). The status stays `pending`.

The match works in both directions: a bank email that arrives before the customer's proof is kept and matched when the proof is submitted.

## Configuration

```yaml
payments:
  currency: COP                  # ISO 4217, upper case, required
  methods:                       # 1 to 16
    - id: nequi                  # lower case letters, digits, _ and -; unique
      label: Nequi               # shown to people, at most 80 bytes
      instructions: Pay to the number on the invoice and send the screenshot.   # optional, at most 600 bytes
  trusted_senders:               # optional, at most 16 exact lower-case addresses
    - alertas@bank.example.test
```

The block is strict: an unknown key, a missing currency or method list, a duplicate id, an upper-case or wildcard sender, a display-name form, a domain-only entry or hostile text rejects the whole `agent.yaml` (and therefore the load or the admin write). With no `payments:` block, `payment_proof_submit` is not registered and the ingest route answers 400.

## Matching rule

A confirmation can raise a review only when all hold: the sender is exactly one of `trusted_senders` (compared after lower-casing and trimming; there is no domain, alias or wildcard matching); the review is `pending` and not yet matched; currency and amount are equal; and either both references exist and are equal (ignoring case, spaces and punctuation) or at least one is missing and the email date is within 72 hours of the date the customer reported. Two different references never match. One email raises at most one review (the oldest), and a review is raised at most once. Re-delivering the same email is a no-op.

## Tool

`payment_proof_submit`: effect `write_internal`, minimum trust `customer`, not allowed in jobs or subagents. It only inserts a pending row, sends nothing and calls nothing external, so taint rules are unchanged. Arguments: `method` (a configured id), `amount` (plain decimal in the configured currency), `paid_at` (YYYY-MM-DD, not in the future, at most a year old), `reference` (optional), `currency` (optional, must equal the configured one), `proof_ref` (optional). Tenant, profile, principal and conversation come from the invocation, never from arguments, and unknown arguments are rejected.

The proof must be an image or PDF attachment that the same customer sent in this same direct conversation (since its last reset). With no `proof_ref` the latest such attachment is used; a reference from another conversation, another customer or another agent is refused with the same error as one that does not exist. Limits per chat: 5 reviews per hour and 10 pending. Submitting the same proof twice returns the existing review (and queues no second event); a partial unique index on pending `(conversation_id, proof_ref)` enforces it even under concurrent submissions.

## Admin API

All routes are in `docs/api-v0.0.2.md` (Payments). Summary:

- `GET /v1/agents/{agent}/payments` and `GET .../payments/{payment}`: studio and client, read only. Client tokens and client devices get a redacted row (`id`, `status`, `priority`, `method`, `amount`, `currency`, `reference`, `paid_at`, `created_at`, `decided_at`): no principal, conversation, profile, proof, reviewer or note. Studio keeps the full row.
- `POST .../payments/{payment}/decision`: unscoped studio only, `{"decision":"confirmed|rejected","note":""}`. Device scope `approvals`.
- `POST .../payments/confirmations`: unscoped studio only. The response is the same 202 `{"accepted":true}` for a trusted or untrusted sender, a match or no match, so the route reveals nothing about the trusted list or the open reviews.

Events `payment.review` (queued, or decided) and `payment.priority` (raised) reach studio and client streams and push. They carry identifiers and a short reason only; never amounts, references or names.

## Data and privacy

Tables `payment_reviews` and `payment_confirmations` in `agent.db` (migration `005_payments.sql`). A confirmation stores the parsed sender, amount, currency, reference and a SHA-256 of the subject; no email body or subject text is kept. Confirmations that never matched are deleted after 90 days. Confirmations from untrusted senders are stored (so they can be audited) but never raise anything.

Ley 1581: the subject export has a `payments` section with that contact's reviews (only when there are any); erasure deletes them, and the confirmations matched to them, inside the normal erasure that records the request in the privacy ledger; merging two contacts moves the reviews. `migratev1` is not affected: the legacy engine has no payment data. The proof file itself is the inbound attachment and is removed by the existing file erasure.

## Security notes

- Fail closed: invalid config, unknown method or currency, a proof that is not this chat's, or a missing payments block all deny.
- Identity from the invocation only. Review ids are per-agent: another agent's id is a 404 indistinguishable from a missing one.
- Decisions are recorded with the deciding token or device id in `decided_by` and in the hash-chained admin audit log (which passes through the redactor).
- Customer-controlled text (`reference`, file name, note) is data; clients must render it as text.
- The proof file is not served by the admin API in this version; operators open it from the customer's inbound files or the chat.
