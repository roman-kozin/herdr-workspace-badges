# Herdr Workspace Badges

**One Workspace. One badge. All its agents.**

<img src="docs/images/sidebar-badges.png" width="260" alt="Herdr sidebar showing matching colored badges in Spaces and Agents">
<img src="docs/images/change-badge.png" width="480" alt="Change Badge picker showing colored shapes, numeric slot 33, and a pinned red square">

*Screenshots edited to use neutral demo names.*

## What it does

Workspace Badges gives each top-level Workspace a visible badge and repeats that badge beside its agents. A linked Worktree uses the same badge as its parent when that relationship is clear.

Slots 1–32 use eight colors and four shapes. Slots 33 and above use numbers. This is normal behavior.

Badges and pins belong to the current Herdr session. A new server process starts fresh assignments; pins do not carry over.

## Requirements

Herdr 0.9.5 or later on a supported macOS or Linux platform for 64-bit Intel or ARM processors. Windows is not supported.

## Install

The intended installation route is:

```sh
herdr plugin install roman-kozin/herdr-workspace-badges
```

You need access to this repository, Git, and a compatible Go toolchain on your `PATH`. Herdr builds the plugin from source as your user, outside a Herdr sandbox, so review the source, manifest, and build command at a revision you trust. You can select a specific revision with `--ref`.

The owner observed standard installation and successful deregistration by standard uninstall of the 0.1.1 candidate (`b52ce0f`) in a personal Herdr 0.9.5 profile. Uninstall left badge metadata behind; the badges were still visible after reloading the configuration. The first `clear --all` attempt failed without a socket. After verifying the intended session's socket, the standalone CLI ran `clear --all` with exit code 0 and the badges disappeared from view. This does not establish that all pins were removed, that no late writes occurred, or that TOML was restored. No release or Marketplace listing is promised.

## Use badges

Open **Change Badge** from Plugin Actions. Use the arrow keys to move, Enter to select, and Esc to cancel without applying a change. The picker needs at least 52 columns × 12 rows.

- **Pin** your current badge or a free badge to keep it assigned to your Workspace in this session.
- **Swap** with another Workspace’s automatic badge after confirming. Your Workspace receives the chosen badge as pinned, and your previous badge moves to the other Workspace in automatic mode. You cannot swap with another Workspace’s pinned badge.
- **Unpin current badge** keeps your badge and returns it to automatic mode.
- **Reset session badges…** reassigns badges and removes all pins in the selected session. Type `RESET` to confirm.

The popup can be shared by more than one client viewing the same tab. Another viewer can make changes or confirm an action, so only open it where you trust everyone watching.

If badges disappear or look wrong, use **Refresh** first. Refresh keeps existing assignments and pins. Use Reset only when you want to redistribute them and remove all pins.

The standalone command `herdr-workspace-badges reset` performs the same session reset from a terminal and also asks for `RESET`. It does not change your sidebar configuration.

## Keyboard shortcut

There is no default shortcut. After registering **Change Badge**, you can add a key of your choice:

```toml
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "herdr-workspace-badges.change-badge"
description = "Change Badge"
```

Choose a combination that does not conflict with another shortcut. Setup does not add this key binding for you.

## Configure the sidebar

Save a copy of your Herdr configuration before changing it.

Run Setup from a regular terminal pane **inside the Herdr session you want to configure**. For a standard installation, this example uses `jq` to find exactly one managed checkout and checks for the binary and the session socket:

```bash
setup_badges() {
  local root
  root=$(herdr plugin list --json | jq -er '
    [.result.plugins[] | select(.plugin_id == "herdr-workspace-badges")
      | .source.managed_path]
    | select(length == 1) | .[0] | strings | select(startswith("/"))
  ') || return 1
  case ${HERDR_SOCKET_PATH:-} in /*) ;; *) return 1 ;; esac
  [ -S "$HERDR_SOCKET_PATH" ] && [ -f "$root/herdr-workspace-badges" ] &&
    [ -x "$root/herdr-workspace-badges" ] || return 1
  "$root/herdr-workspace-badges" setup
}
setup_badges
```

Check that the preview names the intended config file. Type `YES` only if you accept the changes. Setup adds missing standard rows where safe and refreshes the selected session. If the file needs manual adjustment, use the example below and then choose **Refresh** in Plugin Actions. Installation alone does not initialize badges in an already running session. After Setup succeeds, if the sidebar still does not show the badges, run `herdr server reload-config` in the same session to reload its configuration without restarting the panes.

Run `herdr-workspace-badges resetup` on an existing configuration to restore standard badge colors and placement. This can replace custom badge styling. It does not refresh Herdr, change badge assignments, or remove pins.

For manual adjustment, see the [sidebar examples](docs/SPECIFICATION.md#слоты-и-отображение). Merge small changes into your existing layout instead of replacing unrelated settings.

## Troubleshooting and uninstall

**Clear** in Plugin Actions and `herdr-workspace-badges clear` hide badges in the selected session while keeping assignments and pins. Use **Refresh** to show them again.

Before removing the plugin:

1. Keep a trusted standalone copy of the CLI available for recovery.
2. Check that `HERDR_SOCKET_PATH` points to the intended Herdr session.
3. Run `herdr-workspace-badges clear --all` and verify the result.
4. Remove the plugin using the standard uninstall procedure available with your Herdr version.

`clear --all` removes visible badges and assignment records, including pins, in one session—not across every server. After removal, check for remaining badges or assignment records. A handler that was already running can write after cleanup; retry only after confirming those handlers have exited. If the target, ownership, or result is unclear, stop rather than deleting disputed data. Cleanup leaves your TOML configuration alone.

Repeat the procedure separately for each affected session.

## Contributing

Explain the goal and actual changes in the PR description. The [planned PR workflow](docs/SPECIFICATION.md#pr-workflow) is not enabled: it would check the description before merge and use Pi to review the diff. Pi's review would not be a human review or a merge; only the owner would merge.

## License

The original project code is licensed under the [MIT License](LICENSE). Vendored dependencies retain their own license notices.
