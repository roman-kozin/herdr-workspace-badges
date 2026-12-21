"""Manual Herdr 0.9.5 linked-plugin unlink probe; no install or TUI."""

import argparse
import json
import os
import re
import signal
import subprocess
import sys
import time
from pathlib import Path
from types import SimpleNamespace
from typing import Any, cast

import check_hooks as hooks
import check_lifecycle as life
import check_sessions as bench

HOOK_WAIT = 10
UNLINK_WAIT = 5  # Shared RPC budget is stricter: 3 s.
RUN_TARGET = 60
VISIBLE, SERVICE, CONTROL = "unlink_visible", "unlink_service", "unlink_control"
SOURCE, CONTROL_SOURCE = "unlink-probe", "unlink-probe-control"
EVENT = "workspace.created"


def worker_argv(python, folder, mode):
    alarm = ("import signal,time; signal.signal(signal.SIGALRM,signal.SIG_DFL); "
             f"deadline=time.monotonic()+{HOOK_WAIT}; signal.alarm({HOOK_WAIT}); "
             "signal.pthread_sigmask(signal.SIG_UNBLOCK,{signal.SIGALRM}); ")
    bootstrap = ((alarm if mode == "hook" else "deadline=None; ")
                 + "import runpy,sys; sys.path.insert(0,sys.argv[1]); "
                   "runpy.run_path(sys.argv[1]+'/check_uninstall.py',run_name='worker',"
                   "init_globals={'worker_deadline':deadline})")
    return [str(python), "-I", "-S", "-B", "-c", bootstrap, str(folder), mode]


def manifest(python, folder):
    argv = json.dumps(worker_argv(python, folder, "hook"))
    return (f'id = "{hooks.PLUGIN}"\nname = "Unlink probe"\nversion = "0.1.0"\n'
            f'min_herdr_version = "0.9.5"\nplatforms = ["macos"]\n\n[[events]]\non = "{EVENT}"\ncommand = {argv}\n')


def publish(folder, name, value):
    bench.check_interrupt()
    stage = folder / (name + ".tmp")
    out = folder / name
    bench.require(not os.path.lexists(out), "duplicate handshake")
    with stage.open("x", encoding="ascii") as handle:
        json.dump(value, handle)
    life.owned(folder.parent, stage)
    stage.rename(out)


def read(folder, name):
    path = folder / name
    if not os.path.lexists(path):
        return None
    life.owned(folder.parent, path)
    return hooks.read_json(path)


def wait_for(deadline, condition):
    while time.monotonic() < deadline:
        bench.check_interrupt()
        found = condition()
        if found is not None and time.monotonic() < deadline:
            return found
        time.sleep(0.02)  # Poll for positive evidence, not for elapsed time as evidence.
    raise bench.CheckError("probe phase timed out")


def endpoint(folder, *, hook):
    root = folder.parent
    life.owned(root, folder, directory=True)
    grant = read(folder, "probe.json")
    if not isinstance(grant, dict):
        raise bench.CheckError("probe not admitted")
    name, pid = grant["session"], grant["pid"]
    bench.require(re.fullmatch(r"l[a-f0-9]{8}", name) and type(pid) is int and pid > 1, "invalid server identity")
    address = os.environ.get("HERDR_SOCKET_PATH")
    directory = root / "c" / "herdr" / "sessions" / name
    paths = [directory / item for item in ("herdr.sock", "herdr-client.sock")]
    bench.require(address == str(paths[0]) and paths[0].is_absolute(), "missing or wrong probe API socket")
    if hook:
        bench.require(os.environ.get(life.NONCE) == grant["nonce"] and os.getpgrp() == os.getsid(0) == pid
                      and os.environ.get("HERDR_PLUGIN_EVENT") == EVENT, "unexpected hook admission")
    else:
        bench.require(not any(k.startswith("HERDR_") and k != "HERDR_SOCKET_PATH" for k in os.environ),
                      "unexpected plugin or pane environment")
    session = bench.Session.__new__(bench.Session)
    session.root, session.label, session.paths = root, "unlink probe", paths
    session.version = grant["version"]
    session.process = cast(Any, SimpleNamespace(pid=pid, poll=lambda: None))
    session.sockets = [tuple(item) for item in grant["sockets"]]
    bench.require(session.socket_identities() == session.sockets, "probe socket replaced")
    return session, tuple(grant["target"])


def maps(session):
    data = bench.snapshot(session)
    hooks.snapshot_ids(data)
    return {(kind, row[f"{kind}_id"]): row.get("tokens", {})
            for kind, field in (("workspace", "workspaces"), ("pane", "panes")) for row in data[field]}


def patch(session, kind, ident, tokens, source=SOURCE):
    bench.check_interrupt()
    result = session.rpc(hooks.METADATA[kind], {f"{kind}_id": ident, "source": source, "tokens": tokens})
    bench.require(result.get("type") == "ok", "test metadata write not acknowledged")


def keys(kind):
    return (VISIBLE, SERVICE) if kind == "workspace" else (VISIBLE,)


def marker(session, target, value):
    for kind, ident in zip(("workspace", "pane"), target, strict=True):
        patch(session, kind, ident, dict.fromkeys(keys(kind), value))


def expected(view, target, value):
    result = {obj: dict(tokens) for obj, tokens in view.items()}
    for kind, ident in zip(("workspace", "pane"), target, strict=True):
        for key in keys(kind):
            if value is None:
                result[kind, ident].pop(key, None)
            else:
                result[kind, ident][key] = value
    return result


def worker(folder, mode, deadline=None):
    session, target = endpoint(folder, hook=mode == "hook")
    before = maps(session)
    if mode == "clear":
        bench.require(all(all(key in before[kind, ident] for key in keys(kind))
                          for kind, ident in zip(("workspace", "pane"), target, strict=True)), "empty cleanup fixture")
        marker(session, target, None)
        bench.require(maps(session) == expected(before, target, None), "external cleanup readback mismatch")
        return
    if mode != "hook" or deadline is None:
        raise bench.CheckError("unexpected worker mode or missing deadline")
    try:
        context = json.loads(os.environ["HERDR_PLUGIN_CONTEXT_JSON"])
    except (KeyError, ValueError):
        raise bench.CheckError("invalid hook context") from None
    role = "old" if read(folder, "old.enter") is None else "new"
    publish(folder, role + ".enter", {"workspace": context["workspace_id"], "deadline": deadline})
    wait_for(deadline, lambda: read(folder, role + ".release"))
    marker(session, target, role)


def create(session):
    result = session.rpc("workspace.create", {"cwd": str(session.root), "focus": False})
    workspace = bench.result_payload(result, "workspace_created", "workspace")
    pane = bench.result_payload(result, "workspace_created", "root_pane")
    bench.require(pane["workspace_id"] == workspace["workspace_id"], "unexpected fixture membership")
    return workspace["workspace_id"], pane["pane_id"]


def clear_external(session, python, folder, deadline):
    bench.check_interrupt()
    budget = min(8, deadline - time.monotonic())
    bench.require(budget > 0, "external cleanup budget exhausted")
    life.owned(session.root, folder, directory=True)
    life.owned(session.root, folder / "check_uninstall.py")
    result = subprocess.run(worker_argv(python, folder, "clear"),
                            env={"HERDR_SOCKET_PATH": str(session.paths[0])}, cwd=folder,
                            stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                            timeout=budget, check=False)
    bench.require(result.returncode == 0, "external cleanup failed")


def logs(session):
    return hooks.log_entries(session, 5)


def entered(session, folder, role, wid, previous, deadline):
    def observe():
        handshake = read(folder, role + ".enter")
        journal = logs(session)
        fresh = journal.keys() - previous
        bench.require(previous <= journal.keys() and len(fresh) <= 1, "unexpected hook journal")
        if fresh:
            key = next(iter(fresh))
            entry = journal[key]
            bench.require(entry.get("event") == EVENT and entry["status"] == "running", "hook did not pause")
            if handshake is not None:
                bench.require(handshake["workspace"] == wid and time.monotonic() < handshake["deadline"],
                              "hook admission identity or deadline mismatch")
                return key, min(deadline, handshake["deadline"])
        return None
    return wait_for(deadline, observe)


def finished(session, key, known, deadline):
    def observe():
        journal = logs(session)
        bench.require(journal.keys() == known, "hook journal changed unexpectedly")
        return None if journal[key]["status"] == "running" else journal[key]
    return wait_for(deadline, observe)


def unlink(session, folder):
    bench.check_interrupt()
    registry, lock, _, _ = hooks.profile_paths(session.root, session.env)
    for path in (registry, lock, folder / "herdr-plugin.toml"):
        life.owned(session.root, path)
    deadline = time.monotonic() + UNLINK_WAIT
    result = session.rpc("plugin.unlink", {"plugin_id": hooks.PLUGIN})
    bench.require(time.monotonic() < deadline, "unlink RPC exceeded budget")
    bench.require(result.get("type") == "plugin_unlinked" and result.get("plugin_id") == hooks.PLUGIN
                  and result.get("removed") is True, "unlink not confirmed")
    life.owned(session.root, registry)
    listed = session.rpc("plugin.list")
    bench.require(hooks.read_json(registry) == [] and listed.get("type") == "plugin_list"
                  and listed.get("plugins") == [], "registry or live unlink not confirmed")


def experiment(generations, binary, python, env):
    deadline = time.monotonic() + RUN_TARGET - 5  # Preflight has its own 5 s process limit.
    session = generations.start(binary, env)
    target = create(session)
    initial = maps(session)
    bench.require(initial == {("workspace", target[0]): {}, ("pane", target[1]): {}}, "unexpected initial fixture")
    for kind, ident in zip(("workspace", "pane"), target, strict=True):
        patch(session, kind, ident, {CONTROL: "control"}, CONTROL_SOURCE)
    baseline = {obj: {CONTROL: "control"} for obj in initial}
    marker(session, target, "seed")
    bench.require(maps(session) == expected(baseline, target, "seed"), "seed readback mismatch")
    path = life.register(session, python, build_manifest=manifest, extra_script="check_uninstall.py")
    folder = path.parent
    publish(folder, "probe.json", {"session": session.name, "pid": session.process.pid, "sockets": session.sockets,
                                   "nonce": generations.nonce, "target": target, "version": session.version})
    bench.require(not logs(session), "unexpected hook before trigger")
    wid, pid = create(session)
    baseline.update({("workspace", wid): {}, ("pane", pid): {}})
    old, old_deadline = entered(session, folder, "old", wid, set(), deadline)
    bench.require(maps(session) == expected(baseline, target, "seed"), "old hook wrote before release")
    clear_external(session, python, folder, old_deadline)
    bench.require(maps(session) == baseline, "pre-unlink cleanup mismatch")
    wid, pid = create(session)
    baseline.update({("workspace", wid): {}, ("pane", pid): {}})
    new, new_deadline = entered(session, folder, "new", wid, {old}, old_deadline)
    bench.require(maps(session) == baseline, "new hook wrote before release")
    publish(folder, "new.release", True)
    result = finished(session, new, {old, new}, new_deadline)
    pre_unlink = expected(baseline, target, "new")
    bench.require(result["status"] == "succeeded" and result.get("exit_code") == 0
                  and maps(session) == pre_unlink and logs(session)[old]["status"] == "running"
                  and time.monotonic() < old_deadline, "pre-unlink order or readback mismatch")
    life.registry(session, path, True)
    unlink(session, folder)
    bench.require(maps(session) == pre_unlink and time.monotonic() < old_deadline,
                  "unlink changed maps or expired old hook window")
    status = logs(session)[old]["status"]
    if status == "running":
        publish(folder, "old.release", True)
    result = finished(session, old, {old, new}, deadline)
    in_time = time.monotonic() < old_deadline
    understood = True
    if result["status"] == "succeeded" and result.get("exit_code") == 0:
        bench.require(status == "running" and maps(session) == expected(baseline, target, "old"),
                      "late hook readback mismatch")
        print("OBS old hook wrote after confirmed unlink; new hook wrote before unlink", flush=True)
    else:
        bench.require(result["status"] == "failed" and maps(session) == pre_unlink,
                      "old hook outcome or partial write not understood")
        understood = result.get("exit_code") is None
        print("OBS old hook ended unsuccessfully without a visible write; cause not established", flush=True)
        print("SKIP proof of a successful late write", flush=True)
    clear_external(session, python, folder, deadline)
    bench.require(maps(session) == baseline and time.monotonic() < deadline, "post-unlink cleanup mismatch or timeout")
    print("PASS unlink confirmed in private registry and live server; full maps and controls verified", flush=True)
    print("PASS nonempty fixture cleared externally before and after unlink on the same server", flush=True)
    bench.require(in_time and understood, "old hook timed out or reported a worker failure")
    print("SKIP ownership, general hook barrier and product CLI", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        life.run(args.herdr, scenario=experiment)
    except bench.CheckError as exc:
        print(f"FAIL {exc}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL unlink fixture or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS unlink experiment", flush=True)
    return 0


if __name__ == "worker":
    try:
        worker(Path(__file__).parent, sys.argv[2], globals().get("worker_deadline"))
    except Exception:  # noqa: BLE001 — no raw context or output from workers.
        raise SystemExit(1) from None
elif __name__ == "__main__":
    raise SystemExit(main())
