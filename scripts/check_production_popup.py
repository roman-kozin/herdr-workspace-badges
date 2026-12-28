"""Future live 5.5 stand: two private servers, two private clients, no visual verdict."""

import argparse
import copy
import fcntl
import hashlib
import json
import os
import re
import select
import shutil
import signal
import socket
import stat
import struct
import subprocess
import sys
import tempfile
import termios
import threading
import time
import tomllib  # pyright: ignore[reportMissingImports] — stand requires Python 3.11+
from contextlib import ExitStack, closing, suppress
from pathlib import Path
from types import SimpleNamespace

import check_go_hooks as go
import check_sessions as bench
import popup_exit
from check_clients import log_events
from check_hooks import wait_group
from check_worktrees import linked, primary
from preview_badges import git_fixture

PROJECT = Path(__file__).resolve().parents[1]
MANIFEST = PROJECT / 'testdata/popup/herdr-plugin.toml'
PLUGIN = 'herdr-workspace-badges'
ACTION = 'change-badge'
BUSY_DIAGNOSTIC = 'badges: Change Badge popup is already open'
KEY = b'\x02\x1b[24~'
UP, DOWN, HOME, END, ENTER, ESC = b'\x1b[A', b'\x1b[B', b'\x1b[H', b'\x1b[F', b'\r', b'\x1b'
MENU = b'Arrows / PgUp / PgDn / Home / End / Enter / Esc'
SWAP = b'Swap with another automatic assignment?'
RESET = b'Type RESET, then Enter. Esc cancels.'
CONFIG = bench.CONFIG + f'''
[session]
resume_agents_on_restore = false
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "{PLUGIN}.{ACTION}"
'''


def physical(path):
    info = path.lstat()
    go.require(path.is_absolute() and path.resolve(strict=True) == path and stat.S_ISREG(info.st_mode), 'nonphysical input')
    with path.open('rb') as stream:
        go.require(bench.identity(os.fstat(stream.fileno())) == bench.identity(info), 'input replaced')
        digest = hashlib.sha256()
        for chunk in iter(lambda: stream.read(1024 * 1024), b''):
            digest.update(chunk)
    after = path.lstat()
    go.require((bench.identity(after), after.st_mtime_ns, after.st_size) ==
               (bench.identity(info), info.st_mtime_ns, info.st_size), 'input changed during hash')
    return digest.digest()


def fixture_text(source, binary):
    original = tomllib.loads(source)
    go.require(set(original) == {'id', 'name', 'version', 'min_herdr_version', 'platforms', 'actions', 'panes'}
               and original['id'] == PLUGIN and original['min_herdr_version'] == '0.9.5', 'unexpected fixture schema')
    action_row, = original['actions']
    pane_row, = original['panes']
    placeholder = '/isolated-fixture/herdr-workspace-badges'
    go.require(action_row['id'] == ACTION and action_row['command'] == [placeholder, ACTION]
               and pane_row['id'] == 'badge-picker' and pane_row['command'] == [placeholder, 'badge-picker']
               and pane_row['placement'] == 'popup' and source.count(json.dumps(placeholder)) == 2,
               'fixture must contain exactly two fixed production argv arrays')
    return source.replace(json.dumps(placeholder), json.dumps(str(binary)))


def command(argv, env, cwd, seconds):
    bench.check_interrupt()
    return subprocess.run(argv, env=env, cwd=cwd, stdin=subprocess.DEVNULL, capture_output=True,
                          timeout=seconds, check=True).stdout


def repository(git, env, revision):
    def run(*args):
        return command([git, *args], env, PROJECT, 10)

    go.require(run('rev-parse', '--show-toplevel').rstrip(b'\n') == os.fsencode(PROJECT)
               and run('rev-parse', 'HEAD').strip() == revision.encode('ascii')
               and not run('status', '--porcelain', '-z', '-uall'), 'checkout not clean at approved HEAD')
    paths = set(run('ls-files', '-z', '--cached', '--others', '--exclude-standard').split(b'\0')) - {b''}
    digest = hashlib.sha256()
    for raw in sorted(paths):
        digest.update(raw + b'\0' + physical(PROJECT / os.fsdecode(raw)))
    return digest.hexdigest()


def bounded(predicate, seconds, failure):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        bench.check_interrupt()
        result = predicate()
        if result:
            return result
        time.sleep(0.03)
    raise go.StandError(failure)


def stop_child(child):
    if child.poll() is None:
        child.terminate()
        try:
            child.wait(timeout=2)
        except subprocess.TimeoutExpired:
            child.kill()
            child.wait(timeout=3)
    child.wait(timeout=0)
    wait_group(child.pid, seconds=3)


class Client:
    def __init__(self, session, stack):
        go.require(session.socket_identities() == session.sockets, 'client endpoint drift')
        with socket.socket(socket.AF_UNIX) as probe:
            session.connect(probe, session.paths[1])
        master, slave = os.openpty()
        self.fd = master
        stack.callback(os.close, master)
        try:
            os.set_blocking(master, False)
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', 38, 132, 0, 0))
            # This CLI never starts threads; only its new client gets a controlling terminal.
            go.require(threading.active_count() == 1, 'client launch requires single-threaded stand')
            self.process = subprocess.Popen([session.binary, '--session', session.name, 'client'],
                                            cwd=session.root, env=session.env, stdin=slave, stdout=slave,
                                            stderr=slave, start_new_session=True,
                                            preexec_fn=lambda: fcntl.ioctl(0, termios.TIOCSCTTY, 0))  # noqa: PLW1509
            stack.callback(stop_child, self.process)
        finally:
            os.close(slave)
        self.screen = b''

    def drain(self):
        go.require(self.process.poll() is None, 'attach-only client exited')
        for _ in range(16):
            try:
                chunk = os.read(self.fd, 8192)
            except BlockingIOError:
                break
            go.require(chunk, 'client terminal EOF')
            self.screen = (self.screen + chunk)[-65536:]
        # Only fixed production prompt literals are sampled, never printed or retained on disk.
        return re.sub(rb'\x1b\[[0-9;]*m', b'', self.screen)

    def send(self, keys):
        bench.check_interrupt()
        go.require(self.process.poll() is None and os.write(self.fd, keys) == len(keys), 'client input incomplete')


def project(session):
    data = bench.snapshot(session)
    view = {}
    for kind, field, keys in (
        ('workspaces', 'workspace_id', ('pane_count', 'worktree', 'tokens')),
        ('tabs', 'tab_id', ('workspace_id',)),
        ('panes', 'pane_id', ('workspace_id', 'tab_id', 'terminal_id', 'tokens')),
    ):
        view[kind] = {r[field]: {k: r.get(k) for k in keys} for r in data[kind]}
        go.require(len(view[kind]) == len(data[kind]), 'duplicate snapshot ID')
    view['focus'] = tuple(data.get(f'focused_{kind}_id') for kind in ('workspace', 'tab', 'pane'))
    return view


def assignments(view, slots, owner):
    """Independent expected metadata delta, preserving every non-badge key."""
    result = copy.deepcopy(view)
    for kind in ('workspaces', 'panes'):
        for ident, row in result[kind].items():
            wid = ident if kind == 'workspaces' else row['workspace_id']
            tokens = {k: v for k, v in (row['tokens'] or {}).items() if not k.startswith('wsb_')}
            root = owner.get(wid, wid)
            if root in slots:
                slot, mode = slots[root]
                if kind == 'panes' or wid == root:
                    tokens[f'wsb_{(slot - 1) % 8 + 1:02}'] = ('■', '▲', '◆', '▮')[(slot - 1) // 8]
                if kind == 'workspaces' and wid == root:
                    tokens['wsb_state'] = f'{slot}:{mode}'
            row['tokens'] = tokens
    return result


def report(session, view):
    for kind, key in (('workspaces', 'workspace'), ('panes', 'pane')):
        for ident, row in view[kind].items():
            tokens = {**row['tokens'], 'popup_control': 'keep'}
            go.require(session.rpc(key + '.report_metadata', {key + '_id': ident, 'source': PLUGIN,
                       'tokens': tokens})['type'] == 'ok', 'fixture seed refused')


def focus(session, wid):
    session.rpc('workspace.focus', {'workspace_id': wid})
    go.require(project(session)['focus'][0] == wid, 'workspace focus not verified')


def action(session, binary, client=None, *, busy=False):
    def entries():
        reply = session.rpc('plugin.log.list', {'plugin_id': PLUGIN, 'limit': 50})
        rows = reply['logs']
        logs = {row['log_id']: row for row in rows}
        go.require(reply['type'] == 'plugin_log_list' and len(logs) == len(rows) < 50, 'Action journal invalid')
        return logs

    before = entries()
    log_id = None
    if client is None:
        reply = session.rpc('plugin.action.invoke', {'plugin_id': PLUGIN, 'action_id': ACTION})
        log_id = bench.result_payload(reply, 'plugin_action_invoked', 'log')['log_id']
    else:
        client.send(KEY)

    def done():
        logs = entries()
        fresh = logs.keys() - before.keys()
        go.require(before.keys() <= logs.keys() and len(fresh) <= 1, 'Action journal drift')
        if not fresh:
            return False
        key, = fresh
        row = logs[key]
        go.require((log_id is None or log_id == key) and row['action_id'] == ACTION
                   and row['command'] == [str(binary), ACTION], 'unexpected Action journal entry')
        if row['status'] == 'running':
            return False
        go.require((row['status'], row['exit_code']) == (('failed', 1) if busy else ('succeeded', 0)),
                   'unexpected Action outcome')
        if busy and row['stderr'].strip() != BUSY_DIAGNOSTIC:
            raise go.StandError('busy rejection not confirmed')
        return True

    bounded(done, 8, 'Action not settled')


def wait_prompt(clients, client, prompt):
    def visible():
        screens = [c.drain() for c in clients]
        return prompt in screens[clients.index(client)]

    bounded(visible, 5, 'expected picker prompt not observed')


def trial(session, binary, clients, lib, name, owner, slots, *, opener=None, writer=0, keys=(),
          prompt=None, change=None, busy=False, disturb=None):
    original = project(session)
    for c in clients:
        c.drain()
        c.screen = b''
    with closing(select.kqueue()) as queue:
        try:
            action(session, binary, None if opener is None else clients[opener])
            pid = popup_exit.arm(lambda: lib.identities(session.process, binary), queue)
        except popup_exit.Unarmed:
            # No key is sent to an unverified picker. An unarmed exit is not cleanup evidence.
            print(f'SKIP {name}: picker witness could not be armed', flush=True)
            session.retain_profile = True
            raise go.StandError('picker cleanup unconfirmed') from None
        except BaseException:
            session.retain_profile = True
            raise
        try:
            c = clients[writer]
            wait_prompt(clients, c, MENU)
            go.require(not popup_exit.exited(queue, pid, 0), 'picker exited before input')
            if busy:
                action(session, binary, busy=True)
                go.require(not popup_exit.exited(queue, pid, 0), 'busy Action displaced the first picker')
            if disturb:
                original = disturb(original)
                if popup_exit.exited(queue, pid, 0):
                    go.require(project(session) == original, 'metadata changed after target perturbation')
                    print(f'SKIP {name}: Herdr closed picker before confirmation', flush=True)
                    return
                c.drain()
                c.screen = b''
                try:
                    wait_prompt(clients, c, MENU)
                except go.StandError:
                    if not popup_exit.exited(queue, pid, 0):
                        session.rpc('popup.close')
                        go.require(popup_exit.exited(queue, pid, 8), 'missing picker NOTE_EXIT after close')
                    go.require(project(session) == original, 'metadata changed after target perturbation')
                    print(f'SKIP {name}: no fresh picker frame on input client after drift', flush=True)
                    return
            for index, (sender, data) in enumerate(keys):
                go.require(not popup_exit.exited(queue, pid, 0), 'picker exited before scheduled input')
                clients[sender].send(data)
                if index == 0 and prompt:
                    wait_prompt(clients, clients[sender], prompt)
                    go.require(not popup_exit.exited(queue, pid, 0), 'picker exited at confirmation prompt')
            go.require(popup_exit.exited(queue, pid, 8), 'missing picker NOTE_EXIT')
        except BaseException:
            session.retain_profile = True
            raise
    expected = original if change is None else assignments(original, change, owner)
    go.require(project(session) == expected, 'A readback mismatch')
    if change is not None:
        slots.update(change)
    print(f'PASS {name}: observed exit and A readback (not RPC attempt evidence)', flush=True)


def prepare_workspaces(a, b, git):
    env = a.env
    # The fixture helper uses the native Apple Git launcher. Verify its resolved tool before use.
    developer = Path(os.fsdecode(command(['/usr/bin/xcode-select', '-p'], env, a.root, 5).strip()))
    native_git = developer / 'usr/bin/git'
    go.require(native_git == git, 'fixture Git differs from approved Git')
    repo, verify = git_fixture(a)
    root, _ = primary(a, repo, 'primary')
    cwd = a.root / 'control-cwd'
    cwd.mkdir(mode=0o700)
    control, _ = primary(a, cwd, 'control')
    (child, _), _ = linked(a, root, verify, 'linked')
    for label in ('primary', 'control', 'linked'):
        cwd = b.root / f'{label}-cwd'
        cwd.mkdir(mode=0o700)
        primary(b, cwd, label)
    return root, control, child


def exercise(a, b, binary, lib, guard, git, progress):
    progress.stage = 'workspace-fixture'
    root, control, child = prepare_workspaces(a, b, git)
    progress.stage = 'workspace-readback'
    owner = {child: root}
    slots = {root: (1, 'auto'), control: (2, 'auto')}
    av, bv = project(a), project(b)
    go.require(set(av['workspaces']) == set(bv['workspaces']) and set(av['panes']) == set(bv['panes']), 'A/B ID collision not demonstrated')
    p, c = (av['workspaces'][wid]['worktree'] for wid in (root, child))
    go.require(p['is_linked_worktree'] is False and c['is_linked_worktree'] is True
               and p['repo_key'] and p['repo_key'] == c['repo_key'], 'linked ownership not verified')
    report(a, assignments(av, slots, owner))
    report(b, assignments(bv, {root: (4, 'pinned'), control: (3, 'auto'), child: (5, 'auto')}, {}))
    baseline_b = project(b)
    focus(a, root)
    progress.stage = 'client-admission'
    with ExitStack() as stack:
        journal = a.paths[0].with_name('herdr-server.log')
        journal_id = go.owned(a.root, journal)
        clients = []
        for _ in range(2):
            client = Client(a, stack)
            clients.append(client)
            bounded(client.drain, 8, 'attach-only client produced no frame')

            def admitted():
                events = log_events(journal, a.root, journal_id)
                go.require(all(action == b'connected' for action, _ in events), 'client detached during admission')
                ids = {ident for _, ident in events}
                return len(events) == len(ids) == len(clients)

            bounded(admitted, 8, 'distinct active clients not confirmed')

        def run(name, **kwargs):
            guard()
            trial(a, binary, clients, lib, name, owner, slots, **kwargs)
            go.require(project(b) == baseline_b, 'B readback changed')
            guard()

        progress.stage = 'popup-scenarios'
        run('Action / Esc list', keys=((0, ESC),))
        run('keybind / busy / first picker Esc', opener=0, busy=True, keys=((1, ESC),))
        run('swap Esc at confirmation', keys=((0, DOWN + ENTER), (0, ESC)), prompt=SWAP)
        run('swap decline', keys=((0, DOWN + ENTER), (0, b'n')), prompt=SWAP)
        reset = END + UP + ENTER
        run('reset Esc at confirmation', keys=((0, reset), (0, ESC)), prompt=RESET)
        run('reset decline', keys=((0, reset), (0, b'R' + ENTER)), prompt=RESET)
        focus(a, child)
        run('linked Pin A opens/B confirms', opener=0, writer=1, keys=((1, ENTER),), change={**slots, root: (1, 'pinned')})
        run('linked Unpin B opens/A confirms', opener=1, keys=((0, END + UP + UP + ENTER),), change={**slots, root: (1, 'auto')})
        run('Swap B opens/A confirms', opener=1, keys=((1, HOME + DOWN + ENTER), (0, b'y')), prompt=SWAP,
            change={root: (2, 'pinned'), control: (1, 'auto')})
        run('Swap A opens/B confirms', opener=0, writer=1, keys=((0, HOME + ENTER), (1, b'y')), prompt=SWAP,
            change={root: (1, 'pinned'), control: (2, 'auto')})
        reset_slots = {wid: (i, 'auto') for i, wid in enumerate(sorted(slots), 1)}
        run('Reset A opens / mixed A+B input', opener=0, keys=((0, reset), (0, b'RE'), (1, b'SET' + ENTER)),
            prompt=RESET, change=reset_slots)
        run('linked Pin B opens/A confirms', opener=1, keys=((0, HOME + DOWN * 2 + ENTER),),
            change={**slots, root: (3, 'pinned')})
        run('Reset B opens/A confirms', opener=1, keys=((1, reset), (0, b'RESET' + ENTER)),
            prompt=RESET, change=reset_slots)

        def shift(before):
            focus(a, control)
            after = project(a)
            expected = {**before, 'focus': after['focus']}
            go.require(after == expected, 'focus stimulus altered topology or metadata')
            return expected

        run('focus change before confirmation', keys=((1, ENTER),), disturb=shift)
        focus(a, child)

        def remove(before):
            a.rpc('workspace.close', {'workspace_id': child})
            after = project(a)
            expected = {**before, 'focus': after['focus'],
                        'workspaces': {wid: w for wid, w in before['workspaces'].items() if wid != child}}
            for kind in ('tabs', 'panes'):
                expected[kind] = {ident: row for ident, row in before[kind].items() if row['workspace_id'] != child}
            go.require(after == expected and child in before['workspaces'], 'target disappearance not verified')
            return expected

        run('linked target disappears before confirmation', keys=((1, ENTER),), disturb=remove)
    print('SKIP visual verdict, duplicate final keystrokes, pre-entry races and RPC-attempt audit', flush=True)


def run(args, progress):
    go.require(sys.platform == 'darwin' and not any(k.startswith('HERDR_') for k in os.environ), 'Darwin outside Herdr required')
    lib = popup_exit.Libproc()
    tools = tuple(dict.fromkeys((args.herdr, args.go, args.git, Path(sys.executable).resolve(),
                                 Path('/usr/bin/git'), Path('/usr/bin/xcode-select'), Path('/bin/sh'))))
    original = {p: physical(p) for p in tools}
    expected_herdr = bytes.fromhex(args.herdr_sha)
    for path in tools:
        try:
            executable = os.access(path, os.X_OK)
        except OSError as exc:
            raise go.StandError('stand tool access indeterminate') from exc
        go.require(executable, 'stand tool not executable')
    go.require(original.get(args.herdr) == expected_herdr, 'approved Herdr SHA mismatch')
    progress.stage = 'private-profile'
    root = Path(tempfile.mkdtemp(prefix='wp-', dir='/private/tmp'))
    initial = bench.identity(root.lstat())
    sessions = []
    verified = False
    try:
        go.require(root.resolve(strict=True) == root and stat.S_IMODE(root.stat().st_mode) == 0o700, 'private root')
        profiles = []
        for label in ('A', 'B'):
            folder = root / label
            folder.mkdir(mode=0o700)
            env = go.profile_env(folder)
            config = folder / 'c/herdr/config.toml'
            config.parent.mkdir(mode=0o700)
            config.write_text(CONFIG, encoding='ascii')
            env.update(HERDR_CONFIG_PATH=str(config), GIT_OPTIONAL_LOCKS='0', GIT_TERMINAL_PROMPT='0',
                       GIT_CEILING_DIRECTORIES=str(folder), LC_ALL='C')
            profiles.append((folder, env, config))
        folder, env, _ = profiles[0]
        # Let git address only the explicitly selected checkout, not two profiles or user settings.
        progress.stage = 'checkout'
        manifest = repository(args.git, env, args.revision)
        progress.stage = 'build'
        build = folder / 'build'
        build.mkdir(mode=0o700)
        binary = build / 'herdr-workspace-badges'
        goenv = dict(env, GOENV='off', GOWORK='off', GOTOOLCHAIN='local', GOPROXY='off', GOSUMDB='off',
                     GOVCS='*:off', GOTELEMETRY='off', GOFLAGS='-mod=vendor', CGO_ENABLED='0',
                     GOCACHE=str(build / 'cache'), GOPATH=str(build / 'path'), GOMODCACHE=str(build / 'mod'))
        command([args.go, 'telemetry', 'off'], goenv, folder, 5)
        go.require(command([args.go, 'telemetry'], goenv, folder, 5).strip() == b'off', 'Go telemetry not off')
        tooldir = Path(os.fsdecode(command([args.go, 'env', 'GOTOOLDIR'], goenv, folder, 5).strip()))
        backends = {tooldir / name: physical(tooldir / name) for name in ('asm', 'compile', 'link')}
        command([args.go, 'build', '-trimpath', '-buildvcs=false', '-o', binary, './cmd/herdr-workspace-badges'],
                goenv, PROJECT, 120)
        fixture = build / 'herdr-plugin.toml'
        fixture.write_text(fixture_text(MANIFEST.read_text(encoding='ascii'), binary), encoding='ascii')
        tracked_inputs = original | backends | {p: physical(p) for p in (binary, fixture, *(c for _, _, c in profiles))}

        def guard():
            go.require(all(physical(p) == digest for p, digest in tracked_inputs.items()), 'stand input SHA changed')

        print(f'checkout manifest {manifest}; production binary {tracked_inputs[binary].hex()}', flush=True)
        try:
            for label, (folder, env, _) in zip(('A', 'B'), profiles, strict=True):
                progress.stage = 'server-a' if label == 'A' else 'server-b'
                guard()
                version = bench.binary_version(args.herdr, env, folder)
                go.require(version == '0.9.5', 'expected pinned Herdr v0.9.5')
                s = bench.Session(args.herdr, folder, env, label, version)
                sessions.append(s)
                s.ready()
                view = project(s)
                go.require(not any(view[kind] for kind in ('workspaces', 'tabs', 'panes')), 'initial server not empty')
            a, b = sessions
            progress.stage = 'registry'
            reg = a.root / 'c/herdr/plugins.json'
            go.require(not os.path.lexists(reg), 'private registry already exists')
            plugin = bench.result_payload(a.rpc('plugin.link', {'path': str(fixture), 'enabled': True}), 'plugin_linked', 'plugin')
            go.require(plugin['plugin_id'] == PLUGIN and plugin['manifest_path'] == str(fixture)
                       and plugin['enabled'] is True and not plugin.get('warnings'), 'private link not confirmed')
            tracked_inputs[reg] = physical(reg)
            exercise(a, b, binary, lib, guard, args.git, progress)
        finally:
            previous_stage = progress.stage
            progress.stage = 'cleanup'
            # Attempt every owned server even if a different one failed cleanup.
            clean = True
            for s in reversed(sessions):
                try:
                    go.stop(s)
                except (bench.CheckError, OSError, subprocess.SubprocessError):
                    clean = False
                    with suppress(bench.CheckError, OSError, subprocess.SubprocessError):
                        stop_child(s.process)
                clean = clean and not getattr(s, 'retain_profile', False)
            guard()
            # Read-only Git verification must also run when a signal requested cancellation.
            interrupted, bench.interrupted = bench.interrupted, None
            try:
                go.require(repository(args.git, profiles[0][1], args.revision) == manifest, 'checkout manifest changed')
            finally:
                bench.interrupted = interrupted
            go.require(clean, 'cleanup unconfirmed')
            progress.stage = previous_stage
        bench.check_interrupt()
        progress.stage = 'cleanup'
        verified = True
    finally:
        if verified and root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial:
            shutil.rmtree(root)
            go.require(not os.path.lexists(root), 'private profile removal failed')
        else:
            print(f'Private profile retained: {root}', flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    for name in ('herdr', 'go', 'git'):
        parser.add_argument(f'--{name}', type=Path, required=True, help=f'physical absolute {name} executable')
    parser.add_argument('--revision', required=True, help='approved clean checkout HEAD')
    parser.add_argument('--herdr-sha', required=True, help='trusted SHA-256 of pinned Herdr build')
    parser.add_argument('--approved-offline-live', action='store_true', help='attest separate live approval and external network isolation')
    args = parser.parse_args()
    if not (args.approved_offline_live and re.fullmatch('[0-9a-f]{40}', args.revision)
            and re.fullmatch('[0-9a-f]{64}', args.herdr_sha)):
        parser.error('requires separate live approval, network isolation and exact revision/SHA')
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    signal.signal(signal.SIGALRM, bench.interrupt)
    signal.alarm(360)
    umask = os.umask(0o077)
    progress = SimpleNamespace(stage='preflight')
    try:
        run(args, progress)
    except (bench.CheckError, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError) as exc:
        print(f'FAIL stand [{progress.stage}]: {go.reason(exc)}', flush=True)
        return 1
    finally:
        signal.alarm(0)
        os.umask(umask)
    print('PASS scoped A/B readback and cleanup; no visual acceptance', flush=True)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
