"""Manual concurrent Herdr 0.9.5 TUI probe. Two user-opened Ghostty tabs, no screen capture."""

import argparse
import json
import os
import re
import select
import signal
import socket
import stat
import struct
import subprocess
import sys
import time
from contextlib import ExitStack
from pathlib import Path
from types import SimpleNamespace
from typing import Any, cast

import check_lifecycle as life
from check_lifecycle import bench, hooks
from preview_badges import attach

KEY = "client_probe_badge"
CONFIG = life.CONFIG + f'''
[ui]
sidebar_start_collapsed = false
[ui.sidebar.spaces]
rows = [["state_icon", "${KEY}", "workspace"]]
[ui.sidebar.agents]
rows = [["state_icon", "${KEY}", "agent"], ["$client_probe_task"]]
'''
LOG_EVENT = re.compile(rb"\bherdr::server::headless: client (connected|detached|disconnected) client_id=([0-9]+)\b(.*)")


def peer_pid(sock):
    info = sock.getsockopt(bench.SOL_LOCAL, bench.LOCAL_PEERPID, 4)
    bench.require(len(info) == 4, "invalid coordinator peer")
    pid, = struct.unpack("@i", info)
    bench.require(pid > 1, "invalid coordinator peer")
    return pid


def broker_path(root):
    bench.require(root.parent == Path("/private/tmp") and re.fullmatch(r"hb-[a-z0-9_]{8}", root.name)
                  and root.resolve(strict=True) == root, "expected the printed private probe path")
    info = root.lstat()
    bench.require(stat.S_ISDIR(info.st_mode) and info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o700,
                  "expected owned private probe directory")
    return root / "join.sock"


def read_grant(channel):
    with channel.makefile("rb") as stream:
        line = stream.readline(2048)
    bench.require(line.endswith(b"\n"), "missing or oversized client admission")
    try:
        grant = json.loads(line)
    except ValueError:
        raise bench.CheckError("invalid client admission JSON") from None
    bench.require(isinstance(grant, dict), "invalid client admission")
    return grant


def join(binary, root, role):
    life.require_ghostty()
    bench.require(binary.is_absolute(), "expected absolute Herdr path")
    try:
        binary = binary.resolve(strict=True)
        info = binary.stat()
        executable = stat.S_ISREG(info.st_mode) and os.access(binary, os.X_OK)
    except OSError:
        raise bench.CheckError("expected executable file") from None
    bench.require(executable, "expected executable file")
    path = broker_path(root)
    info_socket = path.lstat()
    bench.require(stat.S_ISSOCK(info_socket.st_mode) and info_socket.st_uid == os.getuid(), "unexpected coordinator socket")
    with socket.socket(socket.AF_UNIX) as channel:
        channel.settimeout(4)
        channel.connect(str(path))
        driver = peer_pid(channel)
        channel.sendall(role.encode("ascii"))
        grant = read_grant(channel)
        bench.require(grant["driver"] == driver and tuple(grant["binary"]) == bench.identity(info)
                      and grant["role"] == role, "client admission identity mismatch")
        bench.require(re.fullmatch(r"l[a-f0-9]{8}", grant["name"]) and type(grant["pid"]) is int
                      and grant["pid"] > 1 and grant["pid"] != driver, "invalid private session admission")
        session = bench.Session.__new__(bench.Session)
        session.root, session.binary, session.label, session.name = root, binary, "TUI", grant["name"]
        session.env = life.profile_env(root)
        for name in life.PROFILE_DIRS.values():
            life.owned(root, root / name, directory=True)
        life.owned(root, root / "c" / "herdr" / "config.toml")
        directory = root / "c" / "herdr" / "sessions" / session.name
        life.owned(root, directory, directory=True)
        session.paths = [directory / name for name in ("herdr.sock", "herdr-client.sock")]
        session.sockets = [tuple(item) for item in grant["sockets"]]
        session.process = cast(Any, SimpleNamespace(pid=grant["pid"], poll=lambda: None))

        def watch():
            bench.require(not select.select([channel], [], [], 0)[0], "coordinator ended before client detach")
            bench.require(bench.identity(binary.stat()) == tuple(grant["binary"])
                          and session.socket_identities() == session.sockets, "client endpoint or binary replaced")

        session.version = bench.binary_version(binary, session.env, root)
        bench.require(session.version == grant["version"], "client binary version changed")
        watch()
        session.check_ping()
        print(f"Client {role}: observe only; detach with Ctrl+B, then q when requested.", flush=True)
        attach(session, seconds=420, watch=watch)
        channel.sendall(b"D")  # The direct child was reaped and the terminal restored.


def log_events(path, root, identity):
    bench.require(life.owned(root, path) == identity, "server journal replaced")
    with path.open("rb") as handle:
        bench.require(bench.identity(os.fstat(handle.fileno())) == identity, "server journal replaced")
        data = handle.read(262145)
    bench.require(len(data) <= 262144, "server journal exceeded probe limit")
    events = []
    for line in data.split(b"\n")[:-1]:
        match = LOG_EVENT.search(line)
        if match:
            action, number, fields = match.groups()
            bench.require(action != b"connected" or b"surface_active=true" in fields.split(),
                          "server did not admit an active TUI surface")
            events.append((action, int(number)))
    return events


def wait_for(predicate, seconds, failure):
    deadline = time.monotonic() + seconds
    while time.monotonic() < deadline:
        bench.check_interrupt()
        if predicate():
            return
        time.sleep(0.05)
    raise bench.CheckError(failure)


def still_open(*channels):
    bench.require(not select.select(channels, [], [], 0)[0], "a TUI exited before the requested detach")


def admit(listener, stack, session, role, binary_id, previous=()):
    def ready():
        if previous:
            still_open(*previous)
        return bool(select.select([listener], [], [], 0)[0])

    wait_for(ready, 65, "TUI join was not received")
    listener.settimeout(4)
    channel = stack.enter_context(listener.accept()[0])
    channel.settimeout(4)
    bench.require(peer_pid(channel) != os.getpid() and channel.recv(1) == role.encode("ascii"),
                  "unexpected TUI join role")
    bench.require(session.socket_identities() == session.sockets and bench.identity(session.binary.stat()) == binary_id,
                  "server endpoint or binary changed before join")
    with (session.root / f"client-{role}.pending").open("x", encoding="ascii"):
        pass
    grant = {"driver": os.getpid(), "role": role, "binary": binary_id, "name": session.name,
             "pid": session.process.pid, "sockets": session.sockets, "version": session.version}
    channel.sendall(json.dumps(grant).encode("ascii") + b"\n")
    return channel


def attached(events, known):
    bench.require(events[:len(known)] == known and len(events) <= len(known) + 1, "unexpected client journal history")
    if len(events) == len(known):
        return False
    action, ident = events[-1]
    bench.require(action == b"connected" and all(ident != previous for _, previous in known),
                  "distinct simultaneous TUI attach not confirmed")
    return True


def checkpoint(journal, expected, channels, message):
    print(message + " Return here and press Enter after checking; Ctrl+C aborts.", flush=True)

    def ready():
        still_open(*channels)
        bench.require(journal() == expected, "TUI disconnected or reattached during observation")
        return bool(select.select([sys.stdin], [], [], 0)[0])

    wait_for(ready, 65, "visual checkpoint time limit")
    bench.require(sys.stdin.readline() == "\n", "checkpoint expects an empty Enter")
    still_open(*channels)
    bench.require(journal() == expected, "TUI changed at visual checkpoint")


def detach(session, journal, expected, role, channel, remaining=()):
    print(f"Detach {role} only: Ctrl+B, then q.", flush=True)
    ack = False

    def done():
        nonlocal ack
        if remaining:
            still_open(*remaining)
        if not ack and select.select([channel], [], [], 0)[0]:
            bench.require(channel.recv(1) == b"D", "TUI did not confirm clean detach and reap")
            ack = True
        events = journal()
        index = 0 if role == "A" else 1
        tail = events[len(expected):]
        bench.require(events[:len(expected)] == expected and len(tail) <= 1
                      and (not tail or tail[0] in ((b"detached", expected[index][1]), (b"disconnected", expected[index][1]))),
                      "unexpected detach or reconnect in server journal")
        if ack and tail:
            expected.extend(tail)
            return True
        return False

    wait_for(done, 65, "TUI detach not confirmed")
    pending = session.root / f"client-{role}.pending"
    life.owned(session.root, pending)
    pending.unlink()


def readback(session, fixture, labels):
    data = bench.snapshot(session)
    hooks.snapshot_ids(data)
    actual = {(kind, ident): (row.get("tokens", {}).get(KEY), row.get("tokens", {}).get("client_probe_task"))
              for kind, collection, id_key in (("workspace", "workspaces", "workspace_id"), ("pane", "panes", "pane_id"))
              for row in data[collection] for ident in (row[id_key],)}
    expected = {(kind, ident): (shape, label if kind == "pane" else None)
                for (space, pane, label), shape in zip(fixture, labels, strict=True)
                for kind, ident in (("workspace", space), ("pane", pane))}
    bench.require(isinstance(data.get("agents"), list) and len(data["agents"]) == len(fixture) and actual == expected,
                  "stale or unexpected API readback")
    agents = {(row["workspace_id"], row["pane_id"], row.get("agent"), row.get("tokens", {}).get(KEY),
               row.get("tokens", {}).get("client_probe_task")) for row in data["agents"]}
    bench.require(agents == {(w, p, "codex", shape, task) for (w, p, task), shape in zip(fixture, labels, strict=True)},
                  "stale or unexpected agent projection")


def fixture_update(session, member, shape, seed=False):
    space, pane, label = member
    for kind, ident in (("workspace", space), ("pane", pane)):
        tokens = {KEY: shape}
        if seed and kind == "pane":
            tokens["client_probe_task"] = label
        result = session.rpc(hooks.METADATA[kind], {f"{kind}_id": ident, "source": "test:clients", "tokens": tokens})
        bench.require(result["type"] == "ok", "test metadata write not acknowledged")


def experiment(generations, binary, _python, env):
    binary_id = bench.identity(binary.stat())
    session = generations.start(binary, env)
    fixture = []
    for label, shape in (("Target", "■"), ("Control", "●")):
        result = session.rpc("workspace.create", {"cwd": str(session.root), "label": label, "focus": True})
        space = bench.result_payload(result, "workspace_created", "workspace")["workspace_id"]
        pane = bench.result_payload(result, "workspace_created", "root_pane")
        bench.require(pane["workspace_id"] == space, "invalid fixture pane")
        member = (space, pane["pane_id"], label)
        session.rpc("pane.report_agent", {"pane_id": member[1], "source": "test:clients", "agent": "codex", "state": "working"})
        fixture_update(session, member, shape, seed=True)
        fixture.append(member)
    readback(session, fixture, ("■", "●"))
    path = session.paths[0].with_name("herdr-server.log")
    identity = life.owned(session.root, path)

    def journal():
        bench.require(session.socket_identities() == session.sockets, "server changed during client probe")
        return log_events(path, session.root, identity)

    with ExitStack() as stack:
        listener = stack.enter_context(socket.socket(socket.AF_UNIX))
        listener.bind(str(broker_path(session.root)))
        listener.listen(2)
        bench.require(not journal(), "unexpected pre-existing TUI clients")
        print(f"Private join path: {session.root}. Join from Ghostty tab A, then from B when prompted.", flush=True)
        def accept_logged(channels, known):
            still_open(*channels)
            return attached(journal(), known)

        a = admit(listener, stack, session, "A", binary_id)
        wait_for(lambda: accept_logged((a,), []), 10, "first TUI attach not confirmed")
        events = journal()
        bench.require(attached(events, []), "first TUI attach changed")
        print("A admitted; now join B.", flush=True)
        c = admit(listener, stack, session, "B", binary_id, (a,))
        wait_for(lambda: accept_logged((a, c), events), 10, "second TUI attach not confirmed")
        both = journal()
        bench.require(attached(both, events), "second TUI attach changed")
        print("PASS distinct simultaneous TUI accepts in the same server journal; visual verdict is manual", flush=True)
        checkpoint(journal, both, (a, c), "OBS initial: both windows must show ■ on both Target rows and ● on both Control rows.")
        readback(session, fixture, ("■", "●"))
        fixture_update(session, fixture[0], "▲")
        readback(session, fixture, ("▲", "●"))
        checkpoint(journal, both, (a, c), "OBS update: both windows must show ▲ on both Target rows, Control unchanged.")
        detach(session, journal, both, "A", a, (c,))
        readback(session, fixture, ("▲", "●"))
        fixture_update(session, fixture[0], "◆")
        readback(session, fixture, ("◆", "●"))
        checkpoint(journal, both, (c,), "OBS after A detached: B must show ◆ on both Target rows, Control unchanged.")
        detach(session, journal, both, "B", c)
        readback(session, fixture, ("◆", "●"))
        print("PASS API readback and ordered detaches; SKIP automated rendering verdict", flush=True)


def verify_cleanup(session):
    bench.require(not any(os.path.lexists(session.root / f"client-{role}.pending") for role in ("A", "B")),
                  "TUI cleanup unconfirmed; private profile retained")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    parser.add_argument("--join", type=Path, help="private path printed by the coordinator")
    parser.add_argument("--role", choices=("A", "B"))
    args = parser.parse_args()
    if (args.join is None) != (args.role is None):
        parser.error("--join and --role must be used together")
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        if args.join is not None:
            join(args.herdr, args.join, args.role)
        else:
            life.run(args.herdr, scenario=experiment, config_text=CONFIG, verify_cleanup=verify_cleanup)
            print("PASS client probe and cleanup; report actual visual observations separately", flush=True)
    except bench.CheckError as exc:
        reason = str(exc)
        if ": RPC error (" in reason:
            reason = reason.split(": RPC error (", 1)[0] + ": RPC rejected"
        print(f"FAIL {reason}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL client probe I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
