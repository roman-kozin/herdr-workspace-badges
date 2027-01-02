"""Private Setup/resetup stand, invoked only by check_go_hooks --scenario setup --pty."""

import errno
import hashlib
import json
import os
import selectors
import stat
import subprocess
import sys
import tempfile
import time
from collections.abc import Callable
from contextlib import ExitStack
from pathlib import Path

import check_go_hooks as driver
import check_reset as reset
import check_sessions as bench

PROMPT = b"Type YES to apply; anything else cancels; no config written:\n"
WARN = {
    "setup": b"Setup creates a missing config, adds standard markers only to proven standard layouts, keeps existing custom layouts, and refreshes the original Herdr session after the config step.\n",
    "resetup": b"WARNING: Resetup replaces custom marker styling and placement with the standard palette; non-marker TOML bytes are preserved.\n",
}
LIMIT = 4096
PROMPT_SECONDS, CLI_SECONDS, SCENARIO_SECONDS, TOTAL_SECONDS = 10, 20, 420, 650
SKELETON = b'''# Standard Herdr sidebar defaults (herdrdev/herdr@2ecf19a9 src/main.rs:355,366; src/config/sidebar.rs Default impls).
[ui.sidebar.spaces]
rows = [["state_icon", "workspace"], ["branch", "git_status"]]

[ui.sidebar.agents]
rows = [["state_icon", "machine", "workspace", "tab"], ["agent"]]
'''
SECTIONS = ("ui.sidebar.spaces", "ui.sidebar.agents", "ui.sidebar.agents.rows_by_agent #1")
COLORS = ("4D9FFF", "43D17A", "FF8C32", "AE7AFF", "FFD43B", "FF62C0", "20D9E5", "FF5252")
BLOCK = b"".join(f', {{ token = "$wsb_{i:02d}", fg = "#{color}" }}'.encode() for i, color in enumerate(COLORS, 1))
LAYOUT = ",".join(f"$wsb_{i:02d}@r1:t{i + 1}" for i in range(1, 9))
CUSTOM = b'{ token = "$wsb_03", fg = "#123456" },'
OVERRIDE = b'\n[ui.sidebar.agents.rows_by_agent]\nclaude = [["state_icon", "workspace"], ["agent"]] # preserve\n'


class Skip(driver.StandError):
    """A required live capability was denied or does not match the baseline."""


def preview(path, command, action):
    rows = {
        "INSERT": (0, 1, "none"), "KEEP": (8, 0, LAYOUT), "RESTYLE": (1, 3, "$wsb_03@r1:t1"),
    }
    count, edits, before = rows[action]
    sections = SECTIONS if command == "resetup" else SECTIONS[:2]
    return (f"Target config: {json.dumps(str(path))}\n" + "".join(
        f"{action} {section} markers={count} edits={edits} before={before} after={LAYOUT}\n"
        for section in sections
    )).encode() + (WARN[command] + PROMPT if action != "KEEP" else b"")


def drain(child, tty, end, prompt_end, *, prompt=b"", send=None, before_send=None):
    """Read both pipes; send once only after the entire exact stderr preview."""
    with selectors.DefaultSelector() as streams:
        fds = (child.stdout.fileno(), child.stderr.fileno())
        output = [bytearray(), bytearray()]
        for i, fd in enumerate(fds):
            streams.register(fd, selectors.EVENT_READ, i)
        while streams.get_map():
            bench.check_interrupt()
            left = (prompt_end if send is not None else end) - time.monotonic()
            driver.require(left > 0, "prompt-timeout" if send is not None else "cli-timeout")
            for key, _ in streams.select(min(left, 0.1)):
                i = key.data
                chunk = os.read(key.fd, LIMIT)
                if not chunk:
                    driver.require(send is None or i != 1, "prompt-eof")
                    streams.unregister(key.fd)
                    continue
                output[i].extend(chunk)
                driver.require(len(output[i]) <= LIMIT, "output-limit")
                if tty:
                    driver.require(i != 0, "unexpected-stdout")
                if send is not None:
                    driver.require(prompt.startswith(output[1]), "prompt-mismatch")
            if send is not None and output[1] == prompt and not streams.select(0):
                bench.check_interrupt()
                if before_send is not None:
                    before_send()
                bench.check_interrupt()
                driver.require(not streams.select(0), "prompt-trailing-output")
                driver.require(child.poll() is None, "prompt-eof")
                driver.require(time.monotonic() < prompt_end, "prompt-timeout")
                send()
                send = None
        driver.require(send is None, "prompt-eof")
        code = child.wait(timeout=max(0, end - time.monotonic()))
        bench.check_interrupt()
        return code, bytes(output[0]), bytes(output[1])


def reap(child, state):
    try:
        if child.poll() is None:
            child.kill()
            child.wait(timeout=3)
        driver.wait_group(child.pid, seconds=3)
    except (OSError, bench.CheckError, subprocess.SubprocessError):
        state["retain"] = True
        raise driver.StandError("child-cleanup-unconfirmed") from None
    finally:
        child.stdout.close()
        child.stderr.close()


def invoke(argv, cwd, env, deadline, state, *, tty=False, label, prompt=b"", reply=b"", before_send=None):
    started = time.monotonic()
    end = min(deadline, started + (CLI_SECONDS if tty else 120))
    bench.check_interrupt()
    driver.require(started < end, "scenario-timeout")
    with ExitStack() as stack:
        stdin = subprocess.DEVNULL
        send: Callable[[], None] | None = None
        if tty:
            try:
                master, stdin = os.openpty()
            except OSError as exc:
                if exc.errno in (errno.EACCES, errno.EPERM, errno.ENXIO):
                    raise Skip("private-pty-unavailable") from None
                raise
            stack.callback(os.close, master)
            stack.callback(os.close, stdin)
            driver.require(os.isatty(stdin), "private-pty-slave")
            os.set_blocking(master, False)
            if prompt:
                def confirm():
                    driver.require(os.write(master, reply) == len(reply), "short-pty-write")

                send = confirm
        child = subprocess.Popen(argv, cwd=cwd, env=env, stdin=stdin, stdout=subprocess.PIPE,
                                 stderr=subprocess.PIPE, start_new_session=True)
        stack.callback(reap, child, state)
        result = drain(child, tty, end, min(end, started + PROMPT_SECONDS), prompt=prompt, send=send,
                       before_send=before_send)
        code, stdout, stderr = result
        print(f"OBS {label}: exit={code} stdout={stream(stdout)} stderr={stream(stderr)}", flush=True)
        return result


def stream(data):
    return f"redacted({len(data)} bytes)" if data else "empty"


def file_state(root, path):
    if not os.path.lexists(path):
        return None
    ident = driver.owned(root, path)
    info = path.lstat()
    driver.require(info.st_size <= 65536, "fixture-file-limit")
    data = path.read_bytes()
    after = path.lstat()
    driver.require(bench.identity(info) == bench.identity(after) == ident
                   and stamp(info) == stamp(after) and len(data) == info.st_size, "fixture-file-changed")
    return data, stat.S_IMODE(info.st_mode), ident, stamp(info)


def stamp(info):
    return info.st_mtime_ns, info.st_ctime_ns, info.st_size, info.st_mode, info.st_uid, info.st_gid, info.st_nlink


def contents(root, folder, allowed):
    driver.owned(root, folder, directory=True)
    paths = sorted(folder.iterdir())
    driver.require(all(path.name in allowed for path in paths), "unexpected-fixture-entry")
    return {path.name: file_state(root, path) for path in paths}


def native(herdr, root, deadline, state):
    cwd, folder = root / "native-cwd", root / "native-input"
    cwd.mkdir(mode=0o700)
    folder.mkdir(mode=0o700)
    path = folder / "config.toml"
    for tag, data, expected in (("valid", SKELETON, 0), ("invalid", b"[broken\n", 1), ("missing", None, 0)):
        if data is None:
            path.unlink()
        else:
            path.write_bytes(data)
        before = contents(root, folder, {path.name})
        stamps = tuple(stamp(p.lstat()) for p in (cwd, folder))
        code, out, err = invoke([str(herdr), "config", "check"], cwd, {"HERDR_CONFIG_PATH": str(path)},
                                min(deadline, time.monotonic() + 5), state, label=f"native-{tag}")
        driver.require(code == expected and not err and (out == b"config: ok\n" if expected == 0 else bool(out)),
                       "native-config-contract")
        driver.require(contents(root, folder, {path.name}) == before and not contents(root, cwd, set())
                       and stamps == tuple(stamp(p.lstat()) for p in (cwd, folder)), "native-file-effects")
        print(f"PASS native-{tag} contract and file readback", flush=True)


def exercise(a, b, binary, env, deadline, state):
    root = a.root
    boot = root / "c/herdr/config.toml"
    boot_before = file_state(root, boot)
    registry = boot.with_name("plugins.json")
    folder = root / "target"
    folder.mkdir(mode=0o700)
    path = folder / "config.toml"
    lock = "wsb-setup.lock"
    endpoints = [(s.process.pid, tuple(s.paths), tuple(s.sockets),
                  driver.owned(root, s.paths[0].parent, directory=True)) for s in (a, b)]
    driver.require(len({pid for pid, *_ in endpoints}) == 2
                   and len({p for _, paths, *_ in endpoints for p in paths}) == 4
                   and len({i for _, _, sockets, _ in endpoints for i in sockets}) == 4, "endpoint-overlap")

    def read():
        bench.check_interrupt()
        driver.require(time.monotonic() < deadline, "scenario-timeout")
        driver.require(file_state(root, boot) == boot_before and not os.path.lexists(registry), "boot-or-registry")
        views = []
        for s, (pid, paths, sockets, parent) in zip((a, b), endpoints, strict=True):
            driver.require((s.process.pid, tuple(s.paths), tuple(s.socket_identities()),
                            driver.owned(root, s.paths[0].parent, directory=True)) == (pid, paths, sockets, parent),
                           "endpoint-changed")
            reply = s.rpc("plugin.list")
            driver.require(reply.get("type") == "plugin_list" and reply.get("plugins") == [], "registry-not-empty")
            views.append(driver.refresh_view(bench.snapshot(s)))
        return tuple(views)

    read()
    spaces, panes, pinned = reset.fixture(a, 1)
    bs, bp, bpin = reset.fixture(b, 1)
    # A blank root in B makes an accidental Refresh of B observable.
    wid, pid = driver.create(b, bs, bp, None)
    driver.control(b, bs, bp, wid, pid)
    before_b = reset.expected(bs, bp, bpin)

    def blank_a():
        wid, pid = driver.create(a, spaces, panes, None)
        driver.control(a, spaces, panes, wid, pid)
        return wid, reset.expected(spaces, panes, pinned)

    def check_phase(label, command, action, before_a, after_a, *, reply=b"", want=None, mode=0o600, drift=False, allocated=None):
        cli_env = dict(env, HERDR_CONFIG_PATH=str(path))
        if command == "setup":
            cli_env["HERDR_SOCKET_PATH"] = str(a.paths[0])
        initial = contents(root, folder, {path.name, lock})
        driver.require(read() == (before_a, before_b), "metadata-before")
        text = preview(path, command, action)
        drift_state = None

        def before_send():
            nonlocal drift_state
            # No RPC here: remain within the prompt budget and check only the target.
            driver.require(contents(root, folder, {path.name, lock}) == initial, "file-changed-before-reply")
            if drift:
                with path.open("ab") as file:
                    file.write(b"# external drift\n")
                drift_state = file_state(root, path)

        code, out, err = invoke([str(binary), command], root, cli_env, deadline, state, tty=True, label=label,
                                prompt=text if reply else b"", reply=reply, before_send=before_send)
        if reply == b"NO\n":
            result = b"badges: confirmation cancelled; no config written\n"
        elif drift:
            result = b"badges: config changed after preview; run setup again\n"
        else:
            result = f"{command}: {'no changes needed' if action == 'KEEP' else 'config updated'}.\n".encode()
            if command == "setup":
                result += b"setup: session refreshed. Allocation: random (manual CLI).\n"
        cli_ok = (code, out, err) == (int(reply == b"NO\n" or drift), b"", text + result)
        final = contents(root, folder, {path.name, lock})
        target = final.get(path.name)
        lock_state = final.get(lock)
        if lock in final:
            driver.require(lock_state is not None and lock_state[:2] == (b"", 0o600)
                           and (lock not in initial or lock_state == initial[lock]), "config-lock")
        if reply == b"NO\n" or action == "KEEP":
            driver.require(final == initial, "config-not-unchanged")
        elif drift:
            driver.require(target is not None and target == drift_state and target[:2] == (want, mode),
                           "drift-not-preserved")
        else:
            if target is None or target[:2] != (want, mode):
                raise driver.StandError("config-bytes-or-mode")
            old = initial.get(path.name)
            driver.require(old is None or target[2] != old[2], "update-not-replaced")
        print(f"PASS {label}: TOML readback", flush=True)
        observed, other = read()
        if allocated is not None:
            used = [slot for slot, _ in spaces.values() if slot is not None]
            def rank(slot):
                return (sum((old - 1) % 8 == (slot - 1) % 8 for old in used),
                        sum((old - 1) // 8 == (slot - 1) // 8 for old in used))

            free = [slot for slot in range(1, 33) if slot not in used]
            best = min(map(rank, free))
            selected = next((slot for slot in free if rank(slot) == best and observed == reset.expected(
                {**spaces, allocated: (slot, spaces[allocated][1])}, panes, pinned)), None)
            driver.require(selected is not None, "metadata-allocation")
            spaces[allocated] = (selected, spaces[allocated][1])
            after_a = reset.expected(spaces, panes, pinned)
        driver.require((observed, other) == (after_a, before_b), "metadata-after")
        print(f"PASS {label}: A/B metadata and empty registry readback", flush=True)
        driver.require(cli_ok, "cli-contract")

    new, before = blank_a()
    check_phase("setup-cancel", "setup", "INSERT", before, before, reply=b"NO\n")
    check_phase("setup-create", "setup", "INSERT", before, before, reply=b"YES\n", allocated=new,
                want=SKELETON.replace(b'"state_icon"', b'"state_icon"' + BLOCK))
    after = reset.expected(spaces, panes, pinned)
    update = SKELETON + b"# preserved update comment\n"
    path.write_bytes(update)
    path.chmod(0o640)
    check_phase("setup-drift", "setup", "INSERT", after, after, reply=b"YES\n", drift=True,
                want=update + b"# external drift\n", mode=0o640)
    path.write_bytes(update)
    check_phase("setup-update", "setup", "INSERT", after, after, reply=b"YES\n", mode=0o640,
                want=update.replace(b'"state_icon"', b'"state_icon"' + BLOCK))
    new, before = blank_a()
    check_phase("setup-noop-refresh", "setup", "KEEP", before, before, allocated=new)
    after = reset.expected(spaces, panes, pinned)
    custom = (SKELETON + OVERRIDE).replace(b'"state_icon"', CUSTOM + b'"state_icon"')
    path.write_bytes(custom)
    check_phase("resetup", "resetup", "RESTYLE", after, after, reply=b"YES\n", mode=0o640,
                want=(SKELETON + OVERRIDE).replace(b'"state_icon"', b'"state_icon"' + BLOCK))
    check_phase("resetup-noop", "resetup", "KEEP", after, after)


def digest(path):
    sha = hashlib.sha256()
    with path.open("rb") as file:
        for chunk in iter(lambda: file.read(65536), b""):
            sha.update(chunk)
    return sha.hexdigest()


def cleanup(root, initial, sessions, state):
    driver.require(root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial, "cleanup-root")
    driver.stop_pair(*sessions)
    driver.require(not state.get("retain"), "cleanup-unconfirmed")
    driver.cleanup(root, initial, None)


def run(herdr, compiler, *, pty):
    total = time.monotonic() + TOTAL_SECONDS
    root = initial = None
    sessions, state, hashes = [], {}, {}
    stage, result = "preflight", 1
    errors = (bench.CheckError, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError)
    try:
        driver.require(pty, "setup-requires-pty")
        host = os.uname()
        if (host.sysname, host.machine) != ("Darwin", "arm64"):
            raise Skip("darwin-arm64-required")
        herdr, compiler, python = map(driver.executable, (herdr, compiler, Path(sys.executable)))
        if herdr.name != "herdr" or ":" in str(herdr.parent):
            raise Skip("native-executable-must-resolve-as-herdr")
        # Do not copy Herdr into the sticky tmp tree or bypass production trust.
        for path in (herdr, *herdr.parents):
            info = path.lstat()
            if info.st_uid not in (0, os.geteuid()) or info.st_mode & 0o022:
                raise Skip("native-executable-trust-denied")
        for label, path in (("herdr", herdr), ("go", compiler), ("python", python)):
            hashes[label] = (path, digest(path))
        root = Path(tempfile.mkdtemp(prefix="ws-", dir="/private/tmp"))
        initial = bench.identity(root.lstat())
        driver.require(root.resolve(strict=True) == root and root.lstat().st_uid == os.getuid()
                       and stat.S_IMODE(root.lstat().st_mode) == 0o700, "private-root")
        env = dict(driver.profile_env(root), LC_ALL="C")
        for key in ("HOME", "XDG_CONFIG_HOME", "XDG_STATE_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME",
                    "XDG_RUNTIME_DIR", "TMPDIR"):
            path = Path(env[key])
            driver.owned(root, path, directory=True)
            driver.require(stat.S_IMODE(path.lstat().st_mode) == 0o700, "private-profile-mode")
        code, out, err = invoke([str(herdr), "--version"], root, env, min(total, time.monotonic() + 5),
                                state, label="version")
        if (code, out, err) != (0, b"herdr 0.9.5\n", b""):
            raise Skip("herdr-0.9.5-required")
        stage = "build"
        go_env = dict(env, GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off",
                      GOVCS="*:off", GOFLAGS="-mod=vendor -buildvcs=false", CGO_ENABLED="0",
                      GOCACHE=str(root / "gc"), GOPATH=str(root / "gp"), GOMODCACHE=str(root / "gm"))
        telemetry = Path(env["HOME"]) / "Library/Application Support/go/telemetry"
        telemetry.mkdir(parents=True, mode=0o700)
        (telemetry / "mode").write_bytes(b"off")
        driver.require(invoke([str(compiler), "env", "GOTELEMETRY"], root, go_env,
                              min(total, time.monotonic() + 5), state, label="telemetry") == (0, b"off\n", b""),
                       "telemetry-not-off")
        binary = root / "badges"
        project = Path(__file__).resolve().parents[1]
        code, _, _ = invoke([str(compiler), "build", "-o", str(binary), "./cmd/herdr-workspace-badges"],
                            project, go_env, total, state, label="vendor-build")
        driver.require(code == 0 and driver.executable(binary) == binary, "vendor-build")
        hashes["badges"] = (binary, digest(binary))
        for label, (_, checksum) in hashes.items():
            print(f"OBS SHA256 before {label}: {checksum}", flush=True)
        deadline = min(total - 30, time.monotonic() + SCENARIO_SECONDS)
        stage = "native"
        native(herdr, root, deadline, state)
        stage = "servers"
        config = root / "c/herdr"
        config.mkdir(mode=0o700)
        (config / "config.toml").write_text(bench.CONFIG + "\n[session]\nresume_agents_on_restore = false\n", encoding="ascii")
        for label in ("A", "B"):
            s = bench.Session(herdr, root, env, label, "0.9.5")
            sessions.append(s)
            s.ready()
            driver.require(os.getpgid(s.process.pid) == os.getsid(s.process.pid) == s.process.pid != os.getpgrp(),
                           "server-process-group")
        print("PASS verified A/B peers: Darwin Herdr 0.9.5 protocol 22", flush=True)
        stage = "setup/resetup"
        a, b = sessions
        exercise(a, b, binary, dict(env, PATH=f"{herdr.parent}:/usr/bin:/bin"), deadline, state)
        driver.require(time.monotonic() < deadline, "scenario-timeout")
        result = 0
    except (Skip, bench.ProtocolMismatch) as exc:
        print(f"SKIP {stage}:{driver.reason(exc)}", flush=True)
        result = 2
    except bench.RpcError as exc:
        result = 2 if str(exc).endswith("; server could not allocate a PTY") else 1
        print(f"{'SKIP' if result == 2 else 'FAIL'} {stage}:rpc-refused", flush=True)
    except PermissionError:
        print(f"SKIP {stage}:permission-denied", flush=True)
        result = 2
    except errors as exc:
        print(f"FAIL {stage}:{driver.reason(exc)}", flush=True)
    finally:
        try:
            for label, (path, checksum) in hashes.items():
                actual = digest(path)
                print(f"OBS SHA256 after {label}: {actual}", flush=True)
                driver.require(actual == checksum, "artifact-changed")
        except errors as exc:
            print(f"FAIL artifacts:{driver.reason(exc)}", flush=True)
            result = 1
        if root is not None:
            try:
                cleanup(root, initial, sessions, state)
                print("PASS cleanup", flush=True)
            except errors as exc:
                print(f"FAIL cleanup:{driver.reason(exc)}; private profile retained if present", flush=True)
                result = 1
        if bench.interrupted is not None or time.monotonic() >= total:
            print("FAIL interrupted or total deadline", flush=True)
            result = 1
    return result
