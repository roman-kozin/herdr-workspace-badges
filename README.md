# Herdr Workspace Badges

**One Workspace. One badge. All its agents.**

When several Workspaces and agents are visible in the [Herdr TUI](https://herdr.dev/) sidebar, it can be hard to tell which agent belongs where at a glance. Workspace Badges automatically gives each eligible top-level Workspace a distinct marker and repeats it beside its agents. Linked Worktrees inherit the root's marker when the relationship is unambiguous. The first 32 slots use colored shapes; additional slots use numbers. The plugin uses Herdr's existing sidebar without changing the global theme or adding a separate panel.

## Installation

**Standard Herdr installation requires access to this repository.** The [root plugin manifest](herdr-plugin.toml) is included in the repository and has been independently reviewed, and its build passed offline with Go 1.26.1. Standard Herdr install and uninstall have not been run for this candidate; no public rollout is promised.

The intended route follows Herdr v0.9.5's standard `herdr plugin install owner/repo[/subdir]` contract. This project has a root manifest, so no subdirectory is needed. Herdr fetches the remote HEAD or a revision selected with `--ref`, reads the manifest, runs `[[build]]` after confirmation as your user outside a Herdr sandbox, and then registers the plugin. Before confirming, verify access to the repository and review the source, manifest, and build command at a revision you trust. Git fetch requires network access; Git and a compatible Go toolchain must be on `PATH`. The build uses vendored source rather than downloading a prebuilt binary. Neither a tag nor a GitHub Release is required by Herdr for installation; tagging and Marketplace indexing are separate decisions.

### Build from source

From the repository root of a trusted checkout, with a compatible Go toolchain already installed, run the same command as the reviewed manifest:

```sh
env GOENV=off GOWORK=off GOTOOLCHAIN=local GOPROXY=off GOSUMDB=off CGO_ENABLED=0 \
  go build -mod=vendor -trimpath -buildvcs=false \
  -o ./herdr-workspace-badges ./cmd/herdr-workspace-badges
```

This uses vendored dependencies without downloading modules or a toolchain. It is not a network or filesystem sandbox and does not guarantee that Go telemetry is disabled.

The target build platforms are macOS and Linux on amd64 and arm64. All four have [historical build evidence](docs/TEST_PLAN.md#ворота-этапа-6-для-010); cross-builds are not runtime validation. The manifest requires Herdr 0.9.5 or later; 0.9.5 on Apple Silicon macOS is the historical live baseline, not evidence for standard installation or a guarantee for newer versions. The local API must provide a complete, valid snapshot with integer protocol 22; a matching protocol alone does not prove compatibility. **Windows is not supported.** Building from source on 32-bit Linux is unverified and not guaranteed.

`go.mod` declares Go 1.23.0; the minimum tested Go version has not been established. Building the CLI does not install or register the plugin or add the binary to `PATH`. The [local registration fixture](testdata/popup/herdr-plugin.toml) is for development; linking it is not standard installation. The [CVE scan required before any first tag](docs/TEST_PLAN.md#приёмка-штатной-установки-и-выпуска) has not been run.

## Uninstall, cleanup, and recovery

These commands clean up metadata in a selected session; they are not a verified standard uninstall procedure. Use a trusted, compatible standalone CLI (for example, `./herdr-workspace-badges` from the source build), and keep it available for recovery. Use the inherited `HERDR_SOCKET_PATH` inside Herdr, or explicitly set it outside Herdr to the absolute physical path of the intended session's local API socket. There is no socket search, server startup, or fallback. A valid socket can still point to the wrong live session. Check the target; repeat the procedure separately for each affected live session.

- **Before uninstall**, run `herdr-workspace-badges clear --all` and verify the result before removing the registration. It removes visible badges and the plugin's assignment records, including pins, in the selected session. `--all` does not mean all servers.
- **After removal**, check for remaining badges and assignment records. Unlink and disable do not stop handlers that are already running. If entries remain or reappear, confirm those handlers have exited before retrying cleanup and checking again. Do not mix old and new writers during a version change; disable or unlink does not prove the old writers have exited.
- **Recovery without reinstalling:** use a trusted, compatible standalone build of the CLI and run `./herdr-workspace-badges clear --all` against the verified session. The CLI does not need a plugin registration. This path has been exercised after [local unlink](docs/TEST_PLAN.md#ручной-cli-clear-вторая-часть-этапа-43), not after Marketplace uninstall.
- **If only disabling**, use `herdr-workspace-badges clear` instead. Like the **Clear** action, it removes visible badges but keeps assignments and pins. Check again after disable; after enable, explicitly run **Refresh** in each affected session.

Cleanup touches only the plugin's keys and leaves TOML alone. If ownership, consistency, or the result is uncertain, do not delete disputed metadata or report success. The API has no compare-and-swap, so even a verified readback does not rule out a later write. Restore any affected sidebar settings separately by hand, preserving later edits rather than restoring an entire old config.

## Configure the sidebar and popup shortcut

For manual TOML, see the [sidebar examples](docs/SPECIFICATION.md#слоты-и-отображение). Adjust the badge tokens in `rows` under `[ui.sidebar.spaces]` and `[ui.sidebar.agents]`, and in each applicable `rows_by_agent` override. Keep `$wsb_01` through `$wsb_08` exactly once per layout, not once per row. Each token's `fg` sets its foreground color. Merge these changes into the existing layout rather than replacing unrelated settings.

Alternatively, run `herdr-workspace-badges setup` or `herdr-workspace-badges resetup` from a terminal with a trusted `herdr` on `PATH`. Both preview the TOML changes and require exact `YES` before changing the file. Setup requires `HERDR_SOCKET_PATH` and attempts to refresh the original session after a successful config step, even if the TOML is unchanged. If a safe edit cannot be made, use the manual instructions rather than forcing an overwrite. Resetup restores the standard badge styling and placement in TOML only; it does not contact the session or change assignments or pins. See [Setup and resetup](docs/ARCHITECTURE.md#setup-и-resetup-46-план) for validation and rollback limits.

There is no default popup shortcut. If **Change Badge** is registered, this optional binding is supported by the pinned Herdr 0.9.5 source contract. It has not been verified live as an installed binding. Replace `prefix+f12` with a chord you choose after checking for conflicts; Setup does not bind it for you.

```toml
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "herdr-workspace-badges.change-badge"
description = "Change Badge"
```

## Use badges

Assignments are automatic and live in the current Herdr server's metadata. A new server process computes them from scratch; pins do not carry over. If badges are missing or stale, use **Refresh** in the selected session. It preserves valid assignments and pins. Use **Reset** only when you want to redistribute them.

The root manifest declares **Change Badge**. Where registered, open it through Plugin Actions or your own binding. Registration via standard installation has not been verified. Use arrow keys and Enter to choose; Esc cancels without writing. The picker needs at least 52 columns × 12 rows.

- **Pin** the current or a free badge to keep it assigned to your Workspace in this session.
- **Swap** with another Workspace's automatic assignment after confirming. Your Workspace gets the chosen badge as pinned; the other gets your former badge in automatic mode. A badge pinned by another Workspace is not available for swap.
- **Unpin** keeps the current badge and returns it to automatic mode.
- **Reset session badges** redistributes badges and removes **all** pins in the selected session. Confirmation requires typing `RESET`. The manual `herdr-workspace-badges reset` command also requires a terminal and confirmation. Neither is the TOML-only `resetup` command.

The popup is shared by clients viewing the same tab. Their input can mix, and any viewer can confirm changes, including Reset. Only use it when you trust the other viewers not to type. A detected target mismatch cancels the operation rather than retargeting it.

## Contributing

Explain the goal and actual changes in the PR description. The [planned PR workflow](docs/SPECIFICATION.md#pr-workflow) is not enabled: it would check the description before merge and use Pi to review the diff. Pi's review would not be a human review or a merge; only the owner would merge.

## License

The original project code is licensed under the [MIT License](LICENSE). Vendored dependencies retain their own license notices.
