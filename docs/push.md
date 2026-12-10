# Mobile push

The push dispatcher accepts `approval.pending`, `handoff.started`,
`handoff.message`, `channel.degraded`, and `budget.warning`.

UnifiedPush and webhook targets receive an HTTPS POST with JSON fields `id`,
`kind`, `agent`, and `at` (RFC 3339). Use opaque event and agent IDs. ntfy
targets receive a generic title and message, with priority 4 for pending
approvals and channel degradation, 2 for budget warnings, and 3 for handoffs.

Webhook requests carry `X-Whosqu-Signature: t=<unix>,v1=<hex>`. The digest
is HMAC-SHA256 with the per-device secret over the decimal Unix timestamp,
a literal dot, and the original request body. Use `push.Verify` with the raw
body, current time, and a short clock tolerance. Verification compares the
digest in constant time and rejects timestamps outside the tolerance in
either direction. Receivers can deduplicate by event ID within that window.

Push servers can see delivery timing and the payload sent to them. Events
carry no conversation IDs, message text, names, or phone numbers. Treat
endpoint URLs and webhook keys as secrets.

The dispatcher coalesces deliveries for the same device, event kind, and agent
for ten seconds. It retries transient failures up to three times after the
initial attempt and calls the device removal callback on HTTP 404 or 410.
