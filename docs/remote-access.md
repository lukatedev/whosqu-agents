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

Use a server certificate valid for the hostname clients use. The listener requires TLS 1.3. The private key must be a regular file with no group or other permissions, such as mode `0600`. Symlinked keys are rejected.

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

Give each client a certificate issued by the configured client CA. Only clients presenting a certificate that validates against that CA can complete the handshake.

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
