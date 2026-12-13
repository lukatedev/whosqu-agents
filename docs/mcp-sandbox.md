# MCP helper sandbox

Stdio MCP helpers run under bubblewrap (`internal/mcp/sandbox`): `--unshare-all`, no host environment, only the pinned executable and files, read-only system libraries. By default a helper has **no network**.

## Per-server network opt-in

```yaml
# agents/<tenant>/runtime.yaml
mcp:
  web:
    command: /opt/helpers/webhook
    sha256: <hex>
    manifest: <hex>
    network: true
```

- Default `false`: behaviour unchanged. Only valid on `command` servers.
- Operator-level: `mcp` lives in `runtime.yaml`, written only by `PUT /v1/agents/{agent}/config` (`studio-unscoped`). It is not a client setting, so a client token cannot set or flip it.
- With `true`, bwrap keeps `--unshare-all` and adds `--share-net` plus read-only binds of `/etc/resolv.conf`, `/etc/hosts`, `/etc/nsswitch.conf`, `/etc/ssl`, `/etc/ca-certificates`, `/etc/pki` and `/usr/share/ca-certificates` when present. A symlink is bound through its target only if the target stays in `/etc`, `/run/systemd/resolve`, `/run/NetworkManager` or the CA directories; otherwise it is skipped. The host environment is still not inherited.
- Tools of a network server are never `EffectRead`: `read_tools` is ignored and they are `EffectExternal` (`write_tools` stays `EffectWriteSensitive`). Results are untrusted and taint the turn, so Rule-of-Two approval applies.
- Each start of a network helper writes an audit event (`stage=mcp_server_start`, `reason=network=true`); if the audit write fails the helper does not start.

## Risk

The engine does **not** filter helper egress. A network-enabled helper can reach any host, including loopback services and the cloud metadata address, because it shares the host network namespace. Enable it only for helpers that enforce their own HTTPS host allowlist and SSRF checks. An egress proxy is future work.
