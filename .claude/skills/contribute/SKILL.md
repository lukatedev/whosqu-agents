---
name: contribute
description: Workflow from issue to pull request in whosqu-agents: find the owning package, write a failing test first, implement, run the gates. Use at the start of any change.
---

# Contribute

1. Read `CLAUDE.md` (map, invariants, rules). Find the owning package with `go list -f '{{.ImportPath}} | {{.Doc}}' ./...` and the package doc comment.
2. Check the change does not touch `pkg/core` or `pkg/ext` meaning (frozen). If it must, stop and open an issue.
3. Write a failing test named after the feature or security ID, in the owning package. Use synthetic fixtures and the fakes (`pkg/ext/extfake`, `internal/gateway/fakellm`, `internal/channels/fake`).
4. Implement the smallest change. Fail closed on unknown input; take identity from the invocation; never log secrets.
5. Run, in order: `gofmt -l .`, `go vet ./...`, `go test ./internal/<pkg>/...`, then `make test-race` for concurrent code.
6. New dependency: only from `docs/dependencies.md`. New SQL: new numbered migration file, never edit shipped ones.
7. Security-relevant change: follow `security-review`, add a negative control.
8. Before the PR: `make predeploy` (includes `scripts/verify-scrub.sh`). Use the `release-check` skill for the full list.
9. Commit with Conventional Commits; describe what changed and why, and the commands you ran.
