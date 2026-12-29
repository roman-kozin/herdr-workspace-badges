"""Manual Herdr 0.9.5 sidebar preview; synthetic agents, no plugin."""

import argparse
import os
import signal
import socket
import subprocess
import sys
import termios
import time
from pathlib import Path

import check_sessions as bench

MODES = ("marker", "colored-label")
COLORS = ("#89B4FA", "#A6E3A1", "#FAB387", "#CBA6F7", "#F9E2AF", "#F5C2E7", "#94E2D5", "#F38BA8")
CONTRAST = ("#4D9FFF", "#43D17A", "#FF8C32", "#AE7AFF", "#FFD43B", "#FF62C0", "#20D9E5", "#FF5252")
VARIANTS = {"A": ("▮", COLORS), "B": ("▮", CONTRAST), "C": ("■", CONTRAST), "D": ("◆", CONTRAST)}
SCENE = (
    ("Atlas", (("codex", "working", "Index docs"), ("claude", "blocked", "Review diff"))),
    ("Boreal", (("claude", "working", "Run checks"), ("codex", "idle", "Draft notes"))),
    ("Cedar", ()),
)
SCALE = SCENE + (
    ("Dune", (("codex", "blocked", "Check schema"),)),
    ("Ember", (("claude", "working", "Sort results"),)),
    ("Fjord", (("codex", "idle", "Write summary"),)),
    ("Grove", (("claude", "blocked", "Read spec"),)),
    ("Harbor", (("codex", "working", "Scan changes"),)),
    ("Iris", (("claude", "idle", "List risks"),)),
    ("Juniper", (("codex", "blocked", "Check inputs"),)),
)
CHILDREN = (
    ("Atlas-note", (("claude", "idle", "Check notes"),)),
    ("Atlas-test", (("codex", "working", "Trace tests"),)),
)


def badge(slot, variant):
    shape, colors = ("▌", COLORS) if variant is None else VARIANTS[variant]
    index = (slot - 1) % len(colors)
    if slot > len(colors):
        shape = "◆" if variant is None else "▲"
    return f"wsb_{index + 1:02}", shape, colors[index]


def preview_config(mode, variant=None):
    slots = ", ".join(f'{{ token = "${key}", fg = "{fg}" }}'
                      for key, _, fg in (badge(i, variant) for i in range(1, len(COLORS) + 1)))
    space_name, agent_name = (', "workspace"', ', "agent"') if mode == "marker" else ("", "")
    return bench.CONFIG + f'''
[ui]
agent_panel_sort = "priority"
sidebar_start_collapsed = false
status_indicators = "symbols"
window_title = ""
[ui.sidebar.spaces]
rows = [["state_icon", {slots}{space_name}]]
[ui.sidebar.agents]
rows = [["state_icon", {slots}{agent_name}], ["$preview_task"]]
'''


def marker(slot, mode, label, variant=None):
    key, shape, _ = badge(slot, variant)
    return {key: shape if mode == "marker" else f"{shape} {label}"}


def private_path(root, path, *, exists=True):
    bench.require(path != root and path.is_relative_to(root) and path.resolve(strict=exists) == path,
                  "Git path is outside the private profile or is a symlink")


def git_fixture(session, *, name="synthetic"):
    root = session.root
    repo, templates = root / name, root / ("empty-template" if name == "synthetic" else f"{name}-template")
    for path in (repo, templates):
        private_path(root, path, exists=False)
        path.mkdir(mode=0o700)
    env = {**session.env, "GIT_TEMPLATE_DIR": str(templates), "GIT_CEILING_DIRECTORIES": str(root),
           "GIT_TERMINAL_PROMPT": "0", "GIT_ALLOW_PROTOCOL": ""}

    def command(argv, cwd, failure="local Git fixture command failed"):
        bench.check_interrupt()
        private_path(root, cwd)
        out = subprocess.run(argv, cwd=cwd, env=env, stdin=subprocess.DEVNULL,
                             capture_output=True, timeout=5, check=False)
        bench.require(out.returncode == 0, failure)
        return out.stdout.strip()

    # Check for installed developer tools before calling Apple's /usr/bin/git launcher.
    unavailable = "Apple Git is unavailable from active Developer Tools; preview will not install it"
    developer_dir = Path(os.fsdecode(command(["/usr/bin/xcode-select", "-p"], repo, unavailable)))
    installed_git = developer_dir / "usr" / "bin" / "git"
    try:
        available = developer_dir.is_absolute() and installed_git.is_file() and os.access(installed_git, os.X_OK)
    except OSError:
        available = False
    bench.require(available, unavailable)
    bench.require(command(["/usr/bin/git", "--version"], repo).startswith(b"git version "),
                  "Apple Git version check failed")

    def git(cwd, *args):
        return command(["/usr/bin/git", *args], cwd)

    git(repo, "init", "--quiet", "--initial-branch=main", f"--template={templates}")
    common = repo / ".git"
    private_path(root, common)
    bench.require(common.is_dir(), "synthetic Git directory not found")
    for key, value in (("core.hooksPath", "/dev/null"), ("commit.gpgSign", "false"), ("protocol.allow", "never")):
        git(repo, "config", "--local", key, value)
    git(repo, "-c", "user.name=Preview Fixture", "-c", "user.email=preview@example.invalid",
        "commit", "--quiet", "--allow-empty", "--no-gpg-sign", "-m", "Synthetic preview")
    bench.require(not git(repo, "remote"), "synthetic repository unexpectedly has a remote")

    def verify_checkout(path):
        git_entry = path / ".git"
        private_path(root, git_entry)
        if path != repo:
            bench.require(git_entry.is_file(), "linked checkout has no .git file")
            pointer = git_entry.read_text(encoding="utf-8").strip()
            bench.require(pointer.startswith("gitdir: "), "unexpected linked .git format")
            gitdir = Path(pointer.removeprefix("gitdir: "))
            private_path(root, gitdir)
            bench.require(gitdir.is_relative_to(common / "worktrees"), "unexpected linked Git directory")
            common_ref = gitdir / "commondir"
            private_path(root, common_ref)
            bench.require((gitdir / common_ref.read_text(encoding="utf-8").strip()).resolve(strict=True) == common,
                          "linked Git common directory escaped fixture")
        directory = Path(os.fsdecode(git(path, "rev-parse", "--path-format=absolute", "--git-common-dir")))
        private_path(root, directory)
        bench.require(directory == common, "checkout uses unexpected Git common directory")

    verify_checkout(repo)
    return repo, verify_checkout


def seed(session, mode, scene, variant=None):
    def rpc(method, **params):
        bench.check_interrupt()
        return session.rpc(method, params)

    expected_spaces, expected_agents, linked = {}, {}, {}
    roots = SCALE if scene == "scale" else SCENE

    def fill(created, kind, slot, label, agents, *, child=False):
        space = bench.result_payload(created, kind, "workspace")["workspace_id"]
        pane = bench.result_payload(created, kind, "root_pane")["pane_id"]
        tokens = {} if child else marker(slot, mode, label, variant)
        if tokens:
            rpc("workspace.report_metadata", workspace_id=space, source="test:preview", tokens=tokens)
        expected_spaces[space] = (label, tokens)
        if len(agents) > 1:
            rpc("pane.split", target_pane_id=pane, direction="right")
        panes = [p for p in bench.snapshot(session)["panes"] if p["workspace_id"] == space]
        panes.sort(key=lambda p: p["pane_id"] != pane)
        bench.require(len(panes) == max(1, len(agents)), f"{label}: unexpected Pane count")
        for p, (agent, status, task) in zip(panes if agents else (), agents, strict=True):
            target = p["pane_id"]
            rpc("pane.report_agent", pane_id=target, source="test:preview", agent=agent, state=status)
            markers = {**marker(slot, mode, agent, variant), "preview_task": task}
            rpc("pane.report_metadata", pane_id=target, source="test:preview", tokens=markers)
            expected_agents[target] = (space, agent, status, markers)
        return space

    repo, verify_checkout = git_fixture(session) if scene == "scale" else (None, None)
    parent = None
    for slot, (label, agents) in enumerate(roots, 1):
        cwd = repo if slot == 1 and repo is not None else session.root
        created = rpc("workspace.create", label=label, cwd=str(cwd), focus=True)
        wid = fill(created, "workspace_created", slot, label, agents)
        if slot == 1:
            parent = wid
    if repo is not None and verify_checkout is not None:
        for label, agents in CHILDREN:
            path = session.root / label
            private_path(session.root, path, exists=False)
            bench.require(not os.path.lexists(path), "linked checkout path already exists")
            created = rpc("worktree.create", workspace_id=parent, path=str(path), branch=label,
                          base="main", label=label, focus=False, trust_repository=False)
            verify_checkout(path)
            wid = fill(created, "worktree_created", 1, label, agents, child=True)
            linked[wid] = path

    data = bench.snapshot(session)
    spaces = {w["workspace_id"]: (w["label"], w.get("tokens", {})) for w in data["workspaces"]}
    agents = {a["pane_id"]: (a["workspace_id"], a["agent"], a["agent_status"], a.get("tokens", {}))
              for a in data["agents"]}
    bench.require(spaces == expected_spaces and agents == expected_agents,
                  "preview API readback: Space/Agent identity, state or tokens differ")
    if linked:
        provenance = {w["workspace_id"]: w["worktree"] for w in data["workspaces"] if w.get("worktree")}
        bench.require(set(provenance) == {parent, *linked}, "unexpected worktree group membership")
        key = provenance[parent]["repo_key"]
        bench.require(bool(key), "missing worktree repo_key")
        for wid, path in {parent: repo, **linked}.items():
            membership = provenance[wid]
            bench.require(membership["repo_key"] == key and membership["is_linked_worktree"] is (wid != parent)
                          and Path(membership["checkout_path"]) == path and Path(membership["repo_root"]) == repo,
                          "unexpected worktree provenance")
    print(f"PASS API: {len(spaces)} Spaces, {len(linked)} linked Worktrees, {len(agents)} agents; visual verdict pending",
          flush=True)


def attach(session, *, seconds=900, watch=None, watch_client=None):
    bench.check_interrupt()
    bench.require(session.socket_identities() == session.sockets, "preview client socket replaced")
    with socket.socket(socket.AF_UNIX) as probe:
        session.connect(probe, session.paths[1])
    fd = sys.stdin.fileno()
    settings = termios.tcgetattr(fd)
    client = None
    try:
        bench.check_interrupt()
        if watch is not None:
            watch()
        # The explicit `client` path in v0.9.5 attaches only; the normal entrypoint can start a daemon.
        client = subprocess.Popen([str(session.binary), "--session", session.name, "client"],
                                  cwd=session.root, env={**session.env, "COLORTERM": "truecolor"})
        deadline = time.monotonic() + seconds
        while client.poll() is None:
            bench.check_interrupt()
            if watch is not None:
                watch()
            if watch_client is not None:
                watch_client(client)
            bench.require(time.monotonic() < deadline, f"preview client time limit ({seconds} s)")
            time.sleep(0.1)
        bench.require(client.returncode == 0, "preview client exited unsuccessfully")
    finally:
        try:
            if client is not None and client.poll() is None:
                client.terminate()
                try:
                    client.wait(timeout=3)
                except subprocess.TimeoutExpired:
                    client.kill()
                    client.wait(timeout=2)
        finally:
            termios.tcsetattr(fd, termios.TCSANOW, settings)


def preview(session, mode, scene, variant=None):
    seed(session, mode, scene, variant)
    for slot, (label, agents) in enumerate(SCALE if scene == "scale" else SCENE, 1):
        _, shape, fg = badge(slot, variant)
        tasks = ", ".join(f"{agent} / {task} ({status})" for agent, status, task in agents)
        print(f"{label}: {shape} {fg} — {tasks or 'no agents'}")
    if scene == "scale":
        _, shape, fg = badge(1, variant)
        color = "blue" if variant is None else fg
        print(f"Atlas-note / Check notes and Atlas-test / Trace tests: under Atlas; agents share its {color} {shape}.")
        print("Child markers were seeded manually, not inherited by a plugin.")
    print("Detach with Ctrl+B, then q.", flush=True)
    attach(session)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    parser.add_argument("--mode", choices=MODES, default="marker", help="sidebar layout; default: marker")
    parser.add_argument("--scene", choices=("small", "scale"), default="small", help="fixture; default: small")
    parser.add_argument("--variant", choices=tuple(VARIANTS), help="visual comparison, only with --scene scale")
    args = parser.parse_args()
    if args.scene == "scale" and args.mode != "marker":
        parser.error("--scene scale requires --mode marker")
    if args.variant is not None and args.scene != "scale":
        parser.error("--variant requires --scene scale")
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        bench.require(os.isatty(0) and os.isatty(1), "open an ordinary Ghostty tab outside Herdr")
        variant_label = f"; VARIANT {args.variant}" if args.variant is not None else ""
        print(f"MODE {args.mode}; SCENE {args.scene}{variant_label}", flush=True)
        bench.run(args.herdr, config_text=preview_config(args.mode, args.variant), labels=("V",),
                  scenario=lambda session: preview(session, args.mode, args.scene, args.variant))
        bench.check_interrupt()
    except bench.CheckError as exc:
        print(f"FAIL {exc}")
        return 1
    except (OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired, termios.error) as exc:
        print(f"FAIL preview I/O or API response ({type(exc).__name__})")
        return 1
    print("SKIP visual verdict: report what was visible before detaching")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
