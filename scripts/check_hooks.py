"""Manual, offline Herdr 0.9.5 event-hook experiment; no install or Refresh."""

import argparse
import fcntl
import json
import os
import platform
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from collections import Counter
from contextlib import contextmanager
from functools import partial
from pathlib import Path
from types import SimpleNamespace
from typing import Any, cast

import check_sessions as bench
from preview_badges import git_fixture, private_path

PLUGIN = "example.badge-hooks-probe"
KEY = "hook_probe_badge"
EVENTS = ("workspace.created", "pane.created", "pane.agent_status_changed", "pane.moved", "worktree.created")
STRESS_EVENTS = EVENTS + ("pane.closed", "workspace.closed")
STRESS_LOG_LIMIT = 80  # Below Herdr's 200-record cap; the largest burst expects under 32 hooks.
HOOK_SECONDS = 12
MAX_REPLANS = 2
SNAPSHOT = "session.snapshot"
METADATA = {kind: f"{kind}.report_metadata" for kind in ("workspace", "pane")}
RPC_STEPS = {SNAPSHOT: "snapshot", **dict.fromkeys(METADATA.values(), "diff")}
RPC_CODES = ("pane_not_found", "workspace_not_found", "unknown")
NOT_FOUND = {kind: f"diff.rpc.{method}.{kind}_not_found" for kind, method in METADATA.items()}
HOOK_TAGS = {
    "setup.error", "lock.error", "reconcile.error", "snapshot.error", "diff.error",
    "snapshot.invalid", "diff.target_still_present", "diff.replan_limit",
    *(f"{step}.rpc.{method}.{code}" for method, step in RPC_STEPS.items() for code in RPC_CODES),
}
HOOK_MARKERS = {f"WSB_DIAG:{tag}\n": tag for tag in HOOK_TAGS}
STRESS_PHASES = ("stress create/close", "stress moves", "stress injected omission", "stress silence", "stress recovery")
CONFIG = bench.CONFIG + f'''
[ui.sidebar.spaces]
rows = [["state_icon", "${KEY}", "workspace"]]
[ui.sidebar.agents]
rows = [["state_icon", "${KEY}", "agent"]]
'''


def manifest(python, handler, stress=False):
    # Arm an OS default-action alarm before loading the handler or taking a lock.
    bootstrap = ("import signal,sys; signal.signal(signal.SIGALRM,signal.SIG_DFL); "
                 f"signal.alarm({HOOK_SECONDS}); signal.pthread_sigmask(signal.SIG_UNBLOCK,{{signal.SIGALRM}}); "
                 "import runpy; sys.path.insert(0,sys.argv[1]); "
                 "runpy.run_path(sys.argv[1]+'/check_hooks.py',run_name='hook')")
    argv = json.dumps([str(python), "-I", "-S", "-B", "-c", bootstrap, str(handler)], ensure_ascii=False)
    return (f'id = "{PLUGIN}"\nname = "Badge hook probe"\nversion = "0.1.0"\n'
            'min_herdr_version = "0.9.5"\nplatforms = ["macos"]\n' +
            ''.join(f'\n[[events]]\non = "{event}"\ncommand = {argv}\n' for event in (STRESS_EVENTS if stress else EVENTS)))


def plan(data):
    spaces = {w["workspace_id"]: w.get("worktree") for w in data["workspaces"]}
    roots = {}
    for wid, info in spaces.items():
        if not info or not info["is_linked_worktree"]:
            roots[wid] = wid
            continue
        key = info["repo_key"]
        bench.require(bool(key), "missing public repo_key")
        primary = [other for other, meta in spaces.items()
                   if meta and not meta["is_linked_worktree"] and meta["repo_key"] == key]
        roots[wid] = wid if not primary else primary[0] if len(primary) == 1 else None
    for kind, objects in (("workspace", data["workspaces"]), ("pane", data["panes"])):
        for obj in objects:
            wid = obj["workspace_id"]
            root = roots[wid]
            yield kind, obj, root if kind == "pane" or root == wid else None


class HookFault(bench.CheckError):
    pass


def hook_rpc(method, call):
    try:
        return call()
    except bench.CheckError as exc:
        prefix = f"{method}: RPC error ("
        text = str(exc)
        if text.startswith(prefix):
            code = next((code for code in RPC_CODES if text == f"{prefix}{code})"), "unknown")
            raise HookFault(f"{RPC_STEPS[method]}.rpc.{method}.{code}") from None
        raise


def snapshot_ids(data):
    def index(collection, key):
        rows = data.get(collection)
        if not isinstance(rows, list):
            raise HookFault("snapshot.invalid")
        result = {}
        for row in rows:
            ident = row.get(key) if isinstance(row, dict) else None
            if not isinstance(ident, str) or not ident or ident in result:
                raise HookFault("snapshot.invalid")
            tokens = row.get("tokens", {})
            if not isinstance(tokens, dict) or any(not isinstance(value, str) for value in tokens.values()):
                raise HookFault("snapshot.invalid")
            result[ident] = row
        return result

    spaces = index("workspaces", "workspace_id")
    panes = index("panes", "pane_id")
    counts = Counter()
    for pane in panes.values():
        wid = pane.get("workspace_id")
        if not isinstance(wid, str) or wid not in spaces:
            raise HookFault("snapshot.invalid")
        counts[wid] += 1
    for wid, space in spaces.items():
        count = space.get("pane_count")
        info = space.get("worktree")
        if (type(count) is not int or count != counts[wid]
                or (info is not None and (not isinstance(info, dict)
                    or type(info.get("is_linked_worktree")) is not bool
                    or not isinstance(info.get("repo_key"), str) or not info["repo_key"]))):
            raise HookFault("snapshot.invalid")
    return {"workspace": spaces.keys(), "pane": panes.keys()}


def hook_snapshot(session):
    with hook_stage("snapshot.error"):
        data = hook_rpc(SNAPSHOT, partial(bench.snapshot, session))
        return data, snapshot_ids(data)


def reconcile(session):
    data, ids = hook_snapshot(session)
    replans = Counter()
    while True:  # Called under the hook lock and the original process alarm.
        for kind, obj, value in plan(data):
            if obj.get("tokens", {}).get(KEY) == value:
                continue
            key = f"{kind}_id"
            method = METADATA[kind]
            target = obj[key]
            params = {key: target, "source": PLUGIN, "tokens": {KEY: value}}
            with hook_stage("diff.error"):
                try:
                    hook_rpc(method, partial(session.rpc, method, params))
                except HookFault as exc:
                    if str(exc) != NOT_FOUND[kind] or target not in ids[kind]:
                        raise
                    if sum(replans.values()) == MAX_REPLANS:
                        raise HookFault("diff.replan_limit") from None
                    fresh, fresh_ids = hook_snapshot(session)
                    if target in fresh_ids[kind]:
                        raise HookFault("diff.target_still_present") from None
                    replans[kind] += 1
                    data, ids = fresh, fresh_ids
                    break
        else:
            return replans


@contextmanager
def hook_stage(tag):
    try:
        yield
    except HookFault:
        raise
    except Exception:  # noqa: BLE001 — discard original exception text at the hook boundary.
        raise HookFault(tag) from None


def hook():
    started = time.monotonic_ns()
    folder = Path(__file__).parent
    root = folder.parent
    private_path(root, folder)
    settings = folder / "endpoint.json"
    private_path(root, settings)
    cfg = read_json(settings)
    pid = cfg["pid"]
    bench.require(pid > 1 and os.getpgrp() == os.getsid(0) == pid, "hook outside server process group")
    session = bench.Session.__new__(bench.Session)
    session.root, session.label, session.version = root, "hook", cfg["version"]
    session.process = cast(Any, SimpleNamespace(pid=pid, poll=lambda: None))
    session.paths = [root / "c" / "herdr" / "sessions" / cfg["name"] / name
                     for name in ("herdr.sock", "herdr-client.sock")]
    bench.require(os.environ.get("HERDR_SOCKET_PATH") == str(session.paths[0]), "unexpected hook endpoint")
    session.sockets = [tuple(item) for item in cfg["sockets"]]
    lock = folder / "lock"
    private_path(root, lock)
    with hook_stage("lock.error"), lock.open("rb") as handle:
        fcntl.flock(handle, fcntl.LOCK_EX)
        with hook_stage("reconcile.error"):
            stress = cfg.get("stress", False)
            event = os.environ.get("HERDR_PLUGIN_EVENT")
            skip = (stress and (folder / "omit").exists()
                    and not (event == "workspace.created" and (folder / "recover").exists()))
            replans = Counter() if skip else reconcile(session)
    if stress:
        print(json.dumps([started, time.monotonic_ns(), bool(skip), replans["workspace"], replans["pane"]]), flush=True)


def read_json(path):
    try:
        return json.loads(path.read_text(encoding="utf-8"))
    except (OSError, ValueError):
        raise bench.CheckError("invalid or unreadable private JSON") from None


def profile_paths(root, env):
    c, s = root / "c" / "herdr", root / "s" / "herdr"
    bench.require(env["XDG_CONFIG_HOME"] == str(c.parent) and env["XDG_STATE_HOME"] == str(s.parent),
                  "unexpected profile routing")
    paths = (c / "plugins.json", c / ".plugins.lock", c / "plugins" / "config" / PLUGIN, s / "plugins" / PLUGIN)
    for path in paths:
        private_path(root, path, exists=False)
    return paths


def register(session, python, stress=False):
    root = session.root
    paths = profile_paths(root, session.env)
    registry_path, lock_path, config_dir, state_dir = paths
    bench.require(not any(os.path.lexists(p) for p in (registry_path, config_dir, state_dir)),
                  "registry or plugin directories already exist")
    if os.path.lexists(lock_path):
        bench.require(stat.S_ISREG(lock_path.lstat().st_mode), "unexpected registry lock type")
    folder = root / "probe"
    private_path(root, folder, exists=False)
    folder.mkdir(mode=0o700)
    for name in ("check_hooks.py", "check_sessions.py", "preview_badges.py"):
        shutil.copyfile(Path(__file__).resolve().with_name(name), folder / name)
    (folder / "lock").touch(mode=0o600)
    (folder / "endpoint.json").write_text(json.dumps({"pid": session.process.pid, "name": session.name,
                                                     "sockets": session.sockets, "version": session.version,
                                                     "stress": stress}), encoding="ascii")
    path = folder / "herdr-plugin.toml"
    path.write_text(manifest(python, folder, stress), encoding="utf-8")
    private_path(root, path)
    result = session.rpc("plugin.link", {"path": str(path), "enabled": True})
    plugin = bench.result_payload(result, "plugin_linked", "plugin")
    for item in profile_paths(root, session.env):
        private_path(root, item)
    registry = read_json(paths[0])
    for entry in (plugin, *registry):
        bench.require(entry["plugin_id"] == PLUGIN and entry["enabled"] is True
                      and entry["manifest_path"] == str(path) and entry["plugin_root"] == str(folder)
                      and entry["source"]["kind"] == "local" and not entry.get("warnings"),
                      "unexpected plugin registry entry or manifest warnings")
    bench.require(len(registry) == 1 and all(p.is_dir() for p in paths[2:]), "unexpected private registry or dirs")


def log_entries(session, limit):
    result = session.rpc("plugin.log.list", {"plugin_id": PLUGIN, "limit": limit})
    bench.require(result["type"] == "plugin_log_list" and len(result["logs"]) < limit,
                  "hook log unavailable or saturated")
    entries = {entry["log_id"]: entry for entry in result["logs"]}
    bench.require(len(entries) == len(result["logs"]), "duplicate hook log ID")
    return entries


def logs(session):
    return {key: (entry["event"], entry["status"], entry.get("exit_code"))
            for key, entry in log_entries(session, 50).items()}


def settle(session, before, event, check):
    deadline = time.monotonic() + 16
    last, since = None, 0
    while time.monotonic() < deadline:
        bench.check_interrupt()
        current = logs(session)
        bench.require(before.keys() <= current.keys(), "hook log rotated")
        fresh = {k: v for k, v in current.items() if k not in before}
        bench.require(all(name in EVENTS and status != "failed" for name, status, _ in fresh.values()),
                      f"{event}: unexpected or failed hook")
        if fresh != last:
            last, since = fresh, time.monotonic()
        if (any(name == event for name, _, _ in fresh.values())
                and all((status, code) == ("succeeded", 0) for _, status, code in fresh.values())
                and time.monotonic() - since >= 0.35):
            data = bench.snapshot(session)
            if check(data) and logs(session) == current:
                print(f"PASS {event}: {', '.join(name for name, _, _ in fresh.values())}", flush=True)
                return current
        time.sleep(0.05)
    raise bench.CheckError(f"{event}: missing delivery or incorrect readback after settling")


def readback(data, spaces, panes):
    actual_spaces = {w["workspace_id"]: w.get("tokens", {}).get(KEY) for w in data["workspaces"]}
    actual_panes = {p["pane_id"]: (p["workspace_id"], p.get("tokens", {}).get(KEY)) for p in data["panes"]}
    return actual_spaces == spaces and actual_panes == panes


def exercise(session, repo, verify_checkout):
    baseline = logs(session)
    bench.require(not baseline, "unexpected hook invocation before first stimulus")
    spaces, panes = {}, {}

    def rpc(method, **params):
        bench.check_interrupt()
        return session.rpc(method, params)

    def expect(data):
        return readback(data, spaces, panes)

    def create(label, cwd, before):
        created = rpc("workspace.create", label=label, cwd=str(cwd), focus=True)
        space = bench.result_payload(created, "workspace_created", "workspace")
        pane = bench.result_payload(created, "workspace_created", "root_pane")
        wid, pid = space["workspace_id"], pane["pane_id"]
        spaces[wid] = wid
        panes[pid] = (wid, wid)
        return wid, pid, space["active_tab_id"], settle(session, before, "workspace.created", expect)

    parent, source_pane, _, baseline = create("Primary", repo, baseline)
    destination, _, tab, baseline = create("Independent", session.root, baseline)
    rpc("pane.split", target_pane_id=source_pane, direction="right")
    added = [p for p in bench.snapshot(session)["panes"] if p["pane_id"] not in panes]
    bench.require(len(added) == 1 and added[0]["workspace_id"] == parent, "unexpected split pane")
    old = added[0]["pane_id"]
    panes[old] = (parent, parent)
    baseline = settle(session, baseline, "pane.created", expect)
    rpc("pane.report_agent", pane_id=old, source=PLUGIN, agent="codex", state="working")
    baseline = settle(session, baseline, "pane.agent_status_changed", lambda data: expect(data) and any(
        a["pane_id"] == old and a["agent"] == "codex" and a["agent_status"] == "working" for a in data["agents"]))
    moved = bench.result_payload(rpc("pane.move", pane_id=old, focus=True,
                                destination={"type": "tab", "tab_id": tab, "split": "right"}),
                                 "pane_move", "move_result")
    new = moved["pane"]["pane_id"]
    bench.require(moved["changed"] is True and moved["previous_pane_id"] == old and new not in panes
                  and moved["pane"]["workspace_id"] == destination, "unexpected pane move identity")
    del panes[old]
    panes[new] = (destination, destination)
    baseline = settle(session, baseline, "pane.moved", expect)

    path = session.root / "linked"
    private_path(session.root, repo)
    source_panes = [p for p in bench.snapshot(session)["panes"] if p["workspace_id"] == parent]
    bench.require(len(source_panes) == 1 and source_panes[0]["pane_id"] == source_pane
                  and source_panes[0].get("cwd") == str(repo)
                  and source_panes[0].get("foreground_cwd") in (None, str(repo)),
                  "unexpected source workspace checkout")
    verify_checkout(repo)
    private_path(session.root, path, exists=False)
    bench.require(not os.path.lexists(path), "linked checkout path already exists")
    linked = rpc("worktree.create", workspace_id=parent, path=str(path), branch="hook-probe-linked",
                 base="main", label="Linked", focus=False, trust_repository=False)
    verify_checkout(path)
    child = bench.result_payload(linked, "worktree_created", "workspace")["workspace_id"]
    pane = bench.result_payload(linked, "worktree_created", "root_pane")["pane_id"]
    bench.require(child not in spaces and pane not in panes, "unexpected linked identity")
    spaces[child] = None
    panes[pane] = (child, parent)

    def linked_ok(data):
        group = {w["workspace_id"]: w["worktree"] for w in data["workspaces"] if w.get("worktree")}
        return (expect(data) and set(group) == {parent, child} and bool(group[parent]["repo_key"])
                and all(meta["repo_key"] == group[parent]["repo_key"]
                        and meta["is_linked_worktree"] is (wid == child)
                        and Path(meta["checkout_path"]) == checkout and Path(meta["repo_root"]) == repo
                        for wid, checkout in ((parent, repo), (child, path)) for meta in (group[wid],)))

    final = settle(session, baseline, "worktree.created", linked_ok)
    return spaces, panes, set(final)


def hook_failure(entry, phase):
    event, status = entry.get("event"), entry.get("status")
    unexpected = event not in STRESS_EVENTS
    failed = status not in ("running", "succeeded")
    if not unexpected and not failed:
        return
    reasons = "+".join(reason for reason, active in (("unexpected_event", unexpected), ("unsuccessful_status", failed))
                       if active)
    code = entry.get("exit_code")
    exit_code = "missing" if code is None else str(code) if type(code) is int and code in (0, 1) else "unknown"
    stderr = entry.get("stderr")
    diag = HOOK_MARKERS.get(stderr, "unknown") if status == "failed" and type(stderr) is str else "unknown"
    phase = phase if phase in STRESS_PHASES else "unknown"
    event = event if not unexpected else "unknown"
    status = status if status in ("running", "succeeded", "failed") else "unknown"
    raise bench.CheckError(f"stress delivery: failed or unexpected hook; phase={phase}; reason={reasons}; "
                           f"event={event}; status={status}; exit_code={exit_code}; diag={diag}")


def stress_logs(session, before, phase):
    current = log_entries(session, STRESS_LOG_LIMIT)
    bench.require(before <= current.keys(), "stress delivery: hook log rotated")
    fresh = {key: entry for key, entry in current.items() if key not in before}
    for entry in fresh.values():
        hook_failure(entry, phase)
    return fresh


def timing(entry):
    try:
        value = json.loads(entry.get("stdout") or "null")
    except (ValueError, TypeError):
        raise bench.CheckError("stress delivery: invalid hook timing JSON") from None
    bench.require(isinstance(value, list) and len(value) == 5 and type(value[0]) is int
                  and type(value[1]) is int and 0 < value[0] < value[1] and type(value[2]) is bool
                  and all(type(count) is int and 0 <= count <= MAX_REPLANS for count in value[3:])
                  and sum(value[3:]) <= MAX_REPLANS and (not value[2] or not any(value[3:]))
                  and entry.get("exit_code") == 0, "stress delivery: missing or invalid hook timing")
    return value


def overlaps(intervals):
    end = 0
    for start, finish, *_ in sorted(intervals):
        if start < end:
            return True
        end = finish
    return False


def stress_boundary(session, before, expected, phase):
    deadline = time.monotonic() + 16
    last, since = None, 0.0
    while time.monotonic() < deadline:
        bench.check_interrupt()
        fresh = stress_logs(session, before, phase)
        if fresh != last:
            last, since = fresh, time.monotonic()
        counts = Counter(entry["event"] for entry in fresh.values())
        if (counts >= expected and all(entry["status"] == "succeeded" for entry in fresh.values())
                and time.monotonic() - since >= 0.5):
            bench.require(all(counts[name] == expected[name]
                              for name in ("workspace.created", "pane.created", "pane.moved", "workspace.closed")),
                          "stress delivery: unexpected event count")
            return fresh, {key: timing(entry) for key, entry in fresh.items()}
        time.sleep(0.05)
    raise bench.CheckError("stress delivery: missing events or unfinished hooks at deadline")


def stress_exercise(session, spaces, panes, before):
    seen_spaces, seen_panes = set(spaces), set(panes)
    terminals = {}

    def rpc(method, **params):
        bench.check_interrupt()
        return session.rpc(method, params)

    def add_pane(pane, wid):
        pid = pane["pane_id"]
        bench.require(pid and pid not in seen_panes and pane["workspace_id"] == wid,
                      "stress step: missing or reused pane ID")
        terminal = pane["terminal_id"]
        bench.require(bool(terminal), "stress step: missing terminal ID")
        seen_panes.add(pid)
        terminals[pid] = terminal
        panes[pid] = wid, wid
        return pid

    def create():
        result = rpc("workspace.create", label="Stress fixture", cwd=str(session.root), focus=False)
        space = bench.result_payload(result, "workspace_created", "workspace")
        wid, tab = space["workspace_id"], space["active_tab_id"]
        bench.require(wid and wid not in seen_spaces and tab, "stress step: missing or reused Space/tab ID")
        seen_spaces.add(wid)
        spaces[wid] = wid
        pid = add_pane(bench.result_payload(result, "workspace_created", "root_pane"), wid)
        return wid, tab, pid

    def split(wid, pid):
        return add_pane(bench.result_payload(rpc("pane.split", target_pane_id=pid, direction="right"),
                                             "pane_info", "pane"), wid)

    def move(pid, target):
        wid, tab, _ = target
        result = bench.result_payload(rpc("pane.move", pane_id=pid, focus=False,
                                        destination={"type": "tab", "tab_id": tab, "split": "right"}),
                                      "pane_move", "move_result")
        pane = result["pane"]
        bench.require(result["changed"] is True and result["previous_pane_id"] == pid and pane["tab_id"] == tab
                      and pane["terminal_id"] == terminals[pid],
                      "stress step: move did not return the expected replacement")
        new = add_pane(pane, wid)
        del panes[pid]
        return new

    def checkpoint(label, expected, check=None, skipped=None):
        nonlocal before
        fresh, intervals = stress_boundary(session, before, Counter(expected), label)
        bench.require({key for key, span in intervals.items() if not span[2]}
                      == (set(fresh) if skipped is None else {key for key, entry in fresh.items()
                                                             if entry["event"] == skipped}),
                      f"{label}: unexpected reconciliation or intentional skip")
        counts = Counter(entry["event"] for entry in fresh.values())
        print(f"PASS {label} delivery: {dict(sorted(counts.items()))}", flush=True)
        before |= fresh.keys()
        data = bench.snapshot(session)
        bench.require(readback(data, spaces, panes) if check is None else check(data),
                      f"{label}: incorrect snapshot after settling")
        bench.require(not stress_logs(session, before, label), f"{label}: hook log changed during readback")
        workspace_replans = sum(span[3] for span in intervals.values())
        pane_replans = sum(span[4] for span in intervals.values())
        print(f"{label} confirmed replans: workspace={workspace_replans}; pane={pane_replans}", flush=True)
        return intervals.values()

    # No convergence waits inside either burst. The original pane of each retained root stays alive.
    left, right, *temporary = [create() for _ in range(6)]
    moving = split(left[0], left[2])
    for wid, _, pid in temporary[:2]:
        extra = split(wid, pid)
        bench.require(rpc("pane.close", pane_id=extra)["type"] == "ok", "stress step: pane close not acknowledged")
        del panes[extra]
    for wid, _, pid in temporary:
        bench.require(rpc("workspace.close", workspace_id=wid)["type"] == "ok",
                      "stress step: workspace close not acknowledged")
        del spaces[wid], panes[pid]
    burst = checkpoint("stress create/close", {"workspace.created": 6, "pane.created": 9,
                                               "pane.closed": 2, "workspace.closed": 4})
    print("PASS stress create/close convergence", flush=True)
    # End at the other root so the copied initial badge cannot pass readback.
    route = (right, left, right, left, right)
    for target in route:
        moving = move(moving, target)
    transfers = checkpoint("stress moves", {"pane.moved": len(route)})
    print("PASS stress moves convergence", flush=True)
    overlap = overlaps(burst) or overlaps(transfers)
    print(f"{'PASS' if overlap else 'SKIP'} stress hook overlap: "
          f"{'measured handler lifetimes overlap, reconciliation is serialized' if overlap else 'not observed'}",
          flush=True)

    folder = session.root / "probe"
    omit, recover = folder / "omit", folder / "recover"
    for path in (omit, recover):
        private_path(session.root, path, exists=False)
        bench.require(not os.path.lexists(path), "stress fault control already exists")
    omit.touch(mode=0o600, exist_ok=False)
    moved = move(moving, left)

    def stale(data):
        for value in (None, right[0]):
            if readback(data, spaces, {**panes, moved: (left[0], value)}):
                return True
        return False

    checkpoint("stress injected omission", {"pane.moved": 1}, check=stale, skipped="")
    quiet_until = time.monotonic() + 1
    while time.monotonic() < quiet_until:
        bench.check_interrupt()
        bench.require(not stress_logs(session, before, "stress silence") and stale(bench.snapshot(session)),
                      "stress silence: late handler or unexpected repair before recovery stimulus")
        time.sleep(0.05)
    bench.require(not stress_logs(session, before, "stress silence") and stale(bench.snapshot(session)),
                  "stress silence: late handler or unexpected repair")
    print("PASS stress silence: deliberate omission left stale/absent metadata without active hooks", flush=True)
    # Keep suppressing move and companion hooks; only the unrelated create can repair.
    recover.touch(mode=0o600, exist_ok=False)
    create()
    checkpoint("stress recovery", {"workspace.created": 1, "pane.created": 1}, skipped="workspace.created")
    print("PASS stress recovery: unrelated workspace.created repaired metadata without Refresh", flush=True)
    bench.require(overlap, "stress overlap not confirmed")


def wait_group(pgid, seconds=HOOK_SECONDS + 2):
    bench.require(pgid > 1 and pgid != os.getpgrp(), "cleanup: invalid private group")
    deadline = time.monotonic() + seconds
    while True:
        try:
            os.killpg(pgid, 0)
        except ProcessLookupError:
            return
        except OSError:
            raise bench.CheckError("cleanup: cannot verify process group") from None
        bench.require(time.monotonic() < deadline, "cleanup: process group still present")
        time.sleep(0.05)


def stop_and_wait_group(session):
    process = session.process
    if process.poll() is None:
        try:
            if session.sockets is None:
                session.sockets = session.socket_identities()
            session.rpc("server.stop")
        except (OSError, bench.CheckError):
            pass  # The bounded wait and exit/socket checks decide the verdict.
        try:
            process.wait(timeout=5)
        except subprocess.TimeoutExpired:
            raise bench.CheckError("cleanup: own server did not stop; profile retained") from None
    wait_group(process.pid)


def cleanup(root, original, session):
    if session is not None:
        stop_and_wait_group(session)
    bench.require(root.resolve(strict=True) == root and bench.identity(root.lstat()) == original,
                  "cleanup: temporary root changed")
    clean_exit = session is None or (session.process.returncode == 0 and
                                    not any(os.path.lexists(p) for p in session.paths))
    try:
        shutil.rmtree(root)
    except OSError:
        raise bench.CheckError("cleanup: could not remove private profile") from None
    bench.require(clean_exit and not os.path.lexists(root), "cleanup: clean server exit or removal not confirmed")
    print("PASS cleanup: server exited, hook group absent, profile removed", flush=True)


def run(binary, stress=False):
    bench.require(platform.system() == "Darwin" and platform.machine() == "arm64", "expected macOS Apple Silicon")
    bench.require(os.isatty(0) and os.isatty(1) and os.environ.get("TERM_PROGRAM") == "ghostty"
                  and os.environ.get("HERDR_ENV") != "1" and not any(k.startswith("HERDR_") for k in os.environ),
                  "use a normal Ghostty tab outside Herdr")
    bench.require(binary.is_absolute(), "expected absolute Herdr path")
    try:
        binary = binary.resolve(strict=True)
        python = Path(sys.executable).resolve(strict=True)
        for path in (binary, python):
            bench.require(stat.S_ISREG(path.stat().st_mode) and os.access(path, os.X_OK), "expected executable file")
    except OSError:
        raise bench.CheckError("Herdr or Python executable unavailable") from None
    try:
        temporary = tempfile.mkdtemp(prefix="hb-", dir="/tmp")
        root = Path(temporary).resolve(strict=True)
        original = bench.identity(root.lstat())
    except OSError:
        raise bench.CheckError("could not establish private profile identity") from None
    session = None
    try:
        env = {"PATH": "/usr/bin:/bin", "LANG": "C", "TERM": "xterm-256color", "SHELL": "/bin/sh",
               "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_ALLOW_PROTOCOL": ""}
        for key, name in (("HOME", "h"), ("XDG_CONFIG_HOME", "c"), ("XDG_STATE_HOME", "s"),
                          ("XDG_DATA_HOME", "d"), ("XDG_CACHE_HOME", "k"), ("XDG_RUNTIME_DIR", "r"), ("TMPDIR", "t")):
            (root / name).mkdir(mode=0o700)
            env[key] = str(root / name)
        config = root / "c" / "herdr"
        config.mkdir(mode=0o700)
        (config / "config.toml").write_text(CONFIG, encoding="ascii")
        version = bench.preflight(binary, env, root)
        session = bench.Session(binary, root, env, "H", version)
        session.ready()
        pid = session.process.pid
        bench.require(os.getpgid(pid) == os.getsid(pid) == pid and pid != os.getpgrp(), "server group not isolated")
        repo, verify = git_fixture(session)
        register(session, python, stress)
        spaces, panes, before = exercise(session, repo, verify)
        if stress:
            stress_exercise(session, spaces, panes, before)
    finally:
        primary = sys.exc_info()[1]
        try:
            cleanup(root, original, session)
        except (bench.CheckError, OSError) as exc:
            if primary is None:
                raise
            reason = str(primary) if isinstance(primary, bench.CheckError) else type(primary).__name__
            failure = str(exc) if isinstance(exc, bench.CheckError) else "cleanup: profile or process check failed"
            raise bench.CheckError(f"{reason}; {failure}") from None
    bench.check_interrupt()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    parser.add_argument("--stress", action="store_true", help="fixed bursts and a deliberate missed reconciliation")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        run(args.herdr, args.stress)
    except bench.CheckError as exc:
        print(f"FAIL {exc}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL hook stand I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS hook experiment: delivery and readback converged without Refresh", flush=True)
    return 0


def hook_main():
    try:
        hook()
    except Exception as exc:  # noqa: BLE001 — no traceback or payloads in the server's hook log.
        tag = str(exc) if isinstance(exc, HookFault) else "setup.error"
        tag = tag if tag in HOOK_TAGS else "setup.error"
        print(f"WSB_DIAG:{tag}", file=sys.stderr, flush=True)
        return 1
    return 0


if __name__ == "hook":
    raise SystemExit(hook_main())
elif __name__ == "__main__":
    raise SystemExit(main())
