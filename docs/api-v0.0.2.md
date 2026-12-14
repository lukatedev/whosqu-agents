# Frozen HTTP and SSE contract v0.0.2

Only additive changes are permitted within 0.0.2. Clients must ignore unknown response fields and event kinds. Preserve the wire names, types, units, status codes and visibility rules below. The URL prefix is `/v1`.

## Transport and authentication

Default local base URL is `http://127.0.0.1:7878`. The local listener binds only to loopback IPs or localhost. Requests need a loopback IP or case-insensitive localhost Host (with optional port, using bracketed IPv6 when specifying a port). A separately enabled remote listener serves the same API. VPN mode serves HTTP on an IP bound to an up interface whose name starts with `tailscale` or `wg`. TLS mode serves HTTPS with TLS 1.3 minimum and can require a client certificate verified against a configured CA. A client certificate does not replace bearer authentication. Remote Host must match the configured allowlist after optional numeric port removal. DNS matching lowercases and strips one trailing dot. IP literals are compared as lowercase text, so use the configured spelling. Loopback Host authorities are rejected remotely. Host rejection is 403 with `{"error":"forbidden host"}`, including on public routes.

Send `Authorization: Bearer <credential>`. The scheme is case-insensitive and surrounding whitespace on the credential is trimmed. Static tokens have prefix `wsq_` followed by 32 random bytes in lowercase hex, are returned at issuance, and have no automatic expiry. Revocation invalidates them. The remote listener rejects static tokens with the ordinary 401 by default unless the operator enables them. Device access tokens have prefix `wsd_` followed by 32 random bytes in unpadded base64url and expire after 15 minutes. Up to five current tokens are retained per device. Device revocation invalidates all of them and removes push registration.

### Roles and capabilities

- `studio-unscoped` means role `studio`, scope `unscoped`, and an empty tenant. `studio` may also be scoped to one tenant.
- `lead` is unscoped and read-only. `client` always belongs to one tenant. Devices can be studio or client.
- A route’s comma-separated roles are its registered role predicate. Handler restrictions are called out below. The device scope column is an additional exact capability check for device tokens. `write` does not imply any other capability. A dash denotes a public route.
- Authorization checks device capability first (403), then rejects a foreign `{agent}` on tenant-scoped credentials with 404 `not found`, then checks the role (403). After the role check, every route with an invalid or absent `{agent}` returns 404 `{"error":"not found"}`. Create and onboard take the new ID in the request body and are exempt. IDs are 1–64 ASCII characters, starting and ending with a lowercase letter or digit, with hyphens also allowed in the interior. Tenant-scoped callers can access engine-wide status, branding, events, and the role-appropriate device routes. Other routes without `{agent}` are forbidden to them.

### Status and body conventions

Success is HTTP 200, except payment confirmation ingest, which answers 202. JSON handlers emit `Content-Type: application/json; charset=utf-8` and `X-Content-Type-Options: nosniff`. The API error envelope is:

```json
{"error":"not found"}
```

| Status | Meaning |
| --- | --- |
| 200 | Success, including saved changes with optional `reload_error` when the live reload fails |
| 202 | Accepted: payment confirmation ingest only |
| 400 | Malformed JSON, validation failure or operation-specific bad input |
| 401 | Missing, invalid, expired, disallowed or revoked credential, or generic device bootstrap rejection |
| 403 | Host, role, capability, plan or operation denied |
| 404 | Missing or concealed resource |
| 405 | Router method mismatch, with `Allow` |
| 409 | Conflict, including busy lifecycle or duplicate resources |
| 413 | Request body, policy spec or upload exceeds its size limit |
| 429 | Attempt, stream or pairing-session limit, or upstream model throttling |
| 500 | Internal failure, normally `internal error`, or `auth failure` for credential lookup |
| 501 | Key verifier unavailable |
| 502 | Provider could not verify key |
| 503 | Backend, engine, vault, store, stream or webhook component unavailable, or retryable model failure |

After Host validation, unmatched paths return 404 `{"error":"not found"}` and method mismatches return 405 `{"error":"method not allowed"}` with `Allow`. The router handles both without credential checks and may redirect to canonical paths. Registered GET patterns also match HEAD through the router. Tables enumerate explicit registrations.

Send JSON objects with one value and only known request fields. The general request body limit is 1 MiB (1,048,576 bytes). Device code, pair and token bodies are capped at 8 KiB (8,192 bytes). On authenticated routes the body limit applies after authorization, including trailing bytes and requests without a declared length. Over-limit bodies return 413 `{"error":"request body too large"}`. Public pair and token deliberately return the same 401 for oversized and malformed requests as for other bootstrap rejections, keeping those failures indistinguishable. Rate limiting can still return 429. Policy PUT takes up to 256 KiB of raw policy text. Simulation has that same limit on the embedded spec. KB upload allows up to 5 MiB decoded and 7,006,892 bytes of JSON.

Unless stated otherwise, routes have no query parameters and requests without a listed body need no body. JSON blocks give synthetic typed examples. A key listed as optional may be omitted. Nullable keys can be present with JSON null. All `*_micro_usd` money amounts are integers in millionths of a USD. Timestamps marked RFC 3339 are strings in UTC and may have fractional seconds where the wire type is a time value. Unix ms fields are integer milliseconds since the Unix epoch. Where shown, `reload_error` is an optional string meaning the write succeeded but the live engine did not reload it.

## Engine and branding

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/status | studio,lead,client | read |
| GET | /v1/branding | studio,lead,client | read |
| GET | /v1/events | studio,lead,client | events |
| POST | /v1/pause | studio-unscoped | write |
| POST | /v1/resume | studio-unscoped | write |

**Status** returns engine health plus caller `role` and `scope`. Tenant scope filters only `tenants`; the global fields still appear. Tenant map keys are agent IDs. Each tenant has an effective `paused` boolean and a `pause` object with the four source flags. `channels` uses `type/account` keys and string statuses `active`, `connected`, or detail-prefixed `restarting: `, `disconnected: ` and `failed: `. Optional `mcp` maps server names to `ok` or a string starting with `error: `. `brain_state` is `running`, `starting`, `idle`, `failed`, `stopped` or `unconfigured`. Optional `sandbox_error` is a string. With no engine the entire response is just `ok`, `role`, `scope`.

```json
{"ok":true,"global_paused":false,"sandbox_ok":true,"brain_running":false,"brain_state":"idle","role":"client","scope":"tenant","tenants":{"shop":{"name":"shop","plan":"starter","paused":false,"pause":{"global":false,"config":false,"studio":false,"client":false},"channels":{}}}}
```

**Branding** accepts optional `lang` (passed to the branding provider). All response fields are strings, potentially empty. The SVG and theme values go through sanitization.

```json
{"brand_name":"","logo_text":"","accent_color":"","secondary_accent_color":"","support_url":"","notice":"","logo_svg":""}
```

**Global pause and resume** set the global switch and return `{"paused":true}` and `{"paused":false}` respectively. No engine gives 503. The events route is specified below.

## Devices and pairing

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| POST | /v1/devices/pair | public | - |
| POST | /v1/devices/token | public | - |
| POST | /v1/devices/codes | studio-unscoped | write |
| GET | /v1/devices | studio,client | read |
| DELETE | /v1/devices/{id} | studio,client | write |
| POST | /v1/devices/{id}/push | studio,client | push |
| DELETE | /v1/devices/{id}/push | studio,client | push |

**Create code** requires a static unscoped studio credential even though the declared device scope is `write`. Client codes require an existing tenant. Studio codes have tenant scope when a valid existing tenant is supplied and unscoped reach when `tenant_id` is empty or omitted. Omitted, null or empty scopes default to events, read, handoff and push. Explicit scopes are deduplicated and sorted; the supported names are `events`, `read`, `handoff`, `approvals`, `push`, `write`. Invalid role, missing client tenant or scopes give 400. Unknown tenant gives 404. A device caller gives 403. Response adds a one-use code and RFC 3339 expiry (5 minutes). Code and both public bootstrap routes send `Cache-Control: no-store`.

```json
{"role":"client","tenant_id":"shop","scopes":["events","read"]}
```

```json
{"role":"client","tenant_id":"shop","scopes":["events","read"],"code":"01234-56789","expires_at":"2030-01-01T00:05:00Z"}
```

**Pair** sends the code, a name trimmed to 1–64 bytes without control characters, a 32-byte Ed25519 public key and a 64-byte Ed25519 signature. Both binary fields use unpadded base64url. The signature is over these exact bytes, using LF between the three lines and no final LF:

```text
whosqu-device-pair-v1
<normalized code>
<canonical unpadded base64url text of decoded public key>
```

Uppercase the code, remove hyphens and Unicode whitespace, and map O→0 and I/L→1. The result must have ten characters from `0123456789ABCDEFGHJKMNPQRSTVWXYZ`. The verifier rejects known small-order encodings of the decoded Ed25519 public key, then re-encodes those bytes to build the signed message. Pairing consumes the code atomically with registering the device. A key already registered cannot pair again. For example, using the synthetic code `o1234-56789`, sign UTF-8 bytes of `"whosqu-device-pair-v1\n0123456789\n" + base64url(publicKey)`.

```json
{"code":"o1234-56789","name":"Desktop","public_key":"<encoded public key>","signature":"<encoded signature>"}
```

Pair returns one Device; list returns `{"devices":[Device]}`. Device fields `tenant_id`, `last_seen`, `revoked_at`, and `push` are optional. All three time fields are RFC 3339. Push metadata is included only when listing with a readable registration. Pairing returns the device ID for future login.

```json
{"id":"dev_example","name":"Desktop","role":"client","scope":"tenant","tenant_id":"shop","scopes":["events","read"],"created_at":"2030-01-01T00:01:00Z","last_seen":"2030-01-01T00:02:00Z","push":{"kind":"webhook","host":"push.example.invalid"}}
```

**Token** is a two-request exchange. First send:
```json
{"device_id":"dev_example"}
```
An empty or absent nonce selects this phase and signature must be empty or absent. The ID must be nonempty and at most 64 bytes. The challenge response has the same shape for unknown, revoked and active devices. The nonce is opaque unpadded base64url (16 random bytes, an 8-byte big-endian expiry in Unix ms, and a 32-byte device-bound HMAC). It lasts 60 seconds.

```json
{"nonce":"<returned nonce>","expires_at":"2030-01-01T00:03:00Z"}
```

Send the returned text verbatim as nonce and sign UTF-8 bytes of `"whosqu-device-token-v1\n" + device_id + "\n" + nonce` with the paired Ed25519 key. Use unpadded base64url for the signature. The verified nonce is single-use; if exchange fails, start a fresh challenge. Reuse the device ID and key for subsequent exchanges.

```json
{"device_id":"dev_example","nonce":"<returned nonce>","signature":"<encoded signature>"}
```

```json
{"token":"<device access token>","expires_at":"2030-01-01T00:17:00Z"}
```

Both `expires_at` strings are RFC 3339. Pair and token reject all handler failures with 401 `unauthorized`. Default rate limits use the connection source IP (IPv6 grouped by /64), independently for each route: pair 30 per source and 300 globally per minute, token 60 per source per minute. Limit responses are 429 `too many requests` with `Retry-After: 60` (seconds).

**List and revoke** visibility: unscoped studio sees all, tenant studio sees its tenant’s devices, static client sees its tenant’s client devices, and a client device sees only itself. Lists include revoked devices and sort newest first (ID breaks ties). Revoke returns `{"ok":true}`, including repeat revocations of a visible device. Missing or concealed IDs give 404.

**Push registration** allows a device to manage its own target, a static unscoped studio to manage any active device, and an unscoped studio device with both push and write to manage other devices. Other target access, missing IDs and revoked targets give 404 after route authorization. POST replaces the target. Supported kinds are `unifiedpush`, `ntfy`, `webhook`. Endpoint must be HTTPS, at most 2,048 bytes, with no userinfo or fragment and no special-use literal IP. An ntfy URL requires one non-empty topic segment other than `.` and `..`. Invalid registration gives 400, and an unavailable webhook master gives 503.

```json
{"kind":"webhook","endpoint":"https://push.example.invalid/inbox"}
```

```json
{"kind":"webhook","host":"push.example.invalid","secret":"<hex webhook key>"}
```

`secret` is returned only on webhook registration. DELETE returns `{"ok":true}`, including when there was no registration. See push delivery below.

## Agents and configuration

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents | studio,lead | read |
| POST | /v1/agents | studio-unscoped | write |
| GET | /v1/agents/{agent} | studio | read |
| DELETE | /v1/agents/{agent} | studio-unscoped | write |
| POST | /v1/agents/{agent}/reload | studio | write |
| GET | /v1/agents/{agent}/config-view | studio-unscoped | write |
| GET | /v1/agents/{agent}/config | studio-unscoped | write |
| PUT | /v1/agents/{agent}/config | studio-unscoped | write |

**List** returns agent summaries. `profiles` is a count, `paused` is effective pause, and optional `error` indicates an unreadable agent configuration (other summary fields are then zero-valued).

```json
{"agents":[{"id":"shop","name":"shop","timezone":"UTC","plan":"starter","paused":false,"profiles":1}]}
```

**Create** and **onboard** are aliases. Provide `id`; name defaults to ID, timezone to UTC, plan to starter. Creates a public `customer` profile. Invalid ID or config and unknown plan (when a catalog is configured) give 400. An existing loadable agent gives 409.

```json
{"id":"shop","name":"shop","timezone":"UTC","plan":"starter"}
```

```json
{"id":"shop","name":"shop","plan":"starter","reload_error":"Configuration saved. The engine could not reload it."}
```

**Detail** gives a safe summary. The `paused` boolean is the logical OR of the four flags in `pause`. Missing agent gives 404.

```json
{"id":"shop","name":"shop","timezone":"UTC","plan":"starter","paused":false,"pause":{"global":false,"config":false,"studio":false,"client":false},"profiles":[{"id":"customer","kind":"public"}]}
```

**Delete** returns `{"deleted":"shop"}`, with 404 for an absent agent and 409 for lifecycle conflicts. If an earlier delete failed after staging the data, the agent directory is gone but `agents/.deleting-<agent>` remains; repeating the DELETE then reaches the handler, finishes the erasure and returns the same body, while every other route still gives 404. **Reload** returns `{"reloaded":"shop"}` or 503 when the engine is unavailable, 404 for an absent agent, or 409 for a busy lifecycle operation.

**Config GET** and **config-view GET** return the same outer shape. Config GET returns raw YAML. Config-view masks values for keys containing secret, token, key or password and returns 400 for invalid YAML or aliases. Missing configuration gives 404 on both. Config PUT takes `{"yaml":"<agent YAML>"}`, validates and replaces the configuration, returning `{"ok":true}` with optional `reload_error`. Invalid configuration gives 400.

```json
{"agent":"shop","yaml":"name: shop\n"}
```

## Profiles, policy, routing and channels

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/profiles | studio,client | read |
| PUT | /v1/agents/{agent}/profiles/{profile} | studio-unscoped | write |
| DELETE | /v1/agents/{agent}/profiles/{profile} | studio-unscoped | write |
| GET | /v1/agents/{agent}/profiles/{profile}/policy | studio-unscoped | write |
| PUT | /v1/agents/{agent}/profiles/{profile}/policy | studio-unscoped | write |
| POST | /v1/agents/{agent}/profiles/{profile}/policy/simulate | studio-unscoped | write |
| GET | /v1/agents/{agent}/routes | studio | read |
| POST | /v1/agents/{agent}/routes | studio-unscoped | write |
| DELETE | /v1/agents/{agent}/routes/{number} | studio-unscoped | write |
| GET | /v1/agents/{agent}/channels | studio | write |
| GET | /v1/agents/{agent}/whatsapp | studio-unscoped | write |
| PUT | /v1/agents/{agent}/whatsapp | studio-unscoped | write |
| PUT | /v1/agents/{agent}/channels/{type}/{account} | studio-unscoped | write |
| DELETE | /v1/agents/{agent}/channels/{type}/{account} | studio-unscoped | write |
| POST | /v1/agents/{agent}/channels/wa-bridge/{account}/pair | studio-unscoped | write |
| GET | /v1/agents/{agent}/channels/wa-bridge/{account}/pair | studio-unscoped | write |

**Profiles GET** returns 404 for missing agent. Studio rows have the first shape; clients in either billing mode receive the second shape. Arrays in both views are always arrays.

```json
{"profiles":[{"id":"customer","kind":"public","tools":[],"collections":[],"channels":[],"models":[],"approvers":[],"owner_reserve_percent":0,"grounding":false,"thinking":"","unattended_search":false}]}
```

```json
{"profiles":[{"id":"customer","kind":"public","channels":[],"tool_count":0,"grounding":false,"unattended_search":false}]}
```

Profile PUT upserts and changes only nonempty kind and supplied non-null arrays. Empty arrays clear the respective list. Invalid profile ID or resulting configuration gives 400. DELETE removes the profile, gives 404 if missing, or 400 if the resulting configuration is invalid. Missing configuration gives 404 on both. Both return `{"ok":true}` with optional `reload_error`.

```json
{"kind":"public","tools":[],"collections":[],"channels":[],"models":[]}
```

**Policy GET** returns `{"exists":false,"spec":null,"yaml":""}` when the agent/profile exists and has no policy. Otherwise it returns `exists:true`, the spec object, and a redacted YAML string. PUT accepts raw YAML (JSON document syntax with the same keys is accepted), validates and saves canonical YAML. It returns `{"ok":true}` with optional `reload_error`. Spec version is 2. The example includes the full field vocabulary to show types. A rule uses the applicable constraint blocks; they may be omitted on input and are null in the GET view when unset. Tool map keys are exact tool names or `mcp:<server>:*`. The quota integers are calls per turn, calls per hour and micro-USD per turn (zero means unlimited).

```json
{"version":2,"default_decision":"deny","tools":{"sample":{"decision":"deny","reason":"sample","paths":{"args":["file"],"roots":["data"]},"egress":{"args":["url"],"allow_hosts":["example.invalid"],"allow_ports":[443]},"exec":{"arg":"command","allow":{"sample":{"deny_flags":["--sample"]}}},"quotas":{"max_calls_per_turn":1,"max_calls_per_hour":2,"max_cost_micro_usd_per_turn":100}}}}
```

**Simulate policy** uses a supplied spec object or, for missing/null spec, the stored policy or its default. `tool` is required, `args` defaults to an empty object, `tainted` defaults false, and optional `trust` is capped by profile trust. It performs a decision evaluation without executing the tool or enforcing quotas. Unknown tools evaluate with a fail-closed tool definition. Custom policy decisions use `allow`, `ask_human` and `deny`; simulation serializes the evaluated decision. All policy routes give 404 for missing or invalid profile or missing agent. PUT and simulate give 400 for invalid submitted policy and 413 for excessive spec size. Simulate also gives 400 for missing tool or invalid trust. Invalid stored policy on read/simulate gives 500.

```json
{"tool":"sample","args":{},"tainted":false,"trust":"customer","spec":null}
```

```json
{"decision":"deny","reason":"sample","tool_known":false}
```

**Routing rules** use the row shape below as POST body. `match` is `chat`, `group`, `sender`, `channel` or `default`. `channel`, `account` and `value` are optional when empty and depend on the match. GET and both writes return the routes array (can be null); both writes can add `reload_error`. DELETE takes a one-based integer position; invalid position syntax or a value below 1 is 400 and out of range is 404. Invalid runtime configuration submitted by POST gives 400. GET can return default runtime routes when no runtime document exists.

```json
{"routes":[{"match":"default","profile":"customer"}]}
```

**Channels GET** returns only type, account and optional disabled (true when present). PUT upserts by type and account path values; request fields are optional and default to false and nil. `options` is a channel-specific JSON object. DELETE gives 404 for absent account/type. Writes validate the runtime configuration (400 on validation failure) and return `{"ok":true}` with optional `reload_error`.

```json
{"channels":[{"type":"wa-bridge","account":"main","disabled":true}]}
```

```json
{"disabled":false,"options":{}}
```

**WhatsApp** PUT accepts only the three top-level string settings shown below, and GET/PUT return these plus `accounts` containing configured `wa-bridge` and `cloudapi` entries, including disabled accounts. All shown response keys are present. PUT may add `reload_error`. Topology is `wabridge`, `cloudapi`, or `hybrid`; empty or omitted removes the topology override. Channel references use `type:account`; hybrid requires both references and different channel types. The runtime’s optional boolean `echo_handoff` defaults true and is preserved when editing an existing nonempty topology. The HTTP view has no `echo_handoff` field and PUT rejects it. Missing tenant gives 404; invalid topology/config on write gives 400.

```json
{"topology":"hybrid","agent_outbound_channel":"cloudapi:main","human_takeover_channel":"wa-bridge:main","accounts":[{"type":"wa-bridge","account":"main","disabled":false},{"type":"cloudapi","account":"main","disabled":false}]}
```

**Bridge QR pairing** POST starts or reuses a pending session and GET polls it. The QR string may be empty. State is `pending`, `paired`, `failed` or `expired`. Expiry is RFC 3339, three minutes after start. Terminal sessions clear the QR and remain available for about ten minutes. No session on GET or unavailable pairer capability on POST gives 404. At eight pending sessions, starting another gives 429.

```json
{"state":"pending","qr":"","expires_at":"2030-01-01T00:03:00Z"}
```

## Pause and business settings

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| POST | /v1/agents/{agent}/pause | studio,client | write |
| POST | /v1/agents/{agent}/resume | studio,client | write |
| GET | /v1/agents/{agent}/business | studio,client | write |
| PUT | /v1/agents/{agent}/business | studio,client | write |
| GET | /v1/agents/{agent}/client-settings | studio,client | read |
| PUT | /v1/agents/{agent}/client-settings | studio,client | write |

Pause and resume return `{"paused":true}` and `{"paused":false}`; these report the requested operation, while status/detail report effective state. Studio resume clears the studio and client switches. Client resume gives 403 during a global, configuration or studio pause. An unavailable engine gives 503.

**Business** GET returns defaults when no saved business exists. PUT takes and returns the business object, replacing it, and may add `reload_error` to the response. All top-level business fields are emitted. FAQ can be null or an array of objects with string `question` and `answer`. Hours has all seven keys and each day always has boolean `closed`; `open` and `close` are optional local `HH:MM` strings. Validation errors give 400. For a client, PUT compares the full normalized result to current settings and gives 403 if any changed key falls outside the plan allowlist.

```json
{"name":"shop","description":"","address":"","phone":"","payment_methods":"","delivery_info":"","hours":{"monday":{"closed":true},"tuesday":{"closed":true},"wednesday":{"closed":true},"thursday":{"closed":true},"friday":{"closed":true},"saturday":{"closed":true},"sunday":{"closed":true}},"faq":[{"question":"Where is the guide?","answer":"In the help menu."}],"tone":""}
```

**Client settings** GET returns the same business keys under `settings`, plus effective `billing_mode` and an `editable` array. Studio can edit the whole business whitelist. Clients can edit its intersection with their plan’s allowlist, in either billing mode. PUT merges a nonempty `settings` object, limited to exactly those business keys. Unknown keys or invalid values give 400; supplying a disallowed key as a client gives 403 even if its value is unchanged. PUT returns the updated view with optional `reload_error`.

```json
{"settings":{"description":"Demo"}}
```

```json
{"billing_mode":"studio_hosted","editable":["description"],"settings":{"name":"shop","description":"Demo","address":"","phone":"","payment_methods":"","delivery_info":"","hours":{"monday":{"closed":true},"tuesday":{"closed":true},"wednesday":{"closed":true},"thursday":{"closed":true},"friday":{"closed":true},"saturday":{"closed":true},"sunday":{"closed":true}},"faq":null,"tone":""}}
```

## Billing modes, logs and usage

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/logs | studio | write |
| GET | /v1/agents/{agent}/usage | studio,lead,client | read |
| GET | /v1/agents/{agent}/usage/cloudapi | studio,lead,client | write |
| GET | /v1/agents/{agent}/report | studio,lead,client | read |
| GET | /v1/agents/{agent}/budget | studio | write |
| PUT | /v1/agents/{agent}/budget | studio-unscoped | write |

Only a catalog plan with exact billing mode `byok` enables key management and detailed usage for clients. Missing catalog, agent or plan lookup and zero or unknown mode resolve to `studio_hosted` for these checks. Studio and lead retain their allowed detailed views in both modes. Client settings editing is separately controlled by `client_allowed_settings`. The catalog’s `PlanSpec` is not returned by any route. Its fields are `name` and `billing_mode` strings, `client_allowed_settings` string array, request/tool counts `daily_ai_requests` and `daily_tool_calls`, `daily_cost_micro_usd`, integer `guest_share_percent` and `owner_reserve_percent`, integer storage limits `db_max_mb` and `media_max_mb`, and integer `max_profiles`.

**Logs** accepts `n` from 1 to 500, default 50 for absent/invalid values. Rows descend by ID. Optional `principal_hmac`, `model`, `tool`, `reason` and `error` are strings; `at` is Unix ms. Missing store yields 503.

```json
{"logs":[{"id":1,"at":1893456000000,"profile":"customer","stage":"turn","decision":"allow"}]}
```

**Usage** detailed view accepts `days` from 1 to 365 (default 30 on absence or invalid input), uses a UTC-derived inclusive date cutoff and orders by descending day. `day` is YYYY-MM-DD, requests and token fields are counts. Hosted clients instead receive the second shape for the current tenant-local day, ignore `days`, and get 404 if the agent cannot be loaded because it is absent. The limit is floored at zero. Usage percent is integer, capped at 100, and zero when the limit is zero. Positive limits use the plan request counter; zero limit shows the day’s rollup request count.

```json
{"billing_mode":"byok","usage":[{"day":"2030-01-01","model":"sample","requests":1,"input_tokens":10,"output_tokens":5,"cost_micro_usd":20}]}
```

```json
{"billing_mode":"studio_hosted","requests_used":1,"requests_limit":20,"usage_percent":5}
```

**Cloud API usage** accepts `months` from 1 to 24, default 2 on absence or invalid input. Returns per-account monthly usage in tenant billing timezone. `account` and `phone_number_id` are optional strings. Count fields are integers. `price` and `cost_micro` are nullable. The unit for `price.amount_micro` and `cost_micro` is one millionth of `price.currency`. `price.date` is the rate-card date string, `market` a calling-code string. Hosted clients receive only account, phone_number_id, month, timezone, service_messages and template_messages. Missing agent yields 404 after opening the tenant store; unavailable store gives 503.

```json
{"cloudapi":[{"account":"main","phone_number_id":"sample-id","month":"2030-01","timezone":"UTC","service_messages":1,"free_tier":0,"billable_service":1,"reported_by_meta":1,"unpriced_billable":0,"price":{"market":"","amount_micro":12,"currency":"USD","date":"2030-01-01"},"cost_micro":12,"template_messages":0,"template_billable_by_meta":0}]}
```

**Report** accepts `month` (YYYY-MM, defaults to current UTC month). The input is passed to the date-prefix query without format validation. Returns aggregates, including zeros when no rows match. Hosted clients omit `cost_micro_usd`.

```json
{"agent":"shop","month":"2030-01","requests":1,"cost_micro_usd":20}
```

**Budget** GET returns the runtime budget. PUT replaces it and returns the validated budget, with optional `reload_error`. All six budget fields are optional on the wire when zero. Daily and monthly USD are decimal USD and token ceilings are integer counts. Negative money or token ceilings give 400; zero ceilings are uncapped. Reserve percent accepts 0–90 and zero uses the runtime default of 25. A nonpositive warning percentage defaults to 80. Other validation errors give 400.

```json
{"daily_usd":1.25,"monthly_usd":20,"daily_tokens":1000,"monthly_tokens":20000,"owner_reserve_percent":20,"warn_percent":80}
```

## Support requests

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/support-requests | studio-unscoped | write |
| POST | /v1/support-requests/{request}/done | studio-unscoped | write |

GET accepts optional exact `status`, returns up to 200 newest first or an empty array with no engine. Kinds are `plan_upgrade`, `storage_compaction` and `other`. Status is `open` or `done` per stored value. `principal_id` and `done_at` are optional. Both time fields are RFC 3339. Mark-done returns `{"done":true}` or 404 for a nonmatching request and 503 without engine.

```json
{"requests":[{"id":"req_demo","tenant_id":"shop","profile_id":"customer","kind":"other","text":"Demo request","status":"done","created_at":"2030-01-01T00:00:00Z","done_at":"2030-01-01T00:01:00Z"}]}
```

## Template queue

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| POST | /v1/agents/{agent}/cloudapi/templates | studio | write |
| GET | /v1/agents/{agent}/cloudapi/templates/{key} | studio | write |

POST queues a Cloud API template; account and chat ID must be nonblank. Name matches `^[a-z0-9_]{1,512}$` and language matches `^[a-z]{2,3}(_[A-Z]{2})?$`. At most 100 parameters are accepted. Each must be nonblank, at most 1,024 Unicode code points, with no LF, tab or run of five spaces. Key is optional; empty generates a key and an unprefixed supplied key is given the `template:` prefix. Parameters is an array of strings. POST returns `{"key":"template:demo"}`, 400 for any enqueue error or 503 without engine. GET requires that prefix (400 otherwise), returns 404 for a missing outbox item, or 503 without store. Status is `pending`, `claimed`, `sent` or `dead`. Fields `platform_id`, `error` and `sent_at` are optional. Created and sent times are Unix ms.

```json
{"account":"main","chat_id":"chat-demo","key":"demo","name":"sample","language":"en","parameters":[]}
```

```json
{"key":"template:demo","state":"sent","platform_id":"msg-demo","attempts":1,"created_at":1893456000000,"sent_at":1893456001000}
```

## Approvals

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/approvals | studio,client | read |
| POST | /v1/agents/{agent}/approvals/{approval} | studio-unscoped | approvals |

GET returns pending rows. Clients receive secret-redacted args and summary; redacted args can become a JSON string if redaction breaks JSON syntax. Other fields have the same shape. POST takes `{"approve":true}` and returns the decided row. The route requires unscoped studio and the handler forbids execution approvals (403, owner direct chat only). Missing approval gives 404; decision errors such as an expired approval give 400. Both routes can give 503 with no tenant store. Channel/account/chat_id may be empty when the source conversation cannot be found. `args` is a JSON value (possibly null). `decided_by` and `decided_at` are optional. Both time fields are RFC 3339. The list shows pending state and a successful decision returns approved or denied. An omitted approve value is false.

```json
{"approvals":[{"id":"approval-demo","state":"pending","profile":"customer","channel":"","account":"","chat_id":"","principal":"contact-demo","tool":"sample","args":{},"args_hash":"sample","summary":"","execution":false,"expires_at":"2030-01-01T00:05:00Z"}]}
```

## Payments

The engine never confirms a payment. The agent's `payment_proof_submit` tool creates a `pending` review; only a person moves it to `confirmed` or `rejected`. A confirmation email from an exactly matching trusted sender raises a matching pending review to `priority: "high"` and nothing else. See docs/payments.md.

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/payments | studio,client | read |
| GET | /v1/agents/{agent}/payments/{payment} | studio,client | read |
| POST | /v1/agents/{agent}/payments/{payment}/decision | studio-unscoped | approvals |
| POST | /v1/agents/{agent}/payments/confirmations | studio-unscoped | write |

GET list returns `{"payments":[...]}`, high priority first, then newest first, at most 200. Optional query `status` (`pending`, `confirmed`, `rejected`) and `priority` (`normal`, `high`); any other value gives 400. An agent without a payments block returns an empty list. GET one returns the row, or 404 for an unknown id (including an id of another agent). Row fields: `id`, `status`, `priority`, `method`, `amount` (decimal string), `amount_minor` (integer, hundredths), `currency`, `reference`, `paid_at` (RFC 3339), `profile`, `principal`, `conversation_id`, `proof_ref`, `proof_name`, `proof_mime`, `confirmation_matched` (boolean), `created_at` (RFC 3339), and, once decided, `decided_at` (RFC 3339), `decided_by` (token or device id) and `note`. `reference`, `proof_name` and `note` are untrusted text. Additive note: for a client token or client device the row carries only `id`, `status`, `priority`, `method`, `amount`, `currency`, `reference`, `paid_at`, `created_at` and `decided_at`; the other fields are studio only.

POST decision takes `{"decision":"confirmed"|"rejected","note":"optional, at most 500 bytes"}` and returns the decided row. Only an unscoped studio credential may decide (403 otherwise, clients are read-only). Any other decision value or unknown field gives 400, an unknown review gives 404, and a review that is no longer pending gives 409.

POST confirmations takes `{"sender","received_at","amount","currency","reference","subject"}`: `sender` a plain address, `received_at` RFC 3339, `amount` a plain decimal (number or string, no separators or symbols), `currency` an ISO 4217 code, `reference` optional, `subject` optional and stored only as a hash. Every well-formed request answers 202 `{"accepted":true}` whether the sender is trusted, whether it matched a review, and whether it was a repeat; malformed input gives 400. An agent without a payments block gives 400.

```json
{"payments":[{"id":"pay_demo","status":"pending","priority":"high","method":"nequi","amount":"125000.00","amount_minor":12500000,"currency":"COP","reference":"TX-9981","paid_at":"2030-01-01T00:00:00Z","profile":"customer","principal":"contact-demo","conversation_id":"conv-demo","proof_ref":"media-demo","proof_name":"proof.png","proof_mime":"image/png","confirmation_matched":true,"created_at":"2030-01-01T12:00:00Z"}]}
```

## Orders and appointments

Additive in v0.0.2. A customer builds a draft order with the agent's `order_draft_create` tool; unit prices come from the agent's catalog files, never from the model. Appointments are requested with `appointment_request` (inside business hours, no overlap with a requested or confirmed one). People move both along fixed state machines through the PUT routes below.

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/orders | studio,client | read |
| GET | /v1/agents/{agent}/appointments | studio,client | read |
| PUT | /v1/agents/{agent}/orders/{order}/status | studio,client | write |
| PUT | /v1/agents/{agent}/appointments/{appointment}/status | studio,client | write |

GET orders returns `{"orders":[...]}`, newest first, at most 200; optional query `status` (`draft`, `confirmed`, `paid`, `shipped`, `delivered`, `cancelled`), any other value gives 400. Row fields: `id`, `status`, `items` (array of `sku`, `variant`, `name`, `qty`, `unit_price` in minor units, hundredths), `total` (decimal string), `total_minor`, `currency`, `notes` (untrusted customer text), `created_at`, `updated_at` (RFC 3339) and, for studio only, `conversation_id` and `contact_id`. GET appointments returns `{"appointments":[...]}` by start time, at most 200; optional `status` (`requested`, `confirmed`, `cancelled`, `done`). Row fields: `id`, `status`, `service`, `starts_at`, `ends_at`, `notes`, `created_at`, `updated_at` and, for studio only, `conversation_id` and `contact_id`.

PUT status takes `{"status":"..."}` and returns the updated row. A client token may only set `cancelled` (on its own agent); any other target gives 403 and needs a studio token. Allowed order moves: `draft` to `confirmed` or `cancelled`; `confirmed` to `paid`, `shipped` or `cancelled`; `paid` to `shipped` or `cancelled`; `shipped` to `delivered`. Allowed appointment moves: `requested` to `confirmed` or `cancelled`; `confirmed` to `cancelled` or `done` (confirming needs a start time in the future). Any other move, or an unknown status, gives 400; an unknown id (including an id of another agent) gives 404. The bus events `order.created`, `order.status` and `appointment.requested` carry ids and a status code only and reach studio and client event streams.

```json
{"orders":[{"id":"ord_demo","status":"draft","items":[{"sku":"DEMO-1","variant":"M","name":"Demo shirt","qty":2,"unit_price":4500000}],"total":"90000.00","total_minor":9000000,"currency":"COP","notes":"","created_at":"2030-01-01T12:00:00Z","updated_at":"2030-01-01T12:00:00Z"}]}
```

## Segmented campaigns

Additive in v0.0.2. A campaign is one message to the contacts of a segment. Studio tokens only (a client or lead token gets 403; a studio token scoped to another agent gets the same 404 as for a missing agent).

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| POST | /v1/agents/{agent}/campaigns | studio | write |
| GET | /v1/agents/{agent}/campaigns/{campaign} | studio | read |

POST takes `{"key":"navidad","segment":{...},"text":"...","template":"promo_navidad","template_language":"es_CO","dry_run":false,"confirm":true}`; unknown fields give 400. `segment` needs at least one filter and the filters combine with AND: `vip` (true or false), `order_status` (`draft`, `confirmed`, `paid`, `shipped`, `delivered` or `cancelled`: the contact has an order in that status), `contacted_within_days` (1 to 3650, last conversation activity) and `tag` (see the contacts section). `text` is required (at most 1000 bytes); `template` is optional and used outside the 24h window of a Cloud API conversation. `key` (optional, 1 to 48 lowercase letters, digits, hyphens or underscores) makes the request idempotent: the campaign id is `cmp_<key>`, and repeating the request sends nothing twice. Without a key the id is random.

`dry_run: true` returns `{"dry_run":true,"recipients":3}` (plus `"capped":true` at 500) and stores and sends nothing. Sending needs `confirm: true`; without it, and without `dry_run`, the answer is 400. Only contacts who accepted the agent's current privacy notice (`consent` configured in runtime.yaml; with no notice nobody is selected), did not opt out and are customers or unknown contacts (never staff, owner or system) are selected, at most 500, each in its most recent direct conversation. Every message goes through the outbox and plan quotas: inside the 24h service window as text, outside it only as the approved template and only to a contact who opted in; groups, untrusted channels and conversations in handoff are skipped, and an opt-out after selection is still honoured when the message is queued. A plan quota refusal ends the batch. The send answers `{"dry_run":false,"recipients":3,"campaign":{"id":"cmp_navidad","status":"done","total":3,"queued":2,"skipped":1,"pending":0,"skipped_reasons":{"opted_out":1}}}`; GET status returns the `campaign` object. Responses and the audit log carry counts only: no contact ids, names, phone numbers or message text.

```json
{"dry_run":false,"recipients":3,"campaign":{"id":"cmp_navidad","status":"done","total":3,"queued":2,"skipped":1,"pending":0,"skipped_reasons":{"opted_out":1}}}
```

## Sales report

Additive in v0.0.2. `GET /v1/agents/{agent}/reports/sales` (studio and client; a client or scoped studio token only on its own agent, other tenants and unknown agents give the same 404; a lead token gets 403) returns the latest daily report of the background sales analyst (`analyst` in agent.yaml, off by default): `{"report":{"day":"2026-12-14","created_at":"2026-12-15T04:55:00Z","metrics":{...}}}`, or `{"report":null}` while none exists. `metrics` has `conversations`, `drafts` (orders started), `confirmed`, `conversion_percent`, `top_products` (`sku`, `name`, `qty`, at most 5, units of confirmed orders), `unanswered`, `abandoned`, `handoffs_started`, `handoffs_returned`, `handoffs_open`, `reviews` and `review_avg`. Counts, catalog product codes and one average only: no message text, names, contact ids or order notes.

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/reports/sales | studio,client | read |

## Knowledge base

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/kb | studio | write |
| POST | /v1/agents/{agent}/kb/ingest | studio | write |
| POST | /v1/agents/{agent}/kb/upload | studio | write |
| DELETE | /v1/agents/{agent}/kb/{document} | studio | write |

GET lists unique documents visible through owner profiles. Ingest processes configured owner collections from the inbox, returning the same document array. Upload ingests one file with AI assistance and returns a bare document object; failed evaluation can produce a draft. Document status is `draft`, `ready`, `failed` or `disabled`. The report is an optional string of JSON text. Upload accepts `filename` or `file_name` (both may be supplied if they agree), a valid collection ID and standard base64 content. Filenames are single local basenames, max 255 bytes, with no leading dot, backslash or NUL, ending (case-insensitively) in txt, md, csv, html, htm, pdf, docx, xlsx or pptx. Input and collection errors give 400, an existing inbox filename gives 409, and size errors give 413. A backend failure may leave the upload in the inbox for explicit ingest retry. DELETE returns `{"deleted":true}` or 404 for an absent/inaccessible document. All operations require an owner profile (403) and a working backend (503).

```json
{"collection":"help","filename":"guide.txt","content":"SGVsbG8="}
```

```json
{"documents":[{"id":"doc-demo","collection":"help","title":"guide.txt","sha256":"<hex content hash>","status":"draft"}]}
```

## Contacts and subject rights

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/contacts | studio | write |
| GET | /v1/agents/{agent}/contacts/{contact}/export | studio | write |
| PATCH | /v1/agents/{agent}/contacts/{contact} | studio | write |
| DELETE | /v1/agents/{agent}/contacts/{contact} | studio | write |
| PUT | /v1/agents/{agent}/contacts/{contact}/vip | studio,client | write |
| PUT | /v1/agents/{agent}/contacts/{contact}/tags | studio | write |

Contacts are ordered by newest creation first (up to 200). All contact time fields are Unix ms, with optional `consent_at` and `opt_out_at`.

```json
{"contacts":[{"id":"contact-demo","display_name":"","trust":"customer","created_at":1893456000000,"vip":false}]}
```

Export, patch and delete accept optional `platform` and `kind`. Without platform, the trimmed path value is the exact contact primary key and kind is ignored. With platform, find exactly one contact by platform and identity value, optionally restricted to kind. Trim all three, lowercase platform and kind, and normalize `wa-bridge`, `cloudapi` and `whatsmeow` to `whatsapp`. Absent or ambiguous contacts give 404. Patch takes a nonempty `name` to rename and an optional `opt_out` boolean to opt out or back in. Both may be omitted (or null). Returns `{"contact":"contact-demo","updated":true}`. Delete erases subject data and returns `{"contact":"contact-demo","erased":true}`. These routes can give 503 for an unavailable store.

VIP flag: `PUT /v1/agents/{agent}/contacts/{contact}/vip` takes `{"vip":true}` or `{"vip":false}` (the field is required and no other field is accepted) and returns `{"contact":"contact-demo","vip":true}`. It accepts the same optional `platform` and `kind` as patch. Studio and client tokens may call it (a client or scoped studio token only on its own agent; other tenants and unknown contacts give the same 404). A VIP contact's inbound messages publish `customer.priority` and escalations from them get handoff priority `high`. The flag changes neither trust nor tools. The contact list rows carry `vip`.

Segment tags: `PUT /v1/agents/{agent}/contacts/{contact}/tags` takes `{"tags":["mayorista"]}` (the field is required; an empty list clears the tags; at most 20 tags of 1 to 32 lowercase letters, digits, hyphens or underscores) and returns `{"contact":"contact-demo","tags":["mayorista"]}`. Studio tokens only. Tags only select the recipients of a campaign; they change neither trust nor tools.

```json
{"name":"Demo","opt_out":true}
```

Export wraps a handler-keyed object. Additional registered handlers can contribute sections of arbitrary JSON type. Sections are included when the handler returns a non-nil result. These are built-in section shapes:

```json
{"tenant":"shop","principal":"contact-demo","sections":{"contact":{"contact":[{"id":"contact-demo","display_name":"","trust":"customer","consent_at":null,"consent_version":null,"intl_consent_at":null,"opt_out_at":null,"name_corrected_at":null,"created_at":1893456000000}],"identities":null,"approvals":null,"usage":null,"decisions":null},"conversations":{"conversations":[],"messages":[]},"core_tables":{"jobs":[],"proactive_sends":[],"plan_sender_counters":[],"support_requests":[]},"memory":[],"files":{"inbound_files":null}}}
```

- `contact.contact` rows contain string `id`, `display_name`, `trust`, nullable string `consent_version`, and integer Unix ms `created_at` plus nullable Unix ms `consent_at`, `intl_consent_at`, `opt_out_at` and `name_corrected_at`. Identity rows contain strings `platform`, `kind`, `value`. The other arrays expose SQL-column-keyed approvals, usage and audit rows respectively. These arrays can be null when empty. Time columns are Unix ms, with null for SQL NULL. JSON columns such as `args_json` are encoded as strings.
For the three SQL row arrays under `contact`, these are the column keys, including nullable columns. `execution` is an integer flag. All time columns here are Unix ms. Token fields are integer counts.

```json
{"id":"approval-demo","turn_id":"turn-demo","call_id":"call-demo","profile_id":"customer","principal_id":"contact-demo","tool":"sample","args_json":"{}","args_hash":"sample","args_summary_redacted":"","requested_by":"contact-demo","state":"pending","decided_by":null,"expires_at":1893456300000,"decided_at":null,"consumed_at":null,"created_at":1893456000000,"execution":0}
```

```json
{"id":1,"reservation_id":null,"day":"2030-01-01","profile_id":"customer","profile_kind":"public","principal_id":"contact-demo","conversation_id":"conv-demo","model":"sample","purpose":"turn","input_tokens":10,"cached_tokens":0,"output_tokens":5,"thinking_tokens":0,"cost_micro_usd":20,"price_date":"2030-01-01","created_at":1893456000000}
```

```json
{"id":1,"at":1893456000000,"profile_id":"customer","principal_id":"contact-demo","principal_hmac":"sample","turn_id":"turn-demo","stage":"turn","model":"sample","tool":"","decision":"allow","reason":"","input_tokens":10,"output_tokens":5,"error":"","prev_hash":"","row_hash":"sample"}
```

- `conversations.conversations` rows contain string `id`, `channel`, `account`, `chat_id`, `group_id`, `profile_id` and Unix ms `created_at`, `last_activity_at`. `messages` contain string `id`, `conversation_id`, `role`, `parts_json` and Unix ms `created_at`.
- `core_tables.jobs` rows contain `id`, `kind`, `profile_id`, `payload_json`, `cron`, `timezone`, `state`, `created_at`. Proactive send rows contain `id`, `created_at`, `profile_id`, `channel`, `account`, `chat_id`, `state`. Counter rows contain date string `day`, string `kind`, integer `count`. Optional `support_requests` rows contain `id`, `profile_id`, `kind`, `text`, `status`, `created_at`, `done_at`. These are SQL values, with Unix ms for time columns and JSON null for SQL NULL.
- `files.inbound_files` is a string array or null. `memory` rows use these exact keys. `tags` can be null, `valid_from` and `valid_to` are RFC 3339, and a zero `valid_to` means still valid. `score` is a JSON number. `provenance` is a trust string.

```json
{"id":"mem-demo","layer":"semantic","title":"Demo","content":"Sample","tags":[],"scope":"private","owner":"customer","provenance":"owner","valid_from":"2030-01-01T00:00:00Z","valid_to":"0001-01-01T00:00:00Z","score":0}
```

## Conversations and handoffs

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/conversations | studio | read |
| GET | /v1/agents/{agent}/conversations/{conversation}/messages | studio | read |
| GET | /v1/agents/{agent}/handoffs | studio | handoff |
| POST | /v1/agents/{agent}/handoffs/{conversation} | studio | handoff |
| POST | /v1/agents/{agent}/handoffs/{conversation}/messages | studio | handoff |
| DELETE | /v1/agents/{agent}/handoffs/{conversation} | studio | handoff |
| PUT | /v1/agents/{agent}/handoffs/{conversation}/assign | studio | handoff |

Conversations sorts by newest activity (up to 100). `group_id` and `principal_id` are optional. Messages returns the first 200 by ascending sequence and an empty array for an unknown conversation. Times are Unix ms. Parts preserve the stored JSON (normally an array), with standard attachment keys converted to snake_case. Parts may have `text`, `attachment`, `tool_call`, `tool_result`, and `signature` (standard base64 bytes) and always carry `trust` when stored as a standard part. Trust values are strings `untrusted`, `customer`, `staff`, `owner`, `system`. Tool calls have string `id`, `name` and arbitrary JSON `args`. Tool results use the same fields as Ask below.

```json
{"conversations":[{"id":"conv-demo","channel":"wa-bridge","account":"main","chat_id":"chat-demo","profile_id":"customer","last_activity_at":1893456000000}]}
```

```json
{"messages":[{"id":"msg-demo","role":"user","parts":[{"text":"Demo","trust":"customer"}],"created_at":1893456000000}]}
```

Attachment fields use snake_case. `size` is bytes, `seconds` is seconds, `width` and `height` are pixels, and `handle_token` is an optional string. Other attachment keys are always emitted by the standard encoder.

```json
{"ref":"media-demo","name":"demo.txt","mime":"text/plain","path":"","caption":"","size":4,"seconds":0,"width":0,"height":0}
```

Handoff list returns active handoffs (`handoffs` can be null). `started` is RFC 3339, `received` is an integer count, and `cause` is `operator`, `request` or `escalation`. `priority` is `high` when the contact is VIP or the message was detected urgent, else `normal`; `out_of_hours` is true when the handoff started while the business hours (business profile `hours`, agent time zone) said closed. Start returns `{"started":true}` on transition or false if already active. Reply takes text and an optional idempotency key, returns `{"sent":true}` on queueing and 400 for reply errors (including inactive handoff or opt-out). Release returns `{"released":true}`. Each handoff row also carries `assigned_to`, the principal of the staff advisor it was given to or an empty string. Assign (`PUT .../handoffs/{conversation}/assign`, studio only: clients do not manage handoffs) takes `{"principal":"<contact id>"}` and returns `{"assigned":true,"conversation":"...","principal":"..."}`; it can reassign. The principal must be a staff contact of the path agent: any other contact (customer, owner, unknown), an empty principal, an unknown field or a conversation with no active handoff gives 400 and changes nothing. It publishes `handoff.assigned` with reason `manual`. Start, reply, release and assign return 404 for an unknown conversation. Release on a known conversation with no active handoff returns 500. All routes here require the tenant store (503).

```json
{"handoffs":[{"conversation":"conv-demo","channel":"wa-bridge","account":"main","chat":"chat-demo","profile":"customer","cause":"operator","started":"2030-01-01T00:00:00Z","received":0,"priority":"normal","out_of_hours":false}]}
```

```json
{"text":"Demo reply","key":"reply-demo"}
```

## Provider keys

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| GET | /v1/agents/{agent}/keys | studio,client | write |
| GET | /v1/agents/{agent}/keys/{provider} | studio,client | write |
| PUT | /v1/agents/{agent}/keys/{provider} | studio,client | write |
| POST | /v1/agents/{agent}/keys/{provider}/verify | studio,client | write |
| DELETE | /v1/agents/{agent}/keys/{provider} | studio,client | write |

All five routes return 403 `keys are managed by the provider` for a hosted client. BYOK clients and studio can use the supported provider identifiers returned by list (`gemini`, `anthropic`, `openai`, `opencode-go`). Studio alone receives the `keys` array of vault references on list. The individual GET returns one provider row, with `configured:false` if absent. PUT trims and requires a nonempty key string, verifies it and stores it on success; access is checked again after verification, so a plan that becomes studio hosted meanwhile gives 403 and nothing is stored. The successful PUT response includes the vault `ref` for studio only. Verify reads and checks the stored key, returns 404 if it cannot read the stored key, and returns `{"provider":"<supported provider>","verified":true}` on success. DELETE returns `{"deleted":true}` on successful removal. Unsupported provider on individual routes gives 400. PUT and verify can return 501 when verification is unconfigured or 502 when the provider cannot verify the key. PUT, verify and delete return 503 without a vault. List and GET with no vault report no configured keys.

```json
{"providers":[{"provider":"<supported provider>","configured":false}],"keys":[]}
```

```json
{"key":"<provider credential>"}
```

```json
{"provider":"<supported provider>","ref":"<vault reference>","stored":true}
```

## Onboarding and direct Ask

| Method | Path | Roles | Device scope |
| --- | --- | --- | --- |
| POST | /v1/agents/onboard | studio-unscoped | write |
| POST | /v1/agents/{agent}/onboarding/client-token | studio-unscoped | write |
| POST | /v1/agents/{agent}/ask | studio-unscoped | write |
| POST | /v1/agents/{agent}/simulate | studio,client | write |

Onboard uses the create request and response described above. **Client token** takes optional `name`, defaulting to `client-` plus the tenant ID. The trimmed name must be 1–120 bytes. The resulting principal has role client and tenant scope. Token creation errors are surfaced as 400. The response always includes the new bearer and its record, which has optional `revoked_at` and an always-populated `tenant_id` on this route. Both time fields are RFC 3339.

```json
{"name":"Client app"}
```

```json
{"record":{"id":"record-demo","name":"Client app","role":"client","scope":"tenant","tenant_id":"shop","created_at":"2030-01-01T00:00:00Z"},"token":"<static bearer credential>"}
```

**Simulate** (roles studio and client; a client token only on its own agent) runs a sandboxed conversation: `{"messages":[{"text":"..."}],"profile":"<id>","model":"fake"|"real"}`. `messages` has 1 to 10 entries of 1 to 2000 characters; `profile` is optional and must be a public or customer profile of the agent (else 400, identical for unknown and non-customer-facing ids); `model` defaults to `fake` (offline, no cost) and `real` is for studio tokens only (a client gets 403) and is billed to the agent budget through the normal gateway. Unknown body fields (identity, trust, principal) give 400. At most 12 calls a minute per agent (429). The turns run on a throwaway database: nothing reaches conversations, contacts, memory, payments, handoffs or the outbox, and only one `simulation` audit row is written. The identity is a synthetic principal minted by the engine (untrusted for public profiles, customer for customer profiles). Tools with an effect other than `read` are never executed. Response: `{"profile","model","cost_micro_usd","turns":[{"message","reply","status","tool_calls":[{"name","effect","outcome"}]}]}` where `outcome` is `ran` (read tool, against the empty sandbox), `simulated` (allowed but not executed) or `blocked` (policy, trust, approval or unknown tool). No engine or an engine without simulator gives 503.

**Ask** requires nonempty `profile` and nonblank `message` (400); `sender` is optional. Runs a turn without external delivery. No engine gives 503. An unknown profile gives 404; upstream rate limiting or retryable failures surface as 429 or 503 through the common classifier. `status` is `ok`, `handoff` or `pending_approval`. `approval_id` and `tool_results` are optional. `tool_calls` is a string array or null. Usage counts are integers, with optional `cached_tokens` and `thinking_tokens`. `output_tokens` excludes thinking tokens. Each tool result has string `call_id`, `name`, `content`, `trust` and optional boolean `is_error`.

```json
{"profile":"customer","sender":"demo","message":"Show the guide."}
```

```json
{"reply":"Demo reply","tool_calls":["sample"],"tool_results":[{"call_id":"call-demo","name":"sample","content":"Demo","trust":"system"}],"cost_micro_usd":20,"usage":{"input_tokens":10,"output_tokens":5},"escalated":false,"status":"ok"}
```

## Server-sent events

**GET /v1/events** is the authenticated stream registered in the engine table. Optional `agent` filters an unscoped stream. A syntactically valid agent filter does not require an existing tenant. A tenant-bound caller defaults to its own agent and gets 404 if it supplies a foreign filter. Invalid unscoped filters get 404. An invalid tenant-scoped principal with no tenant would give 403. No hub or a closed hub gives 503 `event stream unavailable`. Cap rejection gives 429 `too many event streams` and `Retry-After: 5` seconds.

Response is 200 with `Content-Type: text/event-stream`, `Cache-Control: no-store`, `X-Accel-Buffering: no`, `X-Content-Type-Options: nosniff`. First frame is `retry: 3000\n: connected\n\n`. The server flushes each frame, with a 10-second per-frame write deadline. Idle heartbeat is `: hb\n\n` every 15 seconds by default. Credentials are revalidated on the same cadence even during busy streams. Expiry, revocation, invalidation or lookup failure closes the stream. Shutdown and failed writes also end it.

```text
id: demo-42
event: agent.status
data: {"id":"demo-42","kind":"agent.status","agent":"shop","reason":"paused","at":"2030-01-01T00:00:00Z"}

```

`kind` and `at` (RFC 3339) always appear. Every other field is an optional string, omitted when empty: `id`, `agent`, `profile`, `channel`, `account`, `conversation`, `reason`, `ref`. Lead frames omit `conversation` and omit `ref` on ordinary events. Synthetic `stream.gap` frames include `ref` for every role. Every ordinary bus frame gets the same ID in the SSE field and JSON object. Only routing identifiers and short codes are included.

| Event kind | Recipients | Published fields beyond kind, at and ordinary id |
| --- | --- | --- |
| message.inbound | studio, client | agent, profile, channel, account, conversation |
| message.outbound | studio, client | agent, channel, account |
| approval.pending | studio, client | agent, profile, channel, account, conversation, ref with approval ID |
| approval.resolved | studio, client | agent, reason approved or denied, ref with approval ID. Engine resolutions may include profile, channel, account and conversation. Admin decisions omit those. |
| agent.status | studio, lead, client | agent, reason paused or resumed on effective pause change |
| channel.degraded | studio, lead, client | agent, channel, account, reason. Bridge codes are undecryptable_burst, hosted_lid_session, logged_out, recovered or unknown. |
| budget.warning | studio, lead, BYOK client | agent, reason threshold_ followed by integer percent, ref with YYYY-MM-DD budget day (omitted for lead) |
| payment.review | studio, client | agent, profile, conversation, reason submitted (a proof was queued) or confirmed or rejected (a person decided), ref with review ID |
| payment.priority | studio, client | agent, profile, conversation, reason matched, ref with review ID of the review a trusted bank confirmation raised |
| customer.priority | studio, client | agent, profile, conversation, channel, account, reason `vip` or `urgent`; never message text, names or the matched keyword |
| order.created | studio, client | agent, conversation, reason `draft`, ref with order ID; never items, amounts or names |
| order.status | studio, client | agent, conversation, reason the new status, ref with order ID |
| appointment.requested | studio, client | agent, conversation, reason `requested`, ref with appointment ID |
| handoff.started | studio, client | agent, profile, conversation, reason admin, request, escalation or echo; request and escalation may add `,priority_high` and `,out_of_hours` (a handoff out of hours notifies at the normal handoff priority, with the note in the operator alert). Channel/account appear when supplied by the engine. |
| handoff.assigned | studio, client | agent, profile, conversation, reason `auto` (advisor routing) or `manual` (assign route), ref with the advisor's principal id; never message text or names. Channel/account appear when supplied by the engine. |
| handoff.message | studio, client | agent, profile (admin), conversation |
| handoff.released | studio, client | agent, profile (admin), conversation, reason admin |
| message.echo | studio, client | agent, profile when set, channel, account, conversation |
| policy.denied | studio | agent, profile, conversation when set, reason tool_policy or tool_unavailable |
| turn_done | studio | Defined bus kind, with no production publisher in core. Generic bus envelope if published. |
| turn_failed | studio | Defined bus kind, with no production publisher in core. Generic bus envelope if published. |
| stream.gap | all stream roles | reason overflow, ref with dropped event count as decimal string, no id |
| stream.reset | all stream roles | reason refetch, no id |

Studio receives all bus kinds subject to the tenant filter. Lead and client use allowlists. The client billing filter is decided when the stream opens and `budget.warning` is checked again for each frame (replayed ones included), so a client whose plan becomes studio hosted stops receiving it on a stream that is already open.

For reconnect, retain the latest processed ordinary event ID per subscription filter. Put it in the HTTP `Last-Event-ID` header using the same filter and a valid bearer (renew a device token as needed). Empty or absent header subscribes to live events only. IDs are `<epoch>-<decimal sequence>`, with a global increasing sequence within each hub epoch. Treat them as opaque. Server replays matching events strictly after the cursor in sequence order. Malformed IDs, a different epoch, a future sequence, or eviction of any newer event in a relevant tenant ring trigger `stream.reset` instead of replay. The eviction test includes events that would have been filtered by kind. A numeric hole alone can come from filters.

The default replay ring is 256 events per tenant, queue is 128 per subscriber, and the caps are 64 streams total and four per static token ID or device ID. Device token rotation shares the device’s slots. When the queue (including replay) overflows, it drops oldest entries and emits `stream.gap` before remaining queued frames. Both control events carry no SSE ID field and do not advance the cursor.

```json
{"kind":"stream.gap","reason":"overflow","ref":"3","at":"2030-01-01T00:00:00Z"}
```

```json
{"kind":"stream.reset","reason":"refetch","at":"2030-01-01T00:00:00Z"}
```

Use events to invalidate local state. Refetch the authoritative HTTP views on gap/reset, discard an unusable cursor on reset, and continue consuming live frames. On transport failure, retry with backoff (initial stream hint 3,000 ms) and honor Retry-After on 429. Replay is bounded and in memory.

## Push delivery and webhook authentication

Push covers `approval.pending`, `handoff.started`, `handoff.assigned`, `handoff.message`, `channel.degraded`, `budget.warning`, `payment.review`, `payment.priority` and `customer.priority`. Delivery targets active devices of the event tenant and unscoped studio devices. The target needs `push` and the same role/billing kind visibility as SSE. Sending is best effort and coalesces per device, kind and tenant for ten seconds. A 2xx is success. A 404 or 410 removes the registration. Network errors, 429 and 5xx can be retried up to three times with jitter and a receiver Retry-After capped at 30 seconds. HTTPS delivery checks resolved addresses and does not follow redirects.

UnifiedPush and webhook POST `application/json` with exactly these four always-present fields. `id` is an opaque push ID generated separately from SSE IDs. `at` is an RFC 3339 UTC time string (can include fractions).

```json
{"id":"push-demo","kind":"approval.pending","agent":"shop","at":"2030-01-01T00:00:00Z"}
```

Ntfy POSTs plain UTF-8 text `Open Whosqu to view an update.` with `Title: Whosqu` and `Priority: 5` for payment priority and customer priority, `4` for approval pending, channel degraded or payment review, `2` for budget warning, and `3` otherwise.

Webhook adds `X-Whosqu-Signature: t=<seconds>,v1=<hex MAC>`. Hex-decode the returned registration secret to obtain the 32-byte HMAC key. Extract `t` as canonical base-10 signed integer Unix **seconds**, and require exactly 64 hex characters after `,v1=`. Compare the decoded MAC in constant time with HMAC-SHA256 over the exact bytes `ASCII(t) + "." + raw HTTP body`. Verify the original body bytes before parsing or reserializing JSON. The reference verifier requires a nonempty key and a nonnegative tolerance and rejects timestamps skewed past or future by more than that tolerance in whole seconds. The receiver chooses the tolerance. This check does not record replay state.
