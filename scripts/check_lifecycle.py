"""Manual Herdr 0.9.5 lifecycle probe; synthetic profile and no installation."""

import argparse
import hashlib
import json
import os
import platform
import re
import secrets
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
import time
from pathlib import Path
from types import SimpleNamespace
from typing import Any, cast

import check_hooks as hooks
import check_sessions as bench
from preview_badges import private_path

PLUGIN = hooks.PLUGIN
KEY = "lifecycle_probe"
CONTROL = "lifecycle_control"
NONCE = "WSB_LIFECYCLE_NONCE"
CRASH_EXIT = 23
QUIET = 0.6
CONFIG = bench.CONFIG + "\n[session]\nresume_agents_on_restore = false\n"


def owned(root, path, *, directory=False):
    private_path(root, path)
    info = path.lstat()
    correct_type = stat.S_ISDIR(info.st_mode) if directory else stat.S_ISREG(info.st_mode) and info.st_nlink == 1
    bench.require(info.st_uid == os.getuid() and correct_type, "unexpected private path owner or type")
    return bench.identity(info)


def manifest(python, folder):
    bootstrap = ("import signal,sys; signal.signal(signal.SIGALRM,signal.SIG_DFL); "
                 f"signal.alarm({hooks.HOOK_SECONDS}); signal.pthread_sigmask(signal.SIG_UNBLOCK,{{signal.SIGALRM}}); "
                 "import runpy; sys.path.insert(0,sys.argv[1]); "
                 "runpy.run_path(sys.argv[1]+'/check_lifecycle.py',run_name='hook')")

    def argv(mode):
        return json.dumps([str(python), "-I", "-S", "-B", "-c", bootstrap, str(folder), mode], ensure_ascii=False)

    return (f'id = "{PLUGIN}"\nname = "Lifecycle probe"\nversion = "0.1.0"\n'
            'min_herdr_version = "0.9.5"\nplatforms = ["macos"]\n'
            f'\n[[startup]]\ncommand = {argv("startup")}\n'
            f'\n[[actions]]\nid = "crash"\ntitle = "Synthetic handler exit"\ncommand = {argv("crash")}\n')


def record(session):
    data = bench.snapshot(session)
    hooks.snapshot_ids(data)
    bench.require(not any(p.get("restore_error") for p in data["panes"]), "pane restore error")
    return {
        "workspace": {w["workspace_id"]: (w["label"], w["tab_count"],
                                           w.get("tokens", {}).get(KEY), w.get("tokens", {}).get(CONTROL))
                      for w in data["workspaces"]},
        "pane": {p["pane_id"]: (p["workspace_id"], p["tab_id"],
                                p.get("tokens", {}).get(KEY), p.get("tokens", {}).get(CONTROL))
                 for p in data["panes"]},
    }


def fingerprint(view):
    return hashlib.sha256(json.dumps(view, sort_keys=True).encode()).hexdigest()


def with_marker(view, marker):
    return {kind: {ident: (*row[:2], marker, row[3]) for ident, row in rows.items()} for kind, rows in view.items()}


def write_markers(session, view, marker, *, seed=False):
    for kind, rows in view.items():
        for ident, row in rows.items():
            tokens = {KEY: marker}
            if seed:
                tokens[CONTROL] = "control"
            elif row[2] == marker:
                continue
            result = session.rpc(hooks.METADATA[kind], {f"{kind}_id": ident, "source": PLUGIN, "tokens": tokens})
            bench.require(result["type"] == "ok", "metadata write not acknowledged")


def admitted(folder, *, popup=False):
    root = folder.parent
    owned(root, folder, directory=True)
    nonce = os.environ.get(NONCE, "")
    bench.require(re.fullmatch(r"[a-f0-9]{32}", nonce), "invalid generation token")
    path = folder / "admission.json"
    deadline = time.monotonic() + 10
    while time.monotonic() < deadline:
        if os.path.lexists(path):
            owned(root, path)
            grant = hooks.read_json(path)
            if grant.get("nonce") == nonce:
                name, pid = grant["session"], grant["pid"]
                bench.require(re.fullmatch(r"l[a-f0-9]{8}", name) and type(pid) is int and pid > 1,
                              "invalid server identity in admission")
                group = os.getpid() if popup else pid
                bench.require(os.getpgrp() == os.getsid(0) == group and (not popup or group != pid),
                              "unexpected handler process group")
                session = bench.Session.__new__(bench.Session)
                session.root, session.label, session.version = root, "lifecycle hook", grant["version"]
                session.process = cast(Any, SimpleNamespace(pid=pid, poll=lambda: None))
                directory = root / "c" / "herdr" / "sessions" / name
                owned(root, directory, directory=True)
                session.paths = [directory / item for item in ("herdr.sock", "herdr-client.sock")]
                bench.require(os.environ.get("HERDR_SOCKET_PATH") == str(session.paths[0]), "unexpected hook endpoint")
                session.sockets = [tuple(item) for item in grant["sockets"]]
                bench.require(session.socket_identities() == session.sockets, "hook socket replaced")
                return session, grant
        time.sleep(0.05)
    raise bench.CheckError("startup admission not confirmed")


def hook(folder, mode):
    session, grant = admitted(folder)
    view = record(session)  # First RPC uses the newly verified socket and peer PID.
    if mode == "startup":
        bench.require(os.environ.get("HERDR_PLUGIN_EVENT") == "startup"
                      and grant["startup"] in ("restored", "fresh") and fingerprint(view) == grant["before"],
                      "startup snapshot differs from driver pre-admission read")
        write_markers(session, view, grant["startup"])
        print(f"WSB_STARTUP:{fingerprint(view)}", flush=True)
    elif mode == "crash":
        bench.require(os.environ.get("HERDR_PLUGIN_ACTION_ID") == "crash" and grant["startup"] == "fresh"
                      and all(view.values()) and all(row[2:] == (None, "control")
                                                    for rows in view.values() for row in rows.values()),
                      "unexpected synthetic exit fixture")
        write_markers(session, view, "crash")
        bench.require(record(session) == with_marker(view, "crash"), "exit fixture write not confirmed")
        os._exit(CRASH_EXIT)
    else:
        raise bench.CheckError("unexpected hook mode")


def registry(session, manifest_path, enabled):
    registry_path, lock, config, state = hooks.profile_paths(session.root, session.env)
    for path in (registry_path, lock, manifest_path):
        owned(session.root, path)
    for path in (config, state):
        owned(session.root, path, directory=True)
    entries = hooks.read_json(registry_path)
    bench.require(isinstance(entries, list) and len(entries) == 1, "unexpected private registry")
    entry = entries[0]
    bench.require(entry["plugin_id"] == PLUGIN and entry["enabled"] is enabled and entry["source"]["kind"] == "local"
                  and entry["manifest_path"] == str(manifest_path) and entry["plugin_root"] == str(manifest_path.parent)
                  and not entry.get("warnings"), "unexpected local plugin registry entry")


def register(session, python, *, build_manifest=manifest, extra_script=None):
    root = session.root
    registry_path, lock, config, state = hooks.profile_paths(root, session.env)
    bench.require(not any(os.path.lexists(path) for path in (registry_path, config, state)), "profile already registered")
    if os.path.lexists(lock):
        owned(root, lock)
    folder = root / "lifecycle"
    private_path(root, folder, exists=False)
    folder.mkdir(mode=0o700)
    names = ("check_lifecycle.py", "check_sessions.py", "check_hooks.py", "preview_badges.py")
    for name in names + ((extra_script,) if extra_script else ()):
        shutil.copyfile(Path(__file__).resolve().with_name(name), folder / name)
    path = folder / "herdr-plugin.toml"
    path.write_text(build_manifest(python, folder), encoding="utf-8")
    result = session.rpc("plugin.link", {"path": str(path), "enabled": True})
    plugin = bench.result_payload(result, "plugin_linked", "plugin")
    bench.require(plugin["plugin_id"] == PLUGIN and plugin["enabled"] is True and not plugin.get("warnings"),
                  "local link not confirmed")
    registry(session, path, True)
    return path


def fixture_unmarked(session):
    expected = {}
    for label, split in (("Lifecycle A", True), ("Lifecycle B", False)):
        result = session.rpc("workspace.create", {"label": label, "cwd": str(session.root), "focus": True})
        space = bench.result_payload(result, "workspace_created", "workspace")
        pane = bench.result_payload(result, "workspace_created", "root_pane")
        wid = space["workspace_id"]
        bench.require(wid not in expected and pane["workspace_id"] == wid, "invalid new fixture identity")
        expected[wid] = label
        if split:
            created = session.rpc("pane.split", {"target_pane_id": pane["pane_id"], "direction": "right"})
            extra = bench.result_payload(created, "pane_info", "pane")
            bench.require(extra["workspace_id"] == wid and extra["pane_id"] != pane["pane_id"], "invalid split identity")
    view = record(session)
    bench.require({wid: row[0] for wid, row in view["workspace"].items()} == expected
                  and sorted(shape(view).values()) == [(1, 1), (1, 2)]
                  and all(row[2:] == (None, None) for rows in view.values() for row in rows.values()),
                  "unexpected fixture snapshot")
    return view


def seed_fixture(session, view):
    write_markers(session, view, "seed", seed=True)
    seeded = record(session)
    bench.require(seeded == {kind: {ident: (*row[:2], "seed", "control") for ident, row in rows.items()}
                             for kind, rows in view.items()}, "fixture readback mismatch")
    return seeded


def shape(view):
    return {row[0]: (row[1], sum(p[0] == wid for p in view["pane"].values()))
            for wid, row in view["workspace"].items()}


def observe_restore(original, restored):
    bench.require(len(restored["workspace"]) == len(original["workspace"])
                  and len(restored["pane"]) == len(original["pane"])
                  and shape(restored) == shape(original), "cold restore did not reproduce fixture layout")
    for kind, rows in restored.items():
        bench.require(all(row[2] in (None, "seed") and row[3] in (None, "control") for row in rows.values()),
                      "unexpected pre-startup tokens")
        print(f"OBS cold restore {kind}: count={len(rows)}; same ID set={rows.keys() == original[kind].keys()}; "
              f"old marker={sum(row[2] == 'seed' for row in rows.values())}; "
              f"control={sum(row[3] == 'control' for row in rows.values())}", flush=True)


def log_entries(session):
    return hooks.log_entries(session, 10)


def wait_command(session, before, *, mode, expected_stdout=None, log_id=None):
    deadline = time.monotonic() + 15
    while time.monotonic() < deadline:
        bench.check_interrupt()
        logs = log_entries(session)
        bench.require(before <= logs.keys(), "plugin log history incomplete")
        fresh = {key: entry for key, entry in logs.items() if key not in before}
        bench.require(len(fresh) <= 1, "unexpected extra lifecycle hook")
        for key, entry in fresh.items():
            correct = (entry.get("event") == "startup" and not entry.get("action_id")) if mode == "startup" else (
                key == log_id and entry.get("action_id") == "crash" and not entry.get("event"))
            bench.require(correct, "unexpected lifecycle invocation")
            if entry["status"] == "running":
                continue
            if mode == "startup":
                bench.require(entry["status"] == "succeeded" and entry.get("exit_code") == 0
                              and entry.get("stdout") == expected_stdout and not entry.get("stderr"),
                              "startup failed or did not match pre-write snapshot")
            else:
                bench.require(entry["status"] == "failed" and entry.get("exit_code") == CRASH_EXIT,
                              "synthetic handler did not exit as expected")
            return set(logs)
        time.sleep(0.05)
    raise bench.CheckError("lifecycle command missing or unfinished")


def quiet(session, expected, logs):
    deadline = time.monotonic() + QUIET
    while True:
        bench.check_interrupt()
        bench.require(record(session) == expected and set(log_entries(session)) == logs, "unexpected change during quiet window")
        if time.monotonic() >= deadline:
            return
        time.sleep(0.05)


def enabled(session, path, value):
    verb = "enable" if value else "disable"
    result = session.rpc(f"plugin.{verb}", {"plugin_id": PLUGIN})
    plugin = bench.result_payload(result, f"plugin_{verb}d", "plugin")
    bench.require(plugin["plugin_id"] == PLUGIN and plugin["enabled"] is value, "enable/disable not acknowledged")
    registry(session, path, value)


def check_disable_and_exit(session, path, view, logs):
    enabled(session, path, False)
    disabled = record(session)
    bench.require(disabled.keys() == view.keys() and all(disabled[kind].keys() == rows.keys() for kind, rows in view.items())
                  and all(new[:2] == row[:2] and new[3] == row[3] and new[2] in (None, row[2])
                          for kind, rows in view.items() for ident, row in rows.items()
                          for new in (disabled[kind][ident],)), "disable changed unrelated fixture data")
    quiet(session, disabled, logs)
    for kind, rows in disabled.items():
        print(f"OBS disable without Clear: {kind} remaining={sum(row[2] is not None for row in rows.values())}/{len(rows)}")
    enabled(session, path, True)
    quiet(session, disabled, logs)
    print(f"PASS enable: no startup or metadata change in {QUIET:g} s observation window", flush=True)

    write_markers(session, disabled, "seed")
    bench.require(record(session) == view, "could not prepare explicit Clear")
    write_markers(session, view, None)
    cleared = with_marker(view, None)
    bench.require(record(session) == cleared, "explicit Clear readback mismatch")
    enabled(session, path, False)
    quiet(session, cleared, logs)
    print("PASS Clear before disable: both resource types clear, control retained", flush=True)

    enabled(session, path, True)
    quiet(session, cleared, logs)
    result = session.rpc("plugin.action.invoke", {"plugin_id": PLUGIN, "action_id": "crash"})
    log = bench.result_payload(result, "plugin_action_invoked", "log")
    logs = wait_command(session, logs, mode="crash", log_id=log["log_id"])
    crash_view = with_marker(cleared, "crash")
    quiet(session, crash_view, logs)
    print("PASS synthetic handler exit reported", flush=True)
    print(f"OBS both markers remained without TTL in {QUIET:g} s observation window", flush=True)
    write_markers(session, crash_view, None)
    quiet(session, cleared, logs)
    print("PASS explicit cleanup after handler exit; control retained", flush=True)


class Generations:
    def __init__(self, root):
        self.root = root
        self.version = ""
        self.session = None
        self.stopped = False
        self.stopping = False
        self.directory_id = None
        self.nonce = ""

    def verify_directory(self, session):
        folder = session.paths[0].parent
        for path in (folder.parent.parent, folder.parent):
            owned(self.root, path, directory=True)
        identity = owned(self.root, folder, directory=True)
        bench.require(self.directory_id in (None, identity), "session directory identity changed")
        self.directory_id = identity
        return folder

    def start(self, binary, env):
        self.nonce = secrets.token_hex(16)
        env = {**env, NONCE: self.nonce}
        if self.session is None:
            self.session = bench.Session(binary, self.root, env, "L", self.version)
        else:
            session = self.session
            bench.require(self.stopped and session.process.returncode == 0
                          and not any(os.path.lexists(p) for p in session.paths), "restart without proven clean stop")
            hooks.wait_group(session.process.pid, seconds=0)
            folder = self.verify_directory(session)
            for name in ("session.json", "session-history.json"):
                saved = folder / name
                if os.path.lexists(saved):
                    owned(self.root, saved)
            registry(session, self.root / "lifecycle" / "herdr-plugin.toml", True)
            bench.require(not os.path.lexists(self.root / "lifecycle" / "admission.json"), "stale startup admission")
            session.env = env
            bench.require(bench.binary_version(session.binary, env, self.root) == self.version,
                          "Herdr binary version changed before restart")
            session.launch()
        self.stopped = False
        session = self.session
        session.ready()
        self.verify_directory(session)
        pid = session.process.pid
        bench.require(os.getpgid(pid) == os.getsid(pid) == pid and pid != os.getpgrp(), "server group not isolated")
        return session

    def stop(self):
        session = self.session
        if session is None or self.stopped:
            return
        bench.require(not self.stopping, "cleanup unconfirmed; private profile retained")
        self.stopping = True
        hooks.stop_and_wait_group(session)
        bench.require(session.process.returncode == 0 and not any(os.path.lexists(p) for p in session.paths),
                      "clean generation exit or socket removal not confirmed; profile retained")
        self.verify_directory(session)
        permit = self.root / "lifecycle" / "admission.json"
        if os.path.lexists(permit):
            owned(self.root, permit)
            permit.unlink()
        self.stopped, self.stopping = True, False

    def approve(self, session, mode, view):
        bench.require(session is self.session and not self.stopped and session.sockets == session.socket_identities(),
                      "cannot approve unverified generation")
        folder = self.root / "lifecycle"
        owned(self.root, folder, directory=True)
        path = folder / "admission.json"
        private_path(self.root, path, exists=False)
        bench.require(not os.path.lexists(path), "startup admission already exists")
        staging = folder / "admission.tmp"
        with staging.open("x", encoding="ascii") as handle:
            json.dump({"nonce": self.nonce, "session": session.name, "pid": session.process.pid,
                       "sockets": session.sockets, "version": session.version, "startup": mode,
                       "before": fingerprint(view)}, handle)
        owned(self.root, staging)
        staging.replace(path)


def experiment(generations, binary, python, env):
    session = generations.start(binary, env)
    path = register(session, python)
    original = seed_fixture(session, fixture_unmarked(session))
    bench.require(not log_entries(session), "unexpected handler before first shutdown")
    print("PASS local link: synthetic no-TTL markers and independent control", flush=True)

    generations.stop()
    saved = session.paths[0].parent / "session.json"
    owned(session.root, saved)
    bench.require(saved.stat().st_size > 0, "empty generated session file")
    session = generations.start(binary, env)
    registry(session, path, True)
    restored = record(session)
    observe_restore(original, restored)
    generations.approve(session, "restored", restored)
    logs = wait_command(session, set(), mode="startup", expected_stdout=f"WSB_STARTUP:{fingerprint(restored)}\n")
    quiet(session, with_marker(restored, "restored"), logs)
    print("PASS real startup: pre-write restore verified and new marker independently read back", flush=True)

    generations.stop()
    owned(session.root, saved)
    archive = saved.with_name("prior-session.json")
    private_path(session.root, archive, exists=False)
    bench.require(not os.path.lexists(archive), "private session archive already exists")
    saved.rename(archive)  # No decoding, editing or copying session data.
    history = saved.with_name("session-history.json")
    if os.path.lexists(history):
        owned(session.root, history)
        history.unlink()
    session = generations.start(binary, env)
    registry(session, path, True)
    empty = record(session)
    bench.require(not any(empty.values()), "fresh generation unexpectedly restored objects")
    generations.approve(session, "fresh", empty)
    # The server initializes an empty process-local journal; this startup may already be logged as running.
    logs = wait_command(session, set(), mode="startup", expected_stdout=f"WSB_STARTUP:{fingerprint(empty)}\n")
    quiet(session, empty, logs)
    # Compare newly allocated IDs before writing any token in this generation.
    fresh = fixture_unmarked(session)
    for kind, rows in fresh.items():
        print(f"OBS fresh {kind}: reused IDs={len(rows.keys() & original[kind].keys())}/{len(rows)}", flush=True)
    print("PASS fresh endpoint: no old test or control tokens before seeding", flush=True)
    seeded = seed_fixture(session, fresh)
    check_disable_and_exit(session, path, seeded, logs)
    print("SKIP server crash, live handoff, pin and unbounded retention", flush=True)


PROFILE_DIRS = {"HOME": "h", "XDG_CONFIG_HOME": "c", "XDG_STATE_HOME": "s", "XDG_DATA_HOME": "d",
                "XDG_CACHE_HOME": "k", "XDG_RUNTIME_DIR": "r", "TMPDIR": "t"}


def profile_env(root):
    return {"PATH": "/usr/bin:/bin", "LANG": "C", "TERM": "xterm-256color", "SHELL": "/bin/sh",
            "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_ALLOW_PROTOCOL": "",
            **{key: str(root / name) for key, name in PROFILE_DIRS.items()}}


def require_ghostty():
    bench.require(platform.system() == "Darwin" and platform.machine() == "arm64", "expected macOS Apple Silicon")
    bench.require(os.isatty(0) and os.isatty(1) and os.environ.get("TERM_PROGRAM") == "ghostty"
                  and os.environ.get("HERDR_ENV") != "1" and not any(k.startswith("HERDR_") for k in os.environ),
                  "use a normal Ghostty tab outside Herdr")


def run(binary, *, scenario=experiment, config_text=CONFIG, verify_cleanup=None):
    require_ghostty()
    bench.require(binary.is_absolute(), "expected absolute Herdr path")
    try:
        binary = binary.resolve(strict=True)
        python = Path(sys.executable).resolve(strict=True)
        for executable in (binary, python):
            bench.require(stat.S_ISREG(executable.stat().st_mode) and os.access(executable, os.X_OK), "expected executable file")
        root = Path(tempfile.mkdtemp(prefix="hb-", dir="/tmp")).resolve(strict=True)
        info = root.lstat()
    except OSError:
        raise bench.CheckError("could not establish executable or private profile") from None
    bench.require(info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o700, "profile is not private")
    original = bench.identity(info)
    generations = Generations(root)
    try:
        env = profile_env(root)
        for name in PROFILE_DIRS.values():
            (root / name).mkdir(mode=0o700)
        config = root / "c" / "herdr"
        config.mkdir(mode=0o700)
        (config / "config.toml").write_text(config_text, encoding="ascii")
        generations.version = bench.preflight(binary, env, root)
        scenario(generations, binary, python, env)
    finally:
        primary = sys.exc_info()[1]
        try:
            generations.stop()
            if verify_cleanup is not None and generations.session is not None:
                verify_cleanup(generations.session)
            hooks.cleanup(root, original, None)
        except (bench.CheckError, OSError) as exc:
            prior = (str(primary) if isinstance(primary, bench.CheckError) else type(primary).__name__) if primary else None
            reason = str(exc) if isinstance(exc, bench.CheckError) else "private profile or process check failed"
            raise bench.CheckError(f"{prior + '; ' if prior else ''}cleanup: {reason}") from None
    bench.check_interrupt()


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        run(args.herdr)
    except bench.CheckError as exc:
        print(f"FAIL {exc}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL lifecycle I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS lifecycle experiment; OBS and SKIP are not general guarantees", flush=True)
    return 0


if __name__ == "hook":
    try:
        hook(Path(__file__).parent, sys.argv[2])
    except Exception:  # noqa: BLE001 — no context or paths in the server's command log.
        raise SystemExit(1) from None
elif __name__ == "__main__":
    raise SystemExit(main())
