# Herdr Workspace Badges

**One Workspace. One badge. All its agents.**

A planned Go plugin for the built-in expanded Spaces and Agents sidebar in [Herdr TUI](https://herdr.dev/). It will give each top-level Space a distinct badge and show that badge beside agents in that Space, without changing your theme or adding a separate panel.

**Status: development prototype.** The stage 3 Go handler has offline Unix-socket tests. On Herdr 0.9.5, [live smoke, startup, and linked Worktree checks passed, but burst failed](docs/TEST_PLAN.md#живые-результаты-после-правки-раннего-panecreated). The narrowly scoped burst failure is an [accepted MVP limitation](docs/IMPLEMENTATION_PLAN.md#итоговая-приёмка-этапа-3); the user closed stage 3 after independent review found no blockers and authorized the start of stage 4. Live Refresh recovery and the Clear action have passed their scoped checks. Stage 4.3 now includes an offline-tested standalone `clear` / `clear --all` prototype; one isolated [live CLI/local-unlink check](docs/TEST_PLAN.md#ручной-cli-clear-вторая-часть-этапа-43) passed, including cleanup. One isolated [Clear → Disable → Enable → Refresh check](docs/TEST_PLAN.md#clear--disable--enable--refresh-и-изоляция-ab-этап-43) also passed on two live servers sharing a temporary profile; it observed a late write after disable. Neither run validates Marketplace uninstall, real default/named profiles, or live pin. The user closed stages 4.3 and 4.4; stage 4 as a whole remains open. There is no installation procedure or release. The initial validation target is Herdr TUI 0.9.5 on Apple Silicon macOS. Version `0.1.0` and MIT licensing are planned.

**Compatibility (4.5.1).** Herdr 0.9.5 is the live-tested baseline, not an exact release requirement. The local API must return a complete, valid snapshot with integer protocol 22. The same protocol does not guarantee unchanged behavior; untested releases are not supported by this evidence. On a confirmed mismatch, commands fail with the expected and actual protocol and advice to update the plugin. Doctor marks only its live check `UNCHECKED`; it still checks the config independently. Startup and the Refresh/Clear Plugin Actions may make one silent notification attempt after releasing the session lock. There is no delivery guarantee, especially without a foreground client. See the [compatibility matrix](docs/TEST_PLAN.md#совместимость-api-451). Stage 4.5.1 was closed against these offline criteria by user decision; no live notification stand or mock API was built, so real toast delivery remains unproven. Stage 4.6.1 (read-only research of the Herdr 0.9.5 config contract for the planned Setup) is documented in [API_RESEARCH](docs/API_RESEARCH.md#setup-и-config-contract-исследование-461-не-live); Setup itself stays unimplemented.

**Change Badge (5.4, offline prototype).** Registration exists only in the [isolated fixture](testdata/popup/herdr-plugin.toml); there is no installed Action or default binding. The native popup is shared by clients viewing the same tab. Their keystrokes can mix, and any of them can confirm a change, including Reset (which removes all pins in the selected session). Use it only when you trust the other viewers not to type. A mismatch cancels rather than retargeting to the current focus. The checks do not authenticate the caller or viewers, or make popup placement conditional. If a popup is already open, Change Badge stops without retrying.

The picker opens on the current badge. Use the arrows within the grid, PgUp/PgDn for pages, Home/End for the first/last badge, and Down from the bottom row for Unpin (if pinned) and Reset all. Enter selects; Esc cancels without writing. The first page shows the 32 standard badge shapes and colors; later pages show occupied numeric badges and the first free numeric badge. The terminal needs at least 52 columns × 12 rows.

Optional keybind example, checked against Herdr 0.9.5 source **only**, not run live or applied. Check the chord for conflicts before any future use:

```toml
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "herdr-workspace-badges.change-badge"
description = "Change Badge"
```

**Planned lifecycle (not available yet).** Assignments and pins will live only in Herdr metadata. A new server process calculates them from scratch, including after restore or live handoff. There is no TTL, daemon, automatic cleanup, or extra cleanup popup. If the last reconciliation is missed and no further events arrive, the badges may stay stale until the next applicable event or a manual Refresh.

- Before **disable**, run `herdr-workspace-badges clear` and check the result separately for each affected live session. It removes visible badges but keeps assignments and pins. Check again after disable; if badges remain or return, wait for admitted handlers to finish, repeat CLI `clear`, and verify the result in each affected session. After **enable**, run **Refresh** explicitly in each session that needs badges. The **Clear** action retains the visible-only behavior.
- Before **uninstall**, run `herdr-workspace-badges clear --all` separately for each affected live session. It also removes assignment metadata, including pins. If you already uninstalled, the planned recovery is to download a compatible binary from Releases, verify its checksum, and run `./herdr-workspace-badges clear --all` without registering or reinstalling the plugin.

`--all` covers the plugin’s visible badges on Workspaces and panes and its hidden assignment records on root Workspaces, in **one** explicitly identified local session, not all servers. Neither command touches other plugins’ data or TOML. Restore affected sidebar settings separately by hand, preserving later edits rather than restoring an entire old config.

Both prototype commands use the inherited `HERDR_SOCKET_PATH` inside Herdr. Outside Herdr, explicitly set it to the absolute path of the intended live session’s local **API** socket. A missing, invalid, unreachable, or untrusted address stops the command; it won’t search, start a server, or fall back. A working address can still point to the wrong live session, so check the target before running either command.

Do not treat disable or uninstall as cleanup. The commands use a dedicated namespace, validate structure and consistency, and report and skip ambiguous keys. A match does not prove authorship, and a concurrent writer can still race with cleanup because the API has no compare-and-swap. After removing the registration, check each affected live session and, if entries remain, repeat cleanup after the in-flight handlers have exited. Unverified cleanup is not success.

All writers of this prototype now share one persistent empty `0600` lock in the verified API-socket directory, not plugin state. Before switching versions, confirm that **all old writers have exited**: disable/unlink is not an exit barrier, and mixed versions do not share a lock. No automatic migration or permission repair is performed. CLI learns the OS peer PID; Actions/hooks still require their expected parent. This detects observed changes, not independent identity, the user's intended session, or every race. Physical paths and safe, user-owned writable directories are required; real default/named paths on macOS/Linux are source-checked, not live-certified.

**Doctor prototype (4.4).** Run `herdr-workspace-badges doctor` without flags, with the intended local `HERDR_SOCKET_PATH` selected as above. It checks the invocation's config file and one live API snapshot independently. It does not check the effective live sidebar or perform full native TOML validation. `OK` applies only to the named checks; exit 0 requires both sections to pass, while findings or unavailable input exit 1. `WARN` means a finding and `UNCHECKED` means incomplete coverage. Nothing is repaired or written by Doctor. The `doctor` Plugin Action runs the same checks; read its captured `stdout` after completion via `herdr plugin log list --plugin <plugin-id>` in the same Herdr session. There is no Doctor popup. The Action is registered only in the temporary manual test manifest at this stage.

### Reset (stage 4.5; functionally accepted)

The user accepted functional stage 4.5 following the [manual Ghostty run on Herdr 0.9.5](docs/TEST_PLAN.md#reset-45-план-проверок). A dedicated tester separately passed [one automated PTY run](docs/TEST_PLAN.md#отдельный-живой-прогон-pty) on Herdr 0.9.5.

Use **Reset** only when you intentionally want to redistribute the badges and remove **all pins in the selected session**. Slots may change. Use **Refresh** to repair missing badges, including after a burst failure: it preserves valid assignments and pins. **Clear** hides badges but keeps assignment state and pins; `clear --all` also deletes assignment state. The separately planned `resetup` restores badge rendering only, without changing assignments or pins.

Manual CLI usage: `herdr-workspace-badges reset` (no flags, including `--yes` and `--help`). Inside Herdr, use the inherited `HERDR_SOCKET_PATH`; outside Herdr, explicitly set it to the absolute physical path of the intended session’s local API socket. There is no socket discovery, server startup, or fallback. Check the target; a valid socket can still belong to the wrong session.

The command requires a terminal on stdin, shows the target and preflight counts on stderr, warns about losing all pins, and asks you to type `RESET` and press Enter. Piped input, EOF before a complete line, declining, or a change detected before the first write cancels without writing. A failure after a write is attempted can leave a partial or unknown result. Success or no changes needed returns 0; cancellation and errors return 1. The shared badge-management popup includes a separately confirmed **Reset** entry in the offline 5.4 prototype. There is no separate Reset Action.

Setup and `resetup` are not implemented. The [approved 4.6 requirements](docs/ARCHITECTURE.md#setup-и-resetup-46-план) specify exact `YES` confirmation for those commands; Reset still requires `RESET`.

Design docs (Russian): [specification](docs/SPECIFICATION.md), [API research](docs/API_RESEARCH.md), [architecture](docs/ARCHITECTURE.md), [implementation plan](docs/IMPLEMENTATION_PLAN.md), [test plan](docs/TEST_PLAN.md), and [roadmap](docs/ROADMAP.md).
