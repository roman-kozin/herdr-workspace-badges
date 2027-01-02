# Herdr Workspace Badges

**One Workspace. One badge. All its agents.**

<img src="docs/images/sidebar-badges.png" width="260" alt="Herdr sidebar showing matching colored badges in Spaces and Agents">
<img src="docs/images/change-badge.png" width="480" alt="Change Badge picker showing colored shapes, numeric slot 33, and a pinned red square">

*Screenshots edited to use neutral demo names.*

## What it does

Workspace Badges gives each top-level Workspace a visible badge and repeats that badge beside its agents, so you can tell them apart at a glance. A linked Worktree uses the same badge as its parent when that relationship is clear.

Slots 1–32 use eight colors and four shapes. Slots 33 and above use numbers. This is normal.

Badges and pins belong to the current Herdr session. A new server process starts fresh; pins do not carry over.

## Requirements

Herdr 0.9.5 on macOS or Linux, 64-bit Intel or ARM. Windows is not supported.

## Install

Run both commands, in order:

```sh
herdr plugin install roman-kozin/herdr-workspace-badges
herdr plugin action invoke change-badge --plugin herdr-workspace-badges
```

Herdr downloads the plugin, builds it as your user, and registers it. You need Git, a compatible Go toolchain, and network access. Review the source at a revision you trust, and add `--ref <commit>` to install a specific revision.

The first **Change Badge** prepares your sidebar if it needs it. Installation alone does not add badges to an already running session.

## Use badges

Open **Change Badge** from Plugin Actions, or with your own shortcut.

If your sidebar still needs setup, the popup shows what it will change. Press **Enter** to apply, or **Esc** to cancel without writing anything. When setup finishes, the config is written, badges are refreshed, the session reloads, and the popup closes. Open **Change Badge** again to pick a badge. If your config changed in the meantime, setup stops without applying — open **Change Badge** again.

In the picker:

- **Pin** keeps your current badge or a free badge on your Workspace for this session.
- **Swap** trades badges with another Workspace after you confirm.
- **Unpin current badge** keeps the badge but returns it to automatic.
- **Reset session badges…** reassigns every badge and removes all pins in this session. Type `RESET` to confirm.

Move with the arrow keys, **Enter** to select, **Esc** to cancel. The popup needs at least 52 columns × 12 rows. You can also open it from a terminal by running the `change-badge` command above.

### Choose how automatic badges are assigned

Run `herdr plugin config-dir herdr-workspace-badges` in the intended Herdr profile to find the plugin's config directory. To use the lowest free slot instead of balanced random selection, create or edit `config.toml` there manually:

```toml
allocation = "sequential"
```

Use `allocation = "random"` (or omit the setting or file) to balance colors and shapes and choose randomly among ties. Changes apply to the next managed operation that needs a new badge, without reloading Herdr. Existing badges and pins stay put. Popup Reset shows the selected mode and reassigns all badges after confirmation. The standalone `reset` and the Refresh performed by standalone `setup` always use random allocation.

This is the plugin's own file, not Herdr's main `config.toml`. If the setting is invalid or the file cannot be safely read, correct it before retrying an operation that needs to assign badges.

### If badges look wrong

Use **Refresh** first: it keeps your assignments and pins and only redraws the badges. **Reset** is stronger — it redistributes all badges and removes all pins in that session.

## Keyboard shortcut

During first-time sidebar setup, the popup offers `prefix+f12` if it can verify the shortcut is free and you do not already have a Change Badge shortcut. If it cannot verify that, it leaves your shortcuts alone. To set it yourself, add this to your Herdr config and pick a key that is not already used:

```toml
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "herdr-workspace-badges.change-badge"
description = "Change Badge"
```

## Removing badges and the plugin

Cleaning up is two steps, and you run the first one **in each Herdr session that shows badges**.

**1. Clean the session.** This removes that session's assignments and pins. Running it is your confirmation — there is no second prompt.

```sh
herdr plugin action invoke prepare-uninstall --plugin herdr-workspace-badges
```

Wait for the popup to say cleanup is verified. The command being accepted is not the same as the cleanup succeeding. If the popup is missing or reports an unconfirmed result, do not treat the session as clean. Cleanup does not touch your config, and it does not clean other sessions. A pending or new hook can bring badges back afterwards.

**2. Remove the plugin.** Once every affected session is verified:

```sh
herdr plugin uninstall herdr-workspace-badges
```

This removes the plugin for the whole profile. It does not wait for handlers that are already running. Check for remaining badges afterwards, and repeat the cleanup if any come back.

## Cleaning up your config by hand

Setup adds marker tokens to your sidebar and may add a shortcut. If you would rather remove them yourself, edit your Herdr config (`~/.config/herdr/config.toml` on macOS and Linux) and **save a copy first**.

The marker tokens look like this, one per slot, inside `rows`:

```toml
[ui.sidebar.spaces]
rows = [
  ["state_icon", { token = "$wsb_01", fg = "#4D9FFF" }, { token = "$wsb_02", fg = "#43D17A" }, { token = "$wsb_03", fg = "#FF8C32" }, { token = "$wsb_04", fg = "#AE7AFF" }, { token = "$wsb_05", fg = "#FFD43B" }, { token = "$wsb_06", fg = "#FF62C0" }, { token = "$wsb_07", fg = "#20D9E5" }, { token = "$wsb_08", fg = "#FF5252" }, "workspace"],
  ["branch", "git_status"],
]

[ui.sidebar.agents]
rows = [
  ["state_icon", { token = "$wsb_01", fg = "#4D9FFF" }, { token = "$wsb_02", fg = "#43D17A" }, { token = "$wsb_03", fg = "#FF8C32" }, { token = "$wsb_04", fg = "#AE7AFF" }, { token = "$wsb_05", fg = "#FFD43B" }, { token = "$wsb_06", fg = "#FF62C0" }, { token = "$wsb_07", fg = "#20D9E5" }, { token = "$wsb_08", fg = "#FF5252" }, "machine", "workspace", "tab"],
  ["agent"],
]
```

To clean up by hand:

1. Delete every `{ token = "$wsb_01", … }` entry through `$wsb_08` from `rows` in `[ui.sidebar.spaces]`, `[ui.sidebar.agents]`, and any `rows_by_agent` overrides. Leave the rest of the row intact.
2. Delete the `[[keys.command]]` block that runs `herdr-workspace-badges.change-badge`, if you added one.
3. Reload the session with `herdr server reload-config`.

Only delete a whole `[ui.sidebar.spaces]`, `[ui.sidebar.agents]` or `rows` entry if you do not need your other sidebar settings — that also removes your own layout changes.

## If you uninstalled before cleaning up

If badges remain after `herdr plugin uninstall`, reinstall the same trusted revision and repeat the cleanup. Do not run Setup this time.

```sh
herdr plugin install --ref <trusted-commit> roman-kozin/herdr-workspace-badges
herdr plugin action invoke prepare-uninstall --plugin herdr-workspace-badges
```

Reinstalling needs network, Git and Go, and hooks can run again before you clean up. Wait for the cleanup result before uninstalling again.

If you cannot or do not want to reinstall, you can clean up with a standalone copy of the command-line tool instead — see [manual cleanup with a standalone CLI](docs/SPECIFICATION.md#ручная-очистка-автономным-cli).

No method promises complete cleanup of every session, and a handler that is already running may still write afterwards.

## License

The original project code is licensed under the [MIT License](LICENSE). Vendored dependencies keep their own license notices.
