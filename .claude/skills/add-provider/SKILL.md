---
name: add-provider
description: Add a model provider (LLM or embeddings API) to the gateway of whosqu-agents. Use when integrating a new model vendor or compatible dialect.
---

# Add a provider

Contract: `ext.Provider` and `ext.ProviderFactory` in `pkg/ext/provider.go` (frozen, do not change). Errors are `*ext.ProviderError` with `Retryable` and `NeverSent` set correctly (NeverSent releases the full budget).

1. New package `internal/gateway/<name>/` modelled on `internal/gateway/gemini` or `opencodego`. Use plain `net/http` through `internal/gateway/httpx`; no vendor SDK. Constructor `New(baseURL, key string, client *http.Client)`; the client is the gateway's SSRF-guarded one.
2. Register the factory in `BuiltinFactories()` in `internal/gateway/providers.go`. Add the kind to `providerKinds` in `internal/migratev1/agentconfig.go`.
3. Prices: add every model as `<provider>/<model>` to `DefaultPrices()` in `internal/gateway/prices.go` (micro-USD, dated). A model without a price fails the price gate.
4. Key plumbing: env name in `internal/admin/keys.go`, probe in `internal/admin/key_probe.go`, the option list in `internal/panel/operations.go`. The operator built-in key ref is `OPERATOR_<NAME>`.
5. Tests with a `httptest` server only (never the real API): request mapping, tool calls, streaming or truncation refusal, error classification, token and cost accounting, secrets absent from errors and logs. Add the case to `internal/gateway/providers_test.go`.
6. Gates: `go test ./internal/gateway/...`, then `make predeploy`.
