---
name: release-check
description: Pre-release or pre-deploy checks for whosqu-agents: predeploy, security gate, negative control, scrub. Use before tagging, merging to main or installing a build.
---

# Release check

1. Clean tree on the branch to ship; `gofmt -l .` prints nothing.
2. `make predeploy`: fmt-check, vet (default, e2e, live, eval tags), race tests, govulncheck, py-lint, py-test, build, e2e, fleet-e2e, verify-scrub. Must exit 0. Run it through a memory-capped wrapper if the machine is small; do not run two heavy jobs at once.
3. `scripts/security-gate.sh <external-edition-checkout>` (or set `WHOSQU_EDITION_ROOT`): all 28 numbers must report one unique PASS.
4. Negative control for security-relevant changes: temporarily disable the guard, confirm the matching named test fails, restore, confirm green.
5. `scripts/verify-scrub.sh`: no private data, keys, databases or vault files in the tree.
6. Dependencies match `docs/dependencies.md`; migrations only appended.
7. For installs: compare the built binary version with the repository HEAD before restarting anything, and keep the previous binary for rollback.
8. Report exact commands and results; a gate that did not run is not a pass.
