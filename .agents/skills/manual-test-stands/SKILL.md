---
name: manual-test-stands
description: Select a Herdr live or manual stand and prepare a safe run card for the owner. Use for scenario selection, prerequisites, stop conditions, and evidence limits, not to run a stand.
---

# Manual test stands

Choose the narrowest applicable scenario from the [stand reference](../../../docs/TEST_STANDS.md). Prepare a run card with revision and input/tool hashes, exact argv and cwd, OS and prerequisites, fresh private profile, verified endpoint and peer, backup, isolation limits, timeout, expected side effects, and cleanup evidence. Mark unknowns explicitly; never substitute an old profile or a different command.

Only the user runs a live attempt after separate explicit approval. Do not start Herdr, send input to a session, read personal configuration, or delete retained data. If trusted tools, scope or cleanup cannot be confirmed, stop and say what remains unknown.
