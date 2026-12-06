# Contributing

whosqu-agents is AGPL-3.0 software. Contributions are welcome, by hand or with an AI assistant.

1. Read `CLAUDE.md`: architecture map, frozen contracts, security invariants, test and dependency rules.
2. Follow the skills in `.claude/skills/` (they are plain Markdown and useful without any assistant):
   - `contribute`: issue to PR workflow.
   - `add-provider`, `add-channel`, `add-tool`, `add-template`: extension recipes.
   - `security-review`: checklist mapped to the 28 security tests.
   - `release-check`: gates before a release or deploy.
3. Write the failing test first, never weaken an existing test, use synthetic data only.
4. Run `make predeploy` and `scripts/verify-scrub.sh` before opening a PR. Commits follow Conventional Commits.
