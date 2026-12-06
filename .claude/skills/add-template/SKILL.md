---
name: add-template
description: Add a data-only agent template to whosqu-agents (schema, synthetic evals, copy rules). Use when creating or editing a template under templates/community.
---

# Add a template

A template is data only; the loader (`internal/templates`) validates it against a closed JSON schema (`schema.go`, schema_version 1) and executes nothing from it.

1. Directory `templates/community/<id>/` with `template.yaml`, `profiles/<profile>/persona.md` and `rules.md`, `knowledge/*.md`, `consent.md`, `evals.synthetic.yaml`. Start from `shop-general`.
2. `template.yaml`: `id` (lowercase, hyphens), semver `version`, `kind` (community, demo, commercial), `language`, `required_facts` plus `facts` descriptions, `tools` (must exist in the compiled catalog), `profiles`, `limits`, `consent`, `evals`. Unknown fields are rejected.
3. Facts are placeholders: never put a real business name, price, phone or address in a template. Ship as `paused: true`.
4. Consent text is a DRAFT the operator must review; say so in `description`. Respect Ley 1581 (opt-out words, erasure).
5. Copy rules: Colombian Spanish for customer-facing text, formal and direct; no invented prices, deadlines or testimonials; ask a person (handoff) when a fact is missing.
6. Evals: deterministic scripted cases in `evals.synthetic.yaml` with synthetic fixtures only (catalog price, missing price, handoff, leak and injection attempts). Use assertions such as `tool_called`, `reply_contains_any`, `no_invented_price`, `no_leak`.
7. Embed it: add `all:<id>` to the `//go:embed` line in `templates/community/embed.go`. Fleet tests use `testdata/fleet/templates`.
8. Gates: `go test ./internal/templates/... ./templates/...`, `make fleet-e2e`, `make predeploy`.
