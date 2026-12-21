"""Synthetic Herdr 0.9.5 API check; no plugin or TUI client."""

import argparse
import contextlib
import json
import os
import platform
import re
import secrets
import shutil
import signal
import socket
import stat
import struct
import subprocess
import tempfile
import time
from pathlib import Path

PROTOCOL = 22
VERSION_NUMBER = r"(?:0|[1-9][0-9]*)"
PRERELEASE_ID = r"(?:0|[1-9][0-9]*|[0-9]*[A-Za-z-][0-9A-Za-z-]*)"
RELEASE = re.compile(rf"{VERSION_NUMBER}\.{VERSION_NUMBER}\.{VERSION_NUMBER}"
                     rf"(?:-{PRERELEASE_ID}(?:\.{PRERELEASE_ID})*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?")
MARKER_KEY = "wsb_01"
# Darwin sys/un.h; not exported by all Python builds.
SOL_LOCAL, LOCAL_PEERPID = 0, 2
CONFIG = """[terminal]
default_shell = "/bin/sh"
shell_mode = "non_login"
new_cwd = "current"
[update]
version_check = false
manifest_check = false
[ui.toast]
delivery = "off"
"""
interrupted = None


class CheckError(Exception):
    pass


class ProtocolMismatch(CheckError):
    def __init__(self, actual):
        super().__init__(f"unsupported Herdr API protocol: expected {PROTOCOL}, got {actual}; update the plugin")


class RpcError(CheckError):
    def __init__(self, method, code, message, hint):
        super().__init__(f"{method}: RPC error ({code}){hint}")
        self.method, self.code = method, code
        match message:
            case "a popup pane is already open":
                self.popup_already_open = True
            case _:
                self.popup_already_open = False


def require(ok, message):
    if not ok:
        raise CheckError(message)


def interrupt(signum, _frame):
    # Defer interruption so a newly spawned child is recorded before cleanup.
    global interrupted
    interrupted = signal.Signals(signum).name


def check_interrupt():
    require(interrupted is None, f"interrupted ({interrupted})")


def identity(info):
    return info.st_dev, info.st_ino


def unique_object(pairs):
    keys = set()
    for key, _ in pairs:
        folded = key.lower()
        if folded in keys:
            raise ValueError("duplicate key")
        keys.add(folded)
    return dict(pairs)


def reject_constant(_):
    raise ValueError("non-JSON constant")


def decode_reply(line, request_id, method):
    try:
        reply = json.loads(line.decode("utf-8"), object_pairs_hook=unique_object, parse_constant=reject_constant)
    except (ValueError, RecursionError):
        raise CheckError(f"{method}: invalid JSON") from None
    require(isinstance(reply, dict) and reply.get("id") == request_id,
            f"{method}: invalid response ID")
    require(("result" in reply) != ("error" in reply), f"{method}: ambiguous or missing response")
    if "error" in reply:
        error = reply["error"]
        require(isinstance(error, dict) and isinstance(error.get("code"), str) and error["code"]
                and isinstance(error.get("message"), str), f"{method}: invalid RPC error")
        code = error["code"] if error["code"] in {
            "ui_busy", "invalid_metadata_token", "metadata_token_limit", "workspace_not_found", "pane_not_found",
        } else "unknown"
        # Server messages may contain paths. Classify the known PTY blocker without echoing them.
        message = error["message"]
        hint = "; server could not allocate a PTY" if "openpty" in message else ""
        raise RpcError(method, code, message, hint)
    require(isinstance(reply.get("result"), dict), f"{method}: missing result")
    return reply["result"]


class Session:
    def __init__(self, binary, root, env, label, version):
        self.label, self.version = label, version
        self.root = root
        self.binary, self.env = binary, env
        self.name = label.lower() + secrets.token_hex(4)
        folder = root / "c" / "herdr" / "sessions" / self.name
        self.paths = [folder / name for name in ("herdr.sock", "herdr-client.sock")]
        require(all(p.resolve() == p and len(os.fsencode(p)) < 104 for p in self.paths),
                f"{label}: invalid or overlong socket path")
        require(not folder.exists(), f"{label}: session directory already exists")
        self.launch()

    def launch(self):
        check_interrupt()
        self.process = subprocess.Popen([str(self.binary), "--session", self.name, "server"],
                                        cwd=self.root, env=self.env, stdin=subprocess.DEVNULL,
                                        stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                        start_new_session=True)
        self.sockets = None

    def socket_identities(self):
        require(self.process.poll() is None, f"{self.label}: server exited")
        result = []
        for path in self.paths:
            require(path.is_relative_to(self.root) and path.resolve(strict=True) == path,
                    f"{self.label}: socket escaped test profile")
            info = path.lstat()
            require(stat.S_ISSOCK(info.st_mode) and info.st_uid == os.getuid(),
                    f"{self.label}: socket type or owner mismatch")
            result.append(identity(info))
        return result

    def connect(self, conn, path):
        conn.settimeout(3)
        conn.connect(str(path))
        peer = conn.getsockopt(SOL_LOCAL, LOCAL_PEERPID, 4)
        require(len(peer) == 4, f"{self.label}: malformed Darwin peer PID")
        pid, = struct.unpack("@i", peer)
        require(pid == self.process.pid, f"{self.label}: socket peer is not our server")

    def ready(self):
        deadline = time.monotonic() + 8
        while time.monotonic() < deadline:
            check_interrupt()
            try:
                self.sockets = self.socket_identities()
                self.check_ping()
                with socket.socket(socket.AF_UNIX) as client:
                    self.connect(client, self.paths[1])
                snapshot(self)
                return
            except (FileNotFoundError, ConnectionRefusedError, TimeoutError):
                self.sockets = None
                time.sleep(0.05)
        raise CheckError(f"{self.label}: startup timeout")

    def check_ping(self):
        pong = self.rpc("ping")
        require(pong.get("type") == "pong" and pong.get("version") == self.version,
                "ping: server version did not match the probe binary, or invalid pong")

    def rpc(self, method, params=None):
        require(self.sockets is not None and self.socket_identities() == self.sockets,
                f"{self.label}: unverified or replaced socket")
        request_id = secrets.token_hex(8)
        request = {"id": request_id, "method": method, "params": params or {}}
        deadline = time.monotonic() + 3
        with socket.socket(socket.AF_UNIX) as conn:
            self.connect(conn, self.paths[0])
            left = deadline - time.monotonic()
            require(left > 0, f"{method}: request timeout")
            conn.settimeout(left)
            conn.sendall(json.dumps(request).encode() + b"\n")
            data = bytearray()
            while len(data) < 1024 * 1024:
                left = deadline - time.monotonic()
                require(left > 0, f"{method}: response timeout")
                conn.settimeout(left)
                chunk = conn.recv(4096)
                if not chunk:
                    break
                data.extend(chunk)
                if b"\n" in chunk:
                    return decode_reply(data.partition(b"\n")[0], request_id, method)
        raise CheckError(f"{method}: incomplete or oversized reply")

    def stop(self):
        child = self.process
        if child.poll() is None:
            try:
                self.rpc("server.stop")
                child.wait(timeout=5)
            except (CheckError, OSError, subprocess.TimeoutExpired):
                # Only the still-live direct child owns this private process group.
                for sig in (signal.SIGTERM, signal.SIGKILL):
                    if child.poll() is not None:
                        break
                    with contextlib.suppress(ProcessLookupError):
                        os.killpg(child.pid, sig)
                    try:
                        child.wait(timeout=2)
                    except subprocess.TimeoutExpired:
                        continue
                raise CheckError(f"{self.label}: graceful cleanup not confirmed") from None
        require(child.returncode == 0 and not any(os.path.lexists(p) for p in self.paths),
                f"{self.label}: clean exit or socket removal not confirmed")


def result_payload(result, kind, key):
    require(result.get("type") == kind and isinstance(result.get(key), dict),
            f"expected {kind} response with {key}")
    return result[key]


def snapshot(session):
    return snapshot_payload(session.rpc("session.snapshot"), session.version)


def snapshot_payload(result, version):
    data = result_payload(result, "session_snapshot", "snapshot")
    protocol = data.get("protocol")
    require(isinstance(data.get("version"), str) and RELEASE.fullmatch(data["version"])
            and type(protocol) is int and 0 < protocol <= (1 << 63) - 1
            and all(isinstance(data.get(key), list) and all(isinstance(row, dict) for row in data[key])
                    for key in ("workspaces", "panes", "tabs")),
            "session.snapshot: invalid version, protocol or snapshot lists")
    require(data["version"] == version, "session.snapshot: server version did not match the probe binary")
    if protocol != PROTOCOL:
        raise ProtocolMismatch(protocol)
    return data


def pair(session, label):
    data = snapshot(session)
    spaces = [w for w in data["workspaces"] if w["label"] == label]
    require(len(spaces) == 1, f"{session.label}: expected one {label} Space")
    workspace = spaces[0]
    panes = [p for p in data["panes"] if p["workspace_id"] == workspace["workspace_id"]]
    require(len(panes) == 1, f"{session.label}: expected one {label} Pane")
    return workspace, panes[0]


def ids(objects):
    return objects[0]["workspace_id"], objects[1]["pane_id"]


def markers(objects):
    return tuple(obj.get("tokens", {}).get(MARKER_KEY) for obj in objects)


def projection(session):
    data = snapshot(session)
    return (sorted((w["workspace_id"], w["label"], w.get("tokens", {})) for w in data["workspaces"]),
            sorted((p["pane_id"], p["workspace_id"], p["tab_id"], p["terminal_id"], p.get("tokens", {}))
                   for p in data["panes"]))


def exercise(a, b):
    def mutate(session, method, **params):
        check_interrupt()
        require(a.process.pid != b.process.pid and
                a.socket_identities() == a.sockets and b.socket_identities() == b.sockets and
                not set(a.sockets) & set(b.sockets), "A/B: socket or PID independence lost")
        result = session.rpc(method, params)
        if stable_b is not None:
            require(projection(b) == stable_b, f"{method}: B changed")
        return result

    def report(session, entity, target, value, ttl=None):
        params = {entity + "_id": target, "source": "test:wsb", "tokens": {MARKER_KEY: value}}
        if ttl is not None:
            params["ttl_ms"] = ttl
        mutate(session, entity + ".report_metadata", **params)

    def write_pair(session, target, values, ttl=None):
        for entity, item, value in zip(("workspace", "pane"), target, values, strict=True):
            report(session, entity, item, value, ttl)

    stable_b = projection(b)
    mutate(a, "workspace.create", label="same", cwd=str(a.root), focus=True)
    stable_b = None
    mutate(b, "workspace.create", label="same", cwd=str(b.root), focus=True)
    aid, bid = ids(pair(a, "same")), ids(pair(b, "same"))
    collision = aid == bid
    print(f"{'PASS' if collision else 'SKIP'} identical Space/Pane IDs: A={aid}, B={bid}")
    write_pair(b, bid, ("B-space", "B-pane"))
    require(markers(pair(b, "same")) == ("B-space", "B-pane"), "B: expected distinct markers")
    stable_b = projection(b)
    for label, values in (("set", ("A-space", "A-pane")),
                          ("update", ("A2-space", "A2-pane")), ("null Clear", (None, None))):
        write_pair(a, aid, values)
        actual = markers(pair(a, "same"))
        require(actual == values, f"{label}: unexpected A markers")
        print(f"PASS {label}: A={actual}; B unchanged")

    ttl_values = ("TTL-space", "TTL-pane")
    write_pair(a, aid, ttl_values, ttl=2500)
    require(markers(pair(a, "same")) == ttl_values, "TTL: markers were not both visible")
    deadline = time.monotonic() + 6
    while markers(pair(a, "same")) != (None, None):
        check_interrupt()
        require(time.monotonic() < deadline, "TTL: expected both markers to expire")
        require(projection(b) == stable_b, "TTL: B changed")
        time.sleep(0.08)
    require(projection(b) == stable_b, "TTL: B changed")
    print("PASS TTL: both A markers observed then expired; B unchanged")

    mutate(a, "workspace.create", label="destination", cwd=str(a.root), focus=True)
    dest, _ = pair(a, "destination")
    wid, tab = dest["workspace_id"], dest["active_tab_id"]
    write_pair(a, aid, ("source", "source"))
    report(a, "workspace", wid, "destination")
    _, old_pane = pair(a, "same")
    response = mutate(a, "pane.move", pane_id=aid[1], focus=True,
                      destination={"type": "tab", "tab_id": tab, "split": "right"})
    move = result_payload(response, "pane_move", "move_result")
    moved = move["pane"]
    new_id = moved["pane_id"]
    require(move["changed"] is True and move["previous_pane_id"] == aid[1] and new_id != aid[1]
            and moved["workspace_id"] == wid and moved["tab_id"] == tab
            and moved["terminal_id"] == old_pane["terminal_id"], "move: identity or destination mismatch")
    report(a, "pane", new_id, "destination")
    state = snapshot(a)
    require(not any(p["pane_id"] == aid[1] for p in state["panes"])
            and any(p["pane_id"] == new_id and p["workspace_id"] == wid
                    and p.get("tokens", {}).get(MARKER_KEY) == "destination" for p in state["panes"]),
            "move: expected only new public ID with destination marker")
    print(f"PASS move: {aid[1]} -> {new_id}; marker set manually, not by a plugin; B unchanged")
    mutate(a, "workspace.close", workspace_id=wid)
    state = snapshot(a)
    require(not any(w["workspace_id"] == wid for w in state["workspaces"])
            and not any(p["workspace_id"] == wid for p in state["panes"]), "close: A objects still present")
    print("PASS close: destination Space and panes absent from A; B unchanged")
    require(collision, "mandatory collision check incomplete: IDs did not match")


def binary_version(binary, env, root):
    version = subprocess.run([str(binary), "--version"], cwd=root, env=env,
                             stdin=subprocess.DEVNULL, capture_output=True, timeout=5, check=False)
    name, _, actual = version.stdout.rstrip(b"\r\n").partition(b" ")
    require(version.returncode == 0 and name == b"herdr" and actual.isascii()
            and RELEASE.fullmatch(actual.decode("ascii")), "invalid Herdr binary version")
    return actual.decode("ascii")


def preflight(binary, env, root):
    version = binary_version(binary, env, root)
    print(f"PASS version: herdr {version}")
    try:
        master, slave = os.openpty()
        try:
            os.close(slave)
        finally:
            os.close(master)
    except OSError as exc:
        raise CheckError(f"openpty failed (errno={exc.errno}); use a normal Ghostty tab outside Herdr") from None
    print("PASS preflight: PTY opened and both descriptors closed")
    return version


def run(binary, *, config_text=CONFIG, labels=("A", "B"), scenario=exercise):
    require(platform.system() == "Darwin" and platform.machine() == "arm64",
            "expected macOS Apple Silicon with native Python 3")
    require(not any(k.startswith("HERDR_") for k in os.environ),
            "run from a normal terminal tab outside Herdr")
    require(binary.is_absolute(), "pass the absolute path to the installed Herdr binary")
    try:
        binary = binary.resolve(strict=True)
        executable = stat.S_ISREG(binary.stat().st_mode) and os.access(binary, os.X_OK)
    except (OSError, RuntimeError):
        executable = False
    require(executable, "Herdr binary is not an executable regular file")
    root = Path(tempfile.mkdtemp(prefix="hb-", dir="/tmp")).resolve()
    original = identity(root.lstat())
    sessions = []
    errors = []
    try:
        env = {"PATH": "/usr/bin:/bin", "LANG": "C", "TERM": "xterm-256color", "SHELL": "/bin/sh",
               "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null"}
        for key, name in (("HOME", "h"), ("XDG_CONFIG_HOME", "c"), ("XDG_STATE_HOME", "s"),
                          ("XDG_DATA_HOME", "d"), ("XDG_CACHE_HOME", "k"), ("XDG_RUNTIME_DIR", "r"),
                          ("TMPDIR", "t")):
            path = root / name
            path.mkdir(mode=0o700)
            env[key] = str(path)
        config = root / "c" / "herdr"
        config.mkdir(mode=0o700)
        (config / "config.toml").write_text(config_text, encoding="ascii")
        version = preflight(binary, env, root)
        for label in labels:
            sessions.append(Session(binary, root, env, label, version))
            sessions[-1].ready()
        if scenario is exercise:
            print("PASS A/B startup: two direct servers, both socket pairs validated")
        scenario(*sessions)
    finally:
        for session in sessions:
            try:
                session.stop()
            except (CheckError, OSError, subprocess.TimeoutExpired) as exc:
                errors.append(str(exc) if isinstance(exc, CheckError) else "server cleanup error")
        if all(s.process.poll() is not None for s in sessions):
            try:
                require(root.resolve(strict=True) == root and identity(root.lstat()) == original,
                        "temporary root changed; refusing removal")
                shutil.rmtree(root)
                require(not os.path.lexists(root), "temporary root still exists")
            except (CheckError, OSError):
                errors.append("temporary cleanup incomplete")
        else:
            errors.append("owned server still alive; temporary profile retained")
        if errors:
            raise CheckError("; ".join(errors))
        print("PASS cleanup: owned processes exited; temporary profile removed")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM):
        signal.signal(sig, interrupt)
    try:
        run(args.herdr)
        check_interrupt()
    except CheckError as exc:
        print(f"FAIL {exc}")
        return 1
    except (OSError, ValueError, KeyError, TypeError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL unexpected I/O or API response ({type(exc).__name__})")
        return 1
    print("PASS required A/B API checks; no plugin or UI checks performed")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
