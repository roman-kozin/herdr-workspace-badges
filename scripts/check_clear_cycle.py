"""Private, one-shot admission gate and A/B clear-cycle driver."""

import json
import os
import signal
import stat
import sys
import time
from pathlib import Path

EVENT = "pane.created"


def gate(folder):
    if (folder.resolve(strict=True) != folder or folder.stat().st_uid != os.getuid()
            or stat.S_IMODE(folder.stat().st_mode) != 0o700):
        raise ValueError("cycle private folder")
    # The alarm survives exec; Go also sets its own reconciliation timeout.
    signal.signal(signal.SIGALRM, signal.SIG_DFL)
    signal.alarm(40)
    signal.pthread_sigmask(signal.SIG_UNBLOCK, {signal.SIGALRM})
    env = os.environ
    try:
        grant = json.loads((folder / "grant").read_text())
        context = json.loads(env["HERDR_PLUGIN_CONTEXT_JSON"])
        event = json.loads(env["HERDR_PLUGIN_EVENT_JSON"])
    except (OSError, ValueError, KeyError):
        raise ValueError("cycle invocation") from None
    pane = event["data"]["pane"]
    socket = Path(grant["socket"])
    info = socket.lstat()
    if not (socket.is_absolute() and socket.resolve(strict=True) == socket
            and stat.S_ISSOCK(info.st_mode) and info.st_uid == os.getuid()
            and [info.st_dev, info.st_ino] == grant["identity"]):
        raise ValueError("cycle socket identity")
    if not (os.getppid() == os.getpgrp() == os.getsid(0) == grant["pid"]
            and env["HERDR_SOCKET_PATH"] == grant["socket"]
            and env["HERDR_PLUGIN_ID"] == grant["plugin"] and env["HERDR_PLUGIN_EVENT"] == EVENT
            and context["invocation_source"] == "api" and context["correlation_id"] == EVENT
            and event["event"] == event["data"]["type"] == "pane_created"
            and pane["workspace_id"] == context["workspace_id"] == grant["workspace"]
            and all(isinstance(pane[k], str) and pane[k] for k in ("pane_id", "tab_id", "terminal_id"))):
        raise ValueError("cycle admission")
    role = grant["role"]
    if role not in ("old", "new") or time.monotonic() >= grant["deadline"]:
        raise ValueError("cycle grant")
    enter = folder / (role + ".enter")
    stage = folder / (role + ".stage")
    if os.path.lexists(enter):
        raise ValueError("cycle duplicate enter")
    with stage.open("x") as file:
        json.dump([os.getpid(), pane["pane_id"], pane["tab_id"], pane["terminal_id"]], file)
    stage.rename(enter)
    release = folder / (role + ".release")
    while time.monotonic() < grant["deadline"] and os.getppid() == grant["pid"]:
        if release.exists():
            try:
                admitted = json.loads(release.read_text())
            except (OSError, ValueError):
                raise ValueError("cycle release data") from None
            if type(admitted) is not int or admitted != os.getpid() or os.getppid() != grant["pid"]:
                raise ValueError("cycle release")
            binary = folder / "badges"
            if binary.resolve(strict=True) != binary or not binary.is_file() or binary.stat().st_uid != os.getuid():
                raise ValueError("cycle binary")
            # No shell: replace the gate in-place with the fixed private binary.
            os.execve(binary, [str(binary)], env)
        time.sleep(0.02)
    raise ValueError("cycle gate timeout")


def exercise(a, b, binary):
    # Imported only by the driver; the isolated gate runs with -I -S.
    import check_go_hooks as go
    import check_sessions as bench
    from check_lifecycle import owned
    from check_uninstall import publish, read, wait_for

    need = go.require
    folder = binary.parent
    script = folder / "gate.py"
    with script.open("xb") as file:
        file.write(Path(__file__).read_bytes())
    owned(a.root, script)
    argv = [str(go.executable(Path(sys.executable))), "-I", "-S", "-B", str(script)]
    identities = [(s.process.pid, s.sockets, s.paths) for s in (a, b)]
    need(a.process.pid != b.process.pid and not set(a.paths) & set(b.paths)
         and not set(a.sockets) & set(b.sockets), "cycle-endpoint-overlap")

    def view(s):
        pid, sockets, paths = identities[0 if s is a else 1]
        need((s.process.pid, s.socket_identities(), s.paths) == (pid, sockets, paths), "cycle-endpoint")
        return go.refresh_view(bench.snapshot(s))

    spaces, panes, wid = go.prepare_refresh(a)
    bspaces, bpanes, bwid = go.prepare_refresh(b)
    root_pane, = panes
    print(f"{'PASS' if (wid, root_pane) == (bwid, next(iter(bpanes))) else 'SKIP'} cycle ID collision", flush=True)
    text = go.manifest(binary, "clear") + f'\n[[events]]\non = "{EVENT}"\ncommand = {json.dumps(argv)}\n'
    go.register(a, binary, manifest_text=text)

    def listed(s):
        rows = s.rpc("plugin.list")
        need(rows.get("type") == "plugin_list" and isinstance(rows.get("plugins"), list), "cycle-plugin-list")
        rows = rows["plugins"]
        if not rows:
            return None
        need(len(rows) == 1 and rows[0]["plugin_id"] == go.PLUGIN and type(rows[0]["enabled"]) is bool,
             "cycle-plugin-entry")
        return rows[0]["enabled"]

    need(listed(a) is True and listed(b) is True, "cycle-refresh-admission")
    need(not go.refresh_logs(a) and not go.refresh_logs(b), "cycle-initial-logs")
    journal_b = go.invoke_refresh(b, binary, {}, lambda: view(b),
                                  lambda data: go.learn_refresh(data, bspaces, bpanes, [bwid]))
    baseline_b = go.refresh_expected(bspaces, bpanes)

    def snapshot():
        result = view(a)
        need(view(b) == baseline_b and go.refresh_logs(b) == journal_b, "cycle-b-changed")
        return result

    def expected(visible=True):
        return go.refresh_expected(spaces, panes, visible=visible)

    def learn(data):
        return go.learn_refresh(data, spaces, panes, [wid])

    logs = go.invoke_refresh(a, binary, {}, snapshot, learn)
    empty = go.refresh_expected({wid: (None, "survive")}, panes)
    go.invoke_clear_cli(a, binary, snapshot, empty, all=True)
    logs = go.invoke_refresh(a, binary, logs, snapshot, learn)
    logs = go.invoke_refresh(a, binary, logs, snapshot, expected(False), name="clear")
    logs = go.invoke_refresh(a, binary, logs, snapshot, expected())
    print("PASS cycle: Go Clear Action and CLI --all isolated to A", flush=True)

    def split():
        reply = a.rpc("pane.split", {"target_pane_id": root_pane, "direction": "right"})
        row = bench.result_payload(reply, "pane_info", "pane")
        pid, tab, terminal = (row[k] for k in ("pane_id", "tab_id", "terminal_id"))
        need(pid not in panes and row["workspace_id"] == wid and tab == panes[root_pane][2]
             and terminal not in {p[1] for p in panes.values()}, "cycle-split-identity")
        panes[pid] = (wid, terminal, tab, None)
        return [pid, tab, terminal]

    deadline = time.monotonic() + 30

    def history():
        rows = go.refresh_logs(a)
        need(all(rows.get(k) == v for k, v in logs.items()), "cycle-log-history")
        return rows

    def status(row):
        start, end = row.get("started_unix_ms"), row.get("finished_unix_ms")
        need(type(start) is int and start > 0 and (end is None or type(end) is int and end >= start),
             "cycle-hook-time")
        need(row.get("event") == EVENT and row.get("action_id") is None and row.get("command") == argv,
             "cycle-hook-log")
        state, code = row.get("status"), row.get("exit_code")
        need((state == "running" and end is None and code is None and row.get("error") is None)
             or (state == "succeeded" and end is not None and type(code) is int and code == 0 and row.get("error") is None)
             or (state == "failed" and end is not None and (code is None or type(code) is int and 0 < code <= 255)), "cycle-hook-status")
        return state

    pending = {}

    def admitted_status(rows, key):
        need(key in rows and rows[key].get("started_unix_ms") == pending[key][2], "cycle-lost-running")
        return status(rows[key])

    def enter(role):
        grant = {"pid": a.process.pid, "socket": str(a.paths[0]), "plugin": go.PLUGIN,
                 "identity": a.sockets[0], "workspace": wid, "role": role, "deadline": deadline}
        publish(folder, "grant.next", grant)
        (folder / "grant.next").replace(folder / "grant")
        started = time.time_ns() // 1_000_000
        target = split()

        def observe():
            rows = history()
            need(all(admitted_status(rows, k) == "running" for k in pending), "cycle-lost-running")
            fresh = rows.keys() - logs.keys() - pending.keys()
            need(len(fresh) <= 1, "cycle-extra-hook")
            if fresh:
                key, = fresh
                need(status(rows[key]) == "running" and started <= rows[key]["started_unix_ms"]
                     <= time.time_ns() // 1_000_000, "cycle-premature-exit")
                data = read(folder, role + ".enter")
                if data is not None:
                    need(isinstance(data, list) and data[1:] == target and type(data[0]) is int
                         and data[0] > 1 and os.getpgid(data[0]) == os.getsid(data[0]) == a.process.pid,
                         "cycle-enter-target")
                    return key, data[0], rows[key]["started_unix_ms"]
            return None

        key, worker, stamp = wait_for(deadline, observe)
        need(all(p[1] != worker for p in pending.values()), "cycle-worker-reused")
        pending[key] = (role, worker, stamp)

    def flag(value):
        verb = "enable" if value else "disable"
        reply = a.rpc(f"plugin.{verb}", {"plugin_id": go.PLUGIN})
        entry = bench.result_payload(reply, f"plugin_{verb}d", "plugin")
        path = a.root / "c/herdr/plugins.json"
        owned(a.root, path)
        registry = go.read_json(path)
        need(entry["plugin_id"] == go.PLUGIN and entry["enabled"] is value and len(registry) == 1
             and registry[0]["plugin_id"] == go.PLUGIN and registry[0]["enabled"] is value
             and listed(a) is value, "cycle-flag")
        print(f"OBS cycle {verb}: B list={listed(b)}", flush=True)

    enter("old")
    before = expected()
    new_pane = next(reversed(panes))
    before["panes"][new_pane] = (*before["panes"][new_pane][:3], {})
    need(snapshot() == before, "cycle-premature-write")
    go.invoke_clear_cli(a, binary, snapshot, expected(False))
    enter("new")
    need(snapshot() == expected(False), "cycle-premature-write")
    rows = history()
    need(rows.keys() == logs.keys() | pending.keys()
         and all(admitted_status(rows, k) == "running" for k in pending), "cycle-before-disable")
    flag(False)
    current = expected(False)
    need(snapshot() == current, "cycle-disable-readback")
    restored = False
    for key, (role, worker, _) in list(pending.items()):
        need(snapshot() == current, "cycle-before-release")
        def observe(key=key):
            rows = history()
            need(rows.keys() == logs.keys() | pending.keys(), "cycle-hook-history")
            for other in pending.keys() - {key}:
                need(admitted_status(rows, other) != "succeeded", "cycle-unreleased-success")
            state = admitted_status(rows, key)
            return rows[key] if state != "running" else None

        rows = history()
        need(rows.keys() == logs.keys() | pending.keys(), "cycle-hook-history")
        state = admitted_status(rows, key)
        need(state != "succeeded", "cycle-unreleased-success")
        released = state == "running"
        released_at = time.time_ns() // 1_000_000
        if released:
            publish(folder, role + ".release", worker)
        row = wait_for(deadline, observe)
        if status(row) == "succeeded":
            need(released and released_at <= row["finished_unix_ms"] <= time.time_ns() // 1_000_000,
                 "cycle-release-time")
        logs[key] = row
        del pending[key]
        after = snapshot()
        # A failed worker may not leave partial or unexplained writes.
        need(after == (expected() if status(row) == "succeeded" else current), "cycle-late-readback")
        changed = current != after
        restored |= changed
        current = after
        code = row.get("exit_code")
        print(f"OBS cycle {role}: {status(row)} exit={code}; changed={changed}", flush=True)
        need(code in (None, 0), "cycle-hook-process-failed")
    go.invoke_clear_cli(a, binary, snapshot, expected(False))
    need(history() == logs, "cycle-clear-journal")
    split()
    end = time.monotonic() + 0.6
    while True:
        bench.check_interrupt()
        need(history() == logs and snapshot() == expected(False), "cycle-disabled-event")
        if time.monotonic() >= end:
            break
        time.sleep(0.05)
    flag(True)
    need(snapshot() == expected(False) and history() == logs, "cycle-enable-readback")
    go.invoke_refresh(a, binary, logs, snapshot, expected())
    print("PASS cycle: disabled quiet window and explicit Refresh readback", flush=True)
    need(restored, "cycle-late-restore-not-observed")
    print("PASS cycle: late Go write after Disable; repeat CLI Clear verified", flush=True)


if __name__ == "__main__":
    try:
        if len(sys.argv) != 1:
            raise ValueError("cycle argv")
        gate(Path(__file__).resolve().parent)
    except (OSError, ValueError, TypeError, KeyError):
        raise SystemExit(70) from None
