---
name: pre-push-checks
description: Choose and run the applicable offline author checks for a change before asking for push approval. Covers Go and Python tests, manifest-matched compilation, and reporting gaps.
---

# Pre-push checks

Use the [test plan](../../../docs/TEST_PLAN.md#офлайн-проверки-перед-push) for commands and applicability. Verify the approved checkout and scope before running anything. Use the existing toolchain, an isolated temporary environment, and no external network. Build to a fresh temporary output instead of overwriting a checkout binary; compare the effective arguments with the root manifest without executing commands from TOML.

Follow the branch and PR rules in `AGENTS.md`: prepare changes on a separate branch; never push directly to `main`. A green CI run is a project gate for owner-only merge, not a required status configured by the ruleset.

Report the revision, commands, targets and PASS/FAIL/NOT RUN. Distinguish compilation and fake tests from runtime verification. Stop on denied access, unexpected effects, or unconfirmed isolation. This skill does not install dependencies, add hooks, run live Herdr or Actions, stage changes, authorize a push, or push.
