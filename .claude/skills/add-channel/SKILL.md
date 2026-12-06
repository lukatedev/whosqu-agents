---
name: add-channel
description: Add a messaging channel adapter to whosqu-agents. Use when integrating a new transport (chat platform, website relay).
---

# Add a channel

Contract: `ext.Channel` and `ext.ChannelFactory` in `pkg/ext/channel.go` (frozen). Optional capabilities: `Typer`, `Reporter`, `Pairer`.

1. New package `internal/channels/<name>/` modelled on `internal/channels/webrelay` (outbound-only) or `cloudapi` (webhook). Use the shared helpers in `internal/channels`.
2. Implement `Name`, `Account`, `Run` (normalise to `core.InboundMessage` and call the handler), `Send`, `Fetch`. Return the platform message id from `Send`.
3. Bind every inbound message to exactly one tenant. Reject empty or foreign account ids, never read the host environment, verify webhook signatures, and mark forwarded or unknown senders untrusted (the router assigns trust, the channel never grants it).
4. Outbound files go through the `internal/outbound` guard; downloads use the SSRF guard; secrets come from the tenant vault.
5. Register the factory in `BuiltinChannelFactories` (`internal/assemble/capabilities.go`) and map the kind in `channelKinds` of `internal/migratev1/agentconfig.go` if legacy configs used it.
6. Tests: use the fake transport; cover tenant binding, signature failure, media confinement, idempotent redelivery. Compare with `TestCloudAPIWebhook_RejectsEmptyAndForeignPhoneNumberID` and `TestWebRelay_NeverReadsHostEnvAndBindsTenant`.
7. Gates: `go test -race ./internal/channels/...`, `make e2e`, `make predeploy`.
