# Remote admin access

Remote admin access is opt-in through `$WHOSQU_HOME/engine.yaml`. A missing file leaves it disabled. The file must be regular, owned by the daemon user, and neither group- nor world-writable. Symlinks are rejected. Use an explicit listen IP and port.

## VPN

Bind to the daemon's Tailscale or WireGuard address. The listener requires the address to be assigned to an up interface named `tailscale*` or `wg*`. VPN mode relies on the VPN for encryption. Restrict peer access with VPN ACLs and host firewall rules.

```yaml
admin:
  remote:
    enabled: true
    mode: vpn
    listen: "100.64.0.10:8443"
    allowed_hosts: [admin.example.net, "100.64.0.10"]
```

## TLS

Use a server certificate valid for the hostname clients use. The listener requires TLS 1.3. The private key must be a regular file with no group or other permissions, such as mode `0600`. The certificate and the client CA file must be regular files that group and other cannot write. All three must be owned by the daemon user or root, and symlinks are rejected.

```yaml
admin:
  remote:
    enabled: true
    mode: tls
    listen: "192.0.2.10:8443"
    allowed_hosts: [admin.example.net]
    tls:
      cert_file: /etc/whosqu/server.pem
      key_file: /etc/whosqu/server-key.pem
```

## Mutual TLS

`client_ca_file` without `require_client_cert: true` is a configuration error, so mutual TLS is never silently off. Give each client a certificate issued by the configured client CA. Only clients presenting a certificate that validates against that CA can complete the handshake.

```yaml
admin:
  remote:
    enabled: true
    mode: tls
    listen: "192.0.2.10:8443"
    allowed_hosts: [admin.example.net]
    tls:
      cert_file: /etc/whosqu/server.pem
      key_file: /etc/whosqu/server-key.pem
      client_ca_file: /etc/whosqu/client-ca.pem
      require_client_cert: true
```

The Host allowlist checks exact names or IPs to limit DNS rebinding. List each name or IP clients actually use, without a port. Host checks supplement authentication. Remote requests require device tokens even with mTLS, unless the operator explicitly permits static tokens with `allow_static_tokens: true`.

## What the remote listener serves

With `enabled: true` the daemon serves a second listener next to the loopback one, with the
same routes, timeouts and graceful shutdown (open event streams end first). An invalid
`engine.yaml` stops startup. The panel is never served remotely. A request whose Host is not
in `allowed_hosts`, or is a loopback name, is refused with 403 before authentication.

Static admin tokens (`wsq_...`) get the ordinary 401 on this listener unless
`allow_static_tokens: true`. Devices authenticate with short-lived `wsd_` tokens instead.

## Device enrollment

An operator mints a one-time code (valid 5 minutes). Both routes below are unauthenticated,
limited per source (IPv6 by /64; 429 with `Retry-After`). Pairing also has a global cap against code guessing; token refresh has none and its own buckets, take at most 8 KiB of strict
JSON. Bootstrap failures, including oversized bodies, share the same 401 response to keep
codes and device credentials indistinguishable. All binary fields are unpadded base64url.
Authenticated routes use the body limits and 413 response in the [API contract](api-v0.0.2.md).

1. `POST /v1/devices/pair` with `{code,name,public_key,signature}`: the Ed25519 signature is
   over `whosqu-device-pair-v1\n<normalized code>\n<canonical unpadded base64url public key>`.
   The verifier decodes the public key and re-encodes it as base64url text for the signed
   message. Code normalization uppercases, removes dashes and Unicode whitespace, and
   maps O to 0 and I or L to 1. Returns the device.
2. `POST /v1/devices/token` with `{device_id}` returns `{nonce,expires_at}` (60 s). Then send
   `{device_id,nonce,signature}` with the signature over
   `whosqu-device-token-v1\n<device_id>\n<nonce>` to get `{token,expires_at}` (15 minutes).

Role, scope and tenant rules are those of the admin tokens; the device capability scopes
(`events`, `read`, `handoff`, `approvals`, `push`, `write`) only narrow them. Each route needs
one scope: `GET /v1/events` events, the push routes push, approval decisions approvals,
handoff routes handoff, a short allowlist of benign GETs (status, agent list and summary, profiles, routes, usage, report, approvals, conversations, devices) read, everything else write, including every other GET (config, policy, logs, exports and the WhatsApp pairing QR). Approvals are still decided
only by an unscoped studio caller.

`GET /v1/devices` and `DELETE /v1/devices/{id}`: an unscoped studio sees and revokes all
devices, a tenant-bound studio those of its tenant, a client token the client devices of its
tenant, a client device only itself, a lead none. Foreign and missing ids answer the same 404.

An event stream ends when its device token expires or the device is revoked (checked on every
heartbeat). The stream cap applies per device, so refreshing a token does not add streams.
