"""Manual Herdr 0.9.5 Worktree grouping probe; no plugin or real agents."""

import argparse
import os
import signal
import subprocess
from collections import defaultdict
from pathlib import Path

import check_lifecycle as life
from check_lifecycle import bench, hooks
from preview_badges import attach, git_fixture, marker, preview_config, private_path

SOURCE = "test:worktrees"
CONTROL_KEY = "worktree_probe_control"
CONTROL = {CONTROL_KEY: "keep"}
MARKERS = {i: marker(i, "marker", "", "C") for i in range(1, 6)}
KEYS = {key for marks in MARKERS.values() for key in marks}
CONFIG = preview_config("marker", "C")


def scene_view(session):
    data = bench.snapshot(session)
    hooks.snapshot_ids(data)
    spaces, panes, agents = {}, {}, {}
    for w in data["workspaces"]:
        info = w.get("worktree")
        role = (info["repo_key"], info["is_linked_worktree"]) if info else None
        spaces[w["workspace_id"]] = (role, w.get("tokens", {}).copy())
    for p in data["panes"]:
        panes[p["pane_id"]] = (p["workspace_id"], p.get("tokens", {}).copy())
    bench.require(isinstance(data.get("agents"), list), "missing synthetic agents")
    for a in data["agents"]:
        pid = a["pane_id"]
        row = (a["workspace_id"], a.get("tokens", {}))
        bench.require(pid not in agents and panes.get(pid) == row and a.get("agent") == "codex",
                      "unexpected synthetic agent identity or metadata")
        agents[pid] = row
    bench.require(agents.keys() == panes.keys(), "missing synthetic agent")
    return {"workspace": spaces, "pane": panes}


def stable_view(session):
    before = scene_view(session)
    bench.require(scene_view(session) == before, "unstable Worktree snapshot")
    return before


def groups(view):
    by_key = defaultdict(dict)
    for wid, (role, _) in view["workspace"].items():
        bench.require(role is not None, "expected explicit Worktree membership")
        key, linked = role
        by_key[key][wid] = linked
    return by_key


def check_groups(view, expected_groups, expected_panes):
    actual = groups(view)
    bench.require(len(actual) == len(expected_groups) and all(group in actual.values() for group in expected_groups)
                  and {pid: wid for pid, (wid, _) in view["pane"].items()} == expected_panes,
                  "unexpected Worktree grouping or pane set")


def policy(view, slots):
    spaces, agents = {}, {}
    for group in groups(view).values():
        primaries = [wid for wid, linked in group.items() if not linked]
        for wid, linked in group.items():
            spaces[wid] = MARKERS[slots[wid]] if not linked or not primaries else {}
            agents[wid] = spaces[wid] if not linked or not primaries else (
                MARKERS[slots[primaries[0]]] if len(primaries) == 1 else {})
    return {"workspace": spaces, "pane": {pid: agents[wid] for pid, (wid, _) in view["pane"].items()}}


def report(session, kind, ident, tokens):
    result = session.rpc(hooks.METADATA[kind], {f"{kind}_id": ident, "source": SOURCE, "tokens": tokens})
    bench.require(result["type"] == "ok", "test metadata write not acknowledged")


def reconcile(session, before, slots, expected):
    plan = policy(before, slots)
    bench.require(plan == expected, "Worktree policy disagrees with stage expectation")
    after = {"workspace": {}, "pane": {}}
    for kind, rows in before.items():
        for ident, (owner, tokens) in rows.items():
            desired = plan[kind][ident]
            current = {k: v for k, v in tokens.items() if k in KEYS}
            patch = dict.fromkeys(current.keys() - desired.keys())
            patch.update({k: v for k, v in desired.items() if current.get(k) != v})
            if patch:
                report(session, kind, ident, patch)
            after[kind][ident] = (owner, {**{k: v for k, v in tokens.items() if k not in KEYS}, **desired})
    bench.require(stable_view(session) == after, "Worktree marker readback differs")
    return after


def pair(result, kind):
    wid = bench.result_payload(result, kind, "workspace")["workspace_id"]
    pane = bench.result_payload(result, kind, "root_pane")
    bench.require(pane["workspace_id"] == wid, "unexpected fixture root pane")
    return wid, pane["pane_id"]


def primary(session, repo, label):
    private_path(session.root, repo)
    return pair(session.rpc("workspace.create", {"cwd": str(repo), "label": label, "focus": True}), "workspace_created")


def linked(session, source, verify_checkout, label):
    checkout = session.root / label
    private_path(session.root, checkout, exists=False)
    bench.require(not os.path.lexists(checkout), "linked checkout already exists")
    result = session.rpc("worktree.create", {"workspace_id": source, "path": str(checkout), "branch": label,
                                             "base": "main", "label": label, "focus": False, "trust_repository": False})
    verify_checkout(checkout)
    return pair(result, "worktree_created"), checkout


def seed_agent(session, member, task):
    wid, pid = member
    result = session.rpc("pane.report_agent", {"pane_id": pid, "source": SOURCE, "agent": "codex", "state": "working"})
    bench.require(result["type"] == "ok", "synthetic agent report not acknowledged")
    report(session, "workspace", wid, CONTROL)
    report(session, "pane", pid, {**CONTROL, "preview_task": task})


def show(session, phase, after):
    print(f"PASS {phase}: API groups and test marker readback. Inspect sidebar; detach with Ctrl+B, then q.", flush=True)
    pending = session.root / "worktree-client.pending"
    private_path(session.root, pending, exists=False)
    with pending.open("x", encoding="ascii"):
        pass
    attach(session, seconds=120)
    life.owned(session.root, pending)
    pending.unlink()
    bench.require(stable_view(session) == after, "Worktree scene changed during visual inspection")


def experiment(generations, binary, _python, env):
    session = generations.start(binary, {**env, "GIT_CEILING_DIRECTORIES": str(generations.root),
                                         "GIT_TERMINAL_PROMPT": "0"})
    repo, verify = git_fixture(session)
    other, verify_other = git_fixture(session, name="control-repo")
    a = primary(session, repo, "Atlas-A")
    child, checkout = linked(session, a[0], verify, "Atlas-linked")
    control = primary(session, other, "Control")
    control_child, other_checkout = linked(session, control[0], verify_other, "Control-linked")
    for member, task in ((a, "Atlas-A"), (child, "Atlas-linked"), (control, "Control"), (control_child, "Control-linked")):
        seed_agent(session, member, task)
    slots = {a[0]: 1, child[0]: 4, control[0]: 3, control_child[0]: 5}
    control_group = {control[0]: False, control_child[0]: True}
    controls = (control, control_child)

    def phase(name, primaries, expected_child_slot, unchanged=None):
        members = (*primaries, child, *controls)
        before = stable_view(session)
        check_groups(before, [{**{w: False for w, _ in primaries}, child[0]: True}, control_group],
                     {pid: wid for wid, pid in members})
        bench.require(all(row[1].get(CONTROL_KEY) == "keep" for rows in before.values() for row in rows.values()),
                      "independent control token missing")
        if unchanged is not None:
            bench.require(before["pane"][child[1]] == unchanged["pane"][child[1]],
                          "linked agent changed before test reconciliation")
            for wid, pid in controls:
                bench.require((before["workspace"][wid], before["pane"][pid]) ==
                              (unchanged["workspace"][wid], unchanged["pane"][pid]), "control group changed")
        else:
            bench.require(not any(KEYS & tokens.keys() for rows in before.values() for _, tokens in rows.values()),
                          "unexpected initial badge tokens")
        expected = {"workspace": {w: MARKERS[slots[w]] for w, _ in (*primaries, control)} |
                    {child[0]: {}, control_child[0]: {}},
                    "pane": {p: MARKERS[slots[w]] for w, p in (*primaries, control)} |
                    {child[1]: MARKERS[expected_child_slot] if expected_child_slot else {}, control_child[1]: MARKERS[3]}}
        after = reconcile(session, before, slots, expected)
        show(session, name, after)
        return after

    initial = phase("one primary (Atlas-A)", (a,), 1)
    second = primary(session, repo, "Atlas-B")
    bench.require(second[0] not in initial["workspace"] and second[1] not in initial["pane"], "second primary reused live ID")
    slots[second[0]] = 2
    verify(repo)
    verify(checkout)
    opened = session.rpc("worktree.open", {"workspace_id": second[0], "path": str(checkout), "focus": False,
                                           "trust_repository": False})
    bench.require(opened.get("already_open") is True and pair(opened, "worktree_opened") == child,
                  "second primary could not register the same linked Workspace")
    seed_agent(session, second, "Atlas-B")
    ambiguous = phase("two primary (Atlas-A and Atlas-B)", (a, second), None, initial)

    result = session.rpc("workspace.close", {"workspace_id": a[0], "close_group": False})
    bench.require(result["type"] == "ok", "single primary close not acknowledged")
    verify(repo)
    verify(checkout)
    verify_other(other_checkout)
    resolved = phase("resolved (Atlas-B)", (second,), 2, ambiguous)

    try:
        session.rpc("workspace.close", {"workspace_id": second[0], "close_group": False})
    except bench.CheckError as exc:
        bench.require(str(exc) == "workspace.close: RPC error (workspace_group_close_required)",
                      "unexpected error closing last primary")
    else:
        raise bench.CheckError("last-primary close unexpectedly accepted; no orphan verdict")
    bench.require(stable_view(session) == resolved, "last-primary refusal changed the scene")
    verify(checkout)
    print("PASS last-primary close refused without group intent; SKIP zero-primary live topology", flush=True)
    print("OBS visual order is manual; markers here are test reconciliation, not plugin hooks", flush=True)


def verify_cleanup(session):
    bench.require(not os.path.lexists(session.root / "worktree-client.pending"),
                  "TUI cleanup unconfirmed; private profile retained")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        life.run(args.herdr, config_text=CONFIG, scenario=experiment, verify_cleanup=verify_cleanup)
    except bench.CheckError as exc:
        reason = str(exc)
        if ": RPC error (" in reason:
            reason = reason.split(": RPC error (", 1)[0] + ": RPC rejected"
        print(f"FAIL {reason}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL Worktree I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS Worktree API checks and cleanup; see SKIP and visual OBS", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
