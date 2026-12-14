# Mobile push

The push dispatcher accepts `approval.pending`, `handoff.started`,
`handoff.assigned`, `handoff.message`, `channel.degraded`, and `budget.warning`.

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

## Registration and delivery

A device registers push with `POST /v1/devices/{id}/push` and body
`{"kind":"unifiedpush"|"ntfy"|"webhook","endpoint":"https://..."}`, and removes it with
`DELETE /v1/devices/{id}/push`. Only the device itself or an unscoped studio caller may
do this, the token needs the `push` scope, and the endpoint must pass
`push.ValidateEndpoint`. Any other id (foreign or missing) answers the same 404. The
response carries `kind` and `host`; for `webhook` it also carries `secret` (hex), shown
once. Endpoints are never listed (the device list shows the host only), logged or audited.

The webhook secret is `push.DeriveSecret(master, deviceID, salt)`. The 32-byte master is
generated on first use and kept in the operator vault under
`WHOSQU_PUSH_WEBHOOK_MASTER`; it needs the secrets vault (a master key), otherwise webhook
registration answers 503. Registering again issues a new salt and so a new secret.

The app subscribes to the engine bus and enqueues content-free events (random event ID,
tenant as `agent`). Targets are the non-revoked devices of the event's tenant plus unscoped
studio devices that hold the `push` scope, and only for kinds their role may read on
`GET /v1/events` (one shared kind filter). A 404 or 410 from the push service deletes the
device's push row.
