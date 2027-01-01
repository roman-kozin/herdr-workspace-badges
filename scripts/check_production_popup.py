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
from contextlib import ExitStack, contextmanager
from pathlib import Path

import check_go_hooks as go
import check_sessions as bench
import popup_exit
import popup_journal
import popup_screen
from check_clients import log_events
from check_hooks import wait_group
from check_worktrees import linked, primary
from preview_badges import CONTRAST, git_fixture

PROJECT = Path(__file__).resolve().parents[1]
MANIFEST = PROJECT / 'testdata/popup/herdr-plugin.toml'
PLUGIN = 'herdr-workspace-badges'
ACTION = 'change-badge'
BUSY_DIAGNOSTIC = 'badges: Change Badge popup is already open'
KEY = b'\x02\x1b[24~'
UP, DOWN, HOME, END, ENTER, ESC = b'\x1b[A', b'\x1b[B', b'\x1b[H', b'\x1b[F', b'\r', b'\x1b'
SWAP, RESET = 'swap', 'reset'
CONFIG = bench.CONFIG + f'''
[session]
resume_agents_on_restore = false
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "{PLUGIN}.{ACTION}"
'''


def ready_config():
    markers = ', '.join(f'{{ token = "$wsb_{i:02}", fg = "{color}" }}' for i, color in enumerate(CONTRAST, 1))
    return 'onboarding = false\n' + CONFIG + f'''
[ui.sidebar.spaces]
rows = [["state_icon", {markers}, "workspace"], ["branch", "git_status"]]
[ui.sidebar.agents]
rows = [["state_icon", {markers}, "machine", "workspace", "tab"], ["agent"]]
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
    action_row, proof = original['actions']
    pane_row, = original['panes']
    placeholder = '/isolated-fixture/herdr-workspace-badges'
    go.require(action_row['id'] == ACTION and action_row['command'] == [placeholder, ACTION]
               and proof['id'] == 'verify-setup' and proof['command'] == ['./herdr-workspace-badges', 'verify-setup']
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


def select_graphical(slot):
    row, col = divmod(slot - 1, 8)
    return HOME + DOWN * row + b'\x1b[C' * col + ENTER


def bounded(predicate, seconds, failure):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        bench.check_interrupt()
        result = predicate()
        if result:
            return result
        time.sleep(0.03)
    raise go.StandError(failure)


class CleanupFailed(Exception):
    """Stop the run without inventing a primary failure."""


class Progress:
    def __init__(self):
        self.stage = 'preflight'
        self.primary = None
        self.cleanup = []
        self.journal = None
        self.lib = None
        self.identities = {}

    def evidence_fault(self):
        failure = ('journal', 'cleanup evidence unavailable')
        if failure not in self.cleanup:
            self.cleanup.append(failure)

    def note(self, role, event, outcome, identity=None):
        if self.journal is not None:
            try:
                self.journal.append(role, event, outcome, identity)
            except popup_journal.EvidenceError:
                self.evidence_fault()

    def before_input(self):
        if self.journal is not None:
            try:
                self.journal.before_input()
            except popup_journal.EvidenceError:
                self.evidence_fault()
        self.check_cleanup()

    def direct_identity(self, role, child, *, spawn=False):
        if self.lib is None or (not spawn and child.returncode is not None):
            return
        try:
            identity = self.lib.full_identity(child.pid, os.getpid())
            if spawn:
                if child.pid <= 1 or identity[2:4] != (child.pid, child.pid):
                    raise popup_exit.Unarmed('not a private session leader')
                self.identities[role] = identity
            outcome = 'ok' if self.identities.get(role) == identity else 'mismatch'
        except popup_exit.Unarmed:
            identity, outcome = None, 'unknown'
        self.note(role, 'identity', outcome, identity)
        if outcome != 'ok':
            self.evidence_fault()

    def seal(self, outcome):
        if self.journal is not None and not self.journal.sealed and not self.journal.failed:
            try:
                self.journal.seal(outcome)
            except popup_journal.EvidenceError:
                self.evidence_fault()

    def record(self, exc):
        if self.primary is None and not isinstance(exc, CleanupFailed):
            self.primary = (self.stage, go.reason(exc))

    @contextmanager
    def capture(self):
        try:
            yield
        except Exception as exc:
            self.record(exc)
            raise

    @contextmanager
    def teardown(self, stage):
        try:
            yield
        except Exception as exc:  # noqa: BLE001 — preserve the primary failure and continue cleanup.
            self.cleanup.append((stage, go.reason(exc)))

    def close(self, stage, fn, *args):
        with self.teardown(stage):
            fn(*args)

    def check_cleanup(self):
        if self.cleanup:
            raise CleanupFailed()


def observed(progress, role, event, operation, *args, **kwargs):
    identity = progress.identities.get(role)
    try:
        operation(*args, **kwargs)
    except subprocess.TimeoutExpired:
        progress.note(role, event, 'timeout', identity)
        raise
    except Exception:
        progress.note(role, event, 'error', identity)
        raise
    progress.note(role, event, 'ok', identity)


def observe_group(progress, role, child, seconds):
    identity = progress.identities.get(role)
    try:
        wait_group(child.pid, seconds=seconds)
    except Exception as exc:
        outcome = 'present' if str(exc) == 'cleanup: process group still present' else 'unknown'
        progress.note(role, 'group', outcome, identity)
        raise
    progress.note(role, 'group', 'absent', identity)


def stop_child(child, progress, role):
    term_timed_out = False
    if child.poll() is None:
        progress.direct_identity(role, child)
        observed(progress, role, 'term', child.terminate)
        try:
            observed(progress, role, 'wait', child.wait, timeout=2)
        except subprocess.TimeoutExpired:
            progress.direct_identity(role, child)
            observed(progress, role, 'kill', child.kill)
            try:
                observed(progress, role, 'wait', child.wait, timeout=3)
            except subprocess.TimeoutExpired as exc:
                raise go.StandError('TERM timeout; KILL timeout') from exc
            term_timed_out = True
    suffix = ' after TERM timeout and KILL' if term_timed_out else ''
    try:
        observed(progress, role, 'reap', child.wait, timeout=0)
    except subprocess.TimeoutExpired as exc:
        raise go.StandError('reap timeout' + suffix) from exc
    try:
        observe_group(progress, role, child, 3)
    except bench.CheckError as exc:
        if str(exc) != 'cleanup: process group still present':
            raise
        raise go.StandError('process group timeout' + suffix) from exc


def stop_server(s, progress, role):
    child = s.process
    if child.poll() is None:
        def request():
            if s.sockets is None:
                s.sockets = s.socket_identities()
            go.require(s.rpc('server.stop')['type'] == 'ok', 'cleanup-stop')

        observed(progress, role, 'stop', request)
        observed(progress, role, 'wait', child.wait, timeout=5)
    progress.note(role, 'reap', 'ok', progress.identities.get(role))
    observe_group(progress, role, child, 6)
    go.require(child.returncode == 0 and not any(os.path.lexists(p) for p in s.paths), 'cleanup-exit')


class Client:
    def __init__(self, session, stack, progress, index):
        go.require(session.socket_identities() == session.sockets, 'client endpoint drift')
        with socket.socket(socket.AF_UNIX) as probe:
            session.connect(probe, session.paths[1])
        master, slave = os.openpty()
        self.fd = master
        stack.callback(progress.close, f'client-{index}-master', os.close, master)
        with ExitStack() as slave_stack, progress.capture():
            slave_stack.callback(progress.close, f'client-{index}-slave', os.close, slave)
            os.set_blocking(master, False)
            fcntl.ioctl(slave, termios.TIOCSWINSZ, struct.pack('HHHH', popup_screen.ROWS, popup_screen.COLS, 0, 0))
            # This CLI never starts threads; only its new client gets a controlling terminal.
            go.require(threading.active_count() == 1, 'client launch requires single-threaded stand')
            role = f'client-{index}'
            self.process = subprocess.Popen([session.binary, '--session', session.name, 'client'],
                                            cwd=session.root, env=session.env, stdin=slave, stdout=slave,
                                            stderr=slave, start_new_session=True,
                                            preexec_fn=lambda: fcntl.ioctl(0, termios.TIOCSCTTY, 0))  # noqa: PLW1509
            stack.callback(progress.close, f'{role}-stop', stop_child, self.process, progress, role)
            progress.direct_identity(role, self.process, spawn=True)
        progress.check_cleanup()
        self.screen = popup_screen.Screen()

    def drain(self):
        go.require(self.process.poll() is None, 'attach-only client exited')
        size = fcntl.ioctl(self.fd, termios.TIOCGWINSZ, bytes(8))
        if struct.unpack('HHHH', size)[:2] != (popup_screen.ROWS, popup_screen.COLS):
            self.screen.invalidate()
        for _ in range(16):
            try:
                chunk = os.read(self.fd, 8192)
            except BlockingIOError:
                return self.screen.complete
            go.require(chunk, 'client terminal EOF')
            self.screen.feed(chunk)
        return False  # Buffered output may still invalidate the current observation.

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
        proofs = {key for key in fresh if logs[key]['action_id'] == 'verify-setup'}
        go.require(len(proofs) <= (0 if busy else 1) and all(
            logs[key]['command'] == ['./herdr-workspace-badges', 'verify-setup'] for key in proofs), 'Setup proof journal drift')
        fresh -= proofs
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
        if busy:
            go.require(row['stderr'].strip() == BUSY_DIAGNOSTIC, 'busy rejection not confirmed')
            return True
        if not proofs:
            return False
        proof = logs[next(iter(proofs))]
        if proof['status'] == 'running':
            return False
        go.require(proof['status'] == 'succeeded' and type(proof['exit_code']) is int
                   and proof['exit_code'] == 0, 'Setup proof did not succeed')
        return True

    bounded(done, 8, 'Action not settled')


def picker_heading(root, slots, *, label=None):
    go.require(re.fullmatch(r'[A-Za-z0-9:_-]{1,40}', root), 'unsupported fixture workspace ID')
    slot, mode = slots[root]
    go.require(1 <= slot <= 32 and mode in ('auto', 'pinned'), 'unsupported fixture assignment')
    shape = ('■', '▲', '◆', '▮')[(slot - 1) // 8]
    pins = sum(kind == 'pinned' for _, kind in slots.values())
    color = ('Blue', 'Green', 'Orange', 'Purple', 'Yellow', 'Pink', 'Cyan', 'Red')[(slot - 1) % 8]
    form = ('square', 'triangle', 'diamond', 'bar')[(slot - 1) // 8]
    return label or root, f'{shape} {mode.title()}', f'Roots: {len(slots)} / Pins: {pins}', f'{color} {form} · Current', slot


class PickerExited(go.StandError):
    """The armed NOTE_EXIT was observed, not inferred from a missing frame."""


class MenuUnknown(go.StandError):
    """A required client did not prove readiness by the deadline."""


def wait_prompt(clients, recipients, heading, epoch, mode, live, *, transition=None, typed=None):
    deadline = time.monotonic() + 5
    while True:
        bench.check_interrupt()
        live()
        statuses = []
        for i, client in enumerate(clients):
            if not client.drain():
                statuses.append('unknown')
            elif client.screen.ready(*heading, mode, epoch[i], transition=None if transition is None else transition[i], typed=typed):
                statuses.append('ready')
            else:
                statuses.append('not-ready')
        live()
        if all(statuses[i] == 'ready' for i in recipients):
            return tuple(c.screen.clock for c in clients)
        if time.monotonic() >= deadline:
            raise MenuUnknown(f'picker readiness timeout (client-1={statuses[0]}, client-2={statuses[1]})')
        time.sleep(0.03)


def trial(session, binary, clients, lib, name, owner, slots, *, progress, root, opener=None, writer=0, keys=(),
          prompt=None, change=None, busy=False, disturb=None, mixed=False, reroll=False, label=None):
    progress.stage = 'popup-before'
    original = project(session)
    heading = picker_heading(root, slots, label=label)
    before = [('modal' if c.screen.modal() else 'clear') if c.drain() else 'unknown' for c in clients]
    go.require(before == ['clear', 'clear'], f'prior modal/screen check (client-1={before[0]}, client-2={before[1]})')
    epoch = tuple(c.screen.clock for c in clients)
    progress.stage = 'popup-arming'
    with ExitStack() as witness, progress.capture():
        queue = select.kqueue()
        witness.callback(progress.close, 'picker-kqueue', queue.close)
        identity = []
        pid = None
        note_seen = False

        def exited(timeout):
            nonlocal note_seen
            if pid is not None and not note_seen:
                note_seen = popup_exit.exited(queue, pid, timeout)
            return note_seen

        def final_sample():
            try:
                exited(0)
            finally:
                progress.note('picker', 'exit', 'note' if note_seen else 'unknown',
                              identity[0] if pid is not None and identity else None)
                if not note_seen:
                    session.retain_profile = True

        if progress.journal is not None:
            witness.callback(progress.close, 'picker-witness', final_sample)
        try:
            progress.stage = 'popup-action'
            progress.before_input()
            action(session, binary, None if opener is None else clients[opener])
            progress.stage = 'popup-arming'

            def arming_identity():
                identity[:] = lib.identities(session.process, binary)
                return list(identity)

            pid = popup_exit.arm(arming_identity, queue)
            progress.note('picker', 'arm', 'ok', identity[0] if identity else None)
            progress.check_cleanup()
        except popup_exit.Unarmed:
            progress.note('picker', 'arm', 'unknown')
            # No key is sent to an unverified picker. An unarmed exit is not cleanup evidence.
            print(f'SKIP {name}: picker witness could not be armed', flush=True)
            session.retain_profile = True
            raise go.StandError('picker witness could not be armed') from None
        except BaseException:
            if pid is None:
                progress.note('picker', 'arm', 'unknown')
            session.retain_profile = True
            raise
        def live():
            if exited(0):
                raise PickerExited('picker NOTE_EXIT observed before input')
            try:
                current = lib.identities(session.process, binary)
            except popup_exit.Unarmed:
                current = []
            if len(identity) != 1 or identity[0][0] != pid or current != identity:
                if exited(0):
                    raise PickerExited('picker NOTE_EXIT observed before input')
                raise go.StandError('picker identity unconfirmed without NOTE_EXIT')

        def observe(recipients, mode='list', *, transition=None, typed=None):
            progress.stage = 'popup-menu'
            return wait_prompt(clients, recipients, heading, epoch, mode, live, transition=transition, typed=typed)

        try:
            if busy:
                observe((writer,))
                progress.stage = 'popup-action-busy'
                progress.before_input()
                action(session, binary, busy=True)
            transition = None
            if disturb:
                transition = observe((writer,))
                progress.stage = 'popup-disturb'
                original = disturb(original)
                try:
                    # No old frame authorizes input after a focus/target change.
                    observe((keys[0][0],), transition=transition)
                except (PickerExited, MenuUnknown) as exc:
                    progress.stage = 'popup-exit'
                    if isinstance(exc, MenuUnknown):
                        live()
                        session.rpc('popup.close')
                        go.require(exited(8), 'missing picker NOTE_EXIT after close')
                    progress.stage = 'popup-readback'
                    go.require(project(session) == original, 'metadata changed after target perturbation')
                    print(f'SKIP {name}: fresh original picker not available after drift', flush=True)
                    return
            for index, (sender, data) in enumerate(keys):
                mode = prompt if index and prompt else 'list'
                typed = ('', '', 'RE', 'RESET')[index] if mixed and index else None
                recipients = (0, 1) if mixed and index == 3 else (sender,)
                transition = observe(recipients, mode, transition=transition, typed=typed)
                progress.stage = 'popup-input'
                progress.before_input()
                clients[sender].send(data)
            progress.stage = 'popup-exit'
            go.require(exited(8), 'missing picker NOTE_EXIT')
        except BaseException:
            session.retain_profile = True
            raise
    progress.check_cleanup()
    progress.stage = 'popup-readback'
    observed = project(session)
    if reroll:
        drawn = {wid: go.graphical_auto(observed['workspaces'][wid]['tokens'] or {}) for wid in slots}
        values = [slot for slot in drawn.values() if slot is not None]
        go.require(len(values) == len(slots) == len({(slot - 1) % 8 for slot in values})
                   == len({(slot - 1) // 8 for slot in values}), 'Reset slots are not balanced graphical Auto')
        change = {wid: (slot, 'auto') for wid, slot in drawn.items() if slot is not None}
    expected = original if change is None else assignments(original, change, owner)
    go.require(observed == expected, 'A readback mismatch')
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
    with ExitStack() as stack, progress.capture():
        journal = a.paths[0].with_name('herdr-server.log')
        journal_id = go.owned(a.root, journal)
        clients = []
        for index in (1, 2):
            client = Client(a, stack, progress, index)
            clients.append(client)
            bounded(lambda client=client: client.drain() and client.screen.committed > 0, 8,
                    'attach-only client produced no supported frame')

            def admitted():
                events = log_events(journal, a.root, journal_id)
                go.require(all(action == b'connected' for action, _ in events), 'client detached during admission')
                ids = {ident for _, ident in events}
                return len(events) == len(ids) == len(clients)

            bounded(admitted, 8, 'distinct active clients not confirmed')

        def run(name, **kwargs):
            progress.stage = 'popup-input-integrity'
            guard()
            trial(a, binary, clients, lib, name, owner, slots, progress=progress, root=root, label='primary', **kwargs)
            progress.check_cleanup()
            progress.stage = 'popup-readback-b'
            go.require(project(b) == baseline_b, 'B readback changed')
            progress.stage = 'popup-input-integrity'
            guard()

        progress.stage = 'popup-scenarios'
        run('Action / Esc list', keys=((0, ESC),))
        run('keybind / busy / first picker Esc', opener=0, busy=True, keys=((1, ESC),))
        run('swap Esc at confirmation', keys=((0, select_graphical(2)), (0, ESC)), prompt=SWAP)
        run('swap decline', keys=((0, select_graphical(2)), (0, b'n')), prompt=SWAP)
        reset = END + DOWN * 2 + ENTER
        run('reset Esc at confirmation', keys=((0, reset), (0, ESC)), prompt=RESET)
        run('reset decline', keys=((0, reset), (0, b'R' + ENTER)), prompt=RESET)
        focus(a, child)
        run('linked Pin A opens/B confirms', opener=0, writer=1, keys=((1, ENTER),), change={**slots, root: (1, 'pinned')})
        run('linked Unpin B opens/A confirms', opener=1, keys=((0, END + DOWN + ENTER),), change={**slots, root: (1, 'auto')})
        run('Swap B opens/A confirms', opener=1, keys=((1, select_graphical(2)), (0, b'y')), prompt=SWAP,
            change={root: (2, 'pinned'), control: (1, 'auto')})
        run('Swap A opens/B confirms', opener=0, writer=1, keys=((0, HOME + ENTER), (1, b'y')), prompt=SWAP,
            change={root: (1, 'pinned'), control: (2, 'auto')})
        run('Reset A opens / mixed A+B input', opener=0, keys=((0, reset), (0, b'RE'), (1, b'SET'), (1, ENTER)),
            prompt=RESET, reroll=True, mixed=True)
        free = next(slot for slot in range(1, 33) if (slot, 'auto') not in slots.values())
        run('linked Pin B opens/A confirms', opener=1, keys=((0, select_graphical(free)),),
            change={**slots, root: (free, 'pinned')})
        run('Reset B opens/A confirms', opener=1, keys=((1, reset), (0, b'RESET' + ENTER)),
            prompt=RESET, reroll=True)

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
    progress.check_cleanup()
    print('SKIP visual verdict, duplicate final keystrokes, pre-entry races and RPC-attempt audit', flush=True)


def finish_servers(sessions, guard, verify_checkout, progress):
    for s in reversed(sessions):
        tag = 'server-a' if s.label == 'A' else 'server-b'
        try:
            stop_server(s, progress, tag)
        except Exception as exc:  # noqa: BLE001 — continue with the other owned server.
            progress.cleanup.append((f'{tag}-stop', go.reason(exc)))
            progress.close(f'{tag}-fallback', stop_child, s.process, progress, tag)
        if getattr(s, 'retain_profile', False):
            progress.cleanup.append((f'{tag}-picker', 'picker exit unconfirmed'))
    progress.close('input-postcheck', guard)
    interrupted, bench.interrupted = bench.interrupted, None
    try:
        progress.close('checkout-postcheck', verify_checkout)
    finally:
        bench.interrupted = interrupted


def remove_profile(root, initial):
    go.require(root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial, 'profile identity changed')
    try:
        shutil.rmtree(root)
    except OSError as exc:
        raise go.StandError('private profile removal failed') from exc
    go.require(not os.path.lexists(root), 'private profile removal failed')


def finish_profile(root, initial, progress):
    progress.close('cleanup-interrupt', bench.check_interrupt)
    progress.seal('error' if progress.cleanup else 'ok')
    if progress.journal is not None:
        progress.close('journal-close', progress.journal.close)
        progress.close('cleanup-interrupt', bench.check_interrupt)
    progress.check_cleanup()
    progress.close('profile-removal', remove_profile, root, initial)
    progress.check_cleanup()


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
    sessions = []
    removed = False
    try:
        initial = bench.identity(root.lstat())
        progress.stage = 'journal'
        try:
            progress.journal = popup_journal.Journal(root, initial)
        except (OSError, popup_journal.EvidenceError):
            progress.evidence_fault()
            raise CleanupFailed() from None
        progress.lib = lib
        profiles = []
        for label in ('A', 'B'):
            folder = root / label
            folder.mkdir(mode=0o700)
            env = go.profile_env(folder)
            config = folder / 'c/herdr/config.toml'
            config.parent.mkdir(mode=0o700)
            config.write_text(ready_config(), encoding='ascii')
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

        def verify_checkout():
            go.require(repository(args.git, profiles[0][1], args.revision) == manifest, 'checkout manifest changed')

        print(f'checkout manifest {manifest}; production binary {tracked_inputs[binary].hex()}', flush=True)
        try:
            for label, (folder, env, _) in zip(('A', 'B'), profiles, strict=True):
                progress.stage = 'server-a' if label == 'A' else 'server-b'
                guard()
                version = bench.binary_version(args.herdr, env, folder)
                go.require(version == '0.9.5', 'expected pinned Herdr v0.9.5')
                s = bench.Session(args.herdr, folder, env, label, version)
                sessions.append(s)
                progress.direct_identity(f'server-{label.lower()}', s.process, spawn=True)
                progress.check_cleanup()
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
        except Exception as exc:
            progress.record(exc)
            raise
        finally:
            finish_servers(sessions, guard, verify_checkout, progress)
        finish_profile(root, initial, progress)
        removed = True
    finally:
        if progress.journal is not None and not removed:
            progress.seal('error')
            progress.close('journal-close', progress.journal.close)
        if not removed:
            print(f'Private profile retained if present: {root}', flush=True)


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
    progress = Progress()
    try:
        run(args, progress)
    except Exception as exc:  # noqa: BLE001 — print only classified diagnostics.
        progress.record(exc)
        if progress.primary is not None:
            stage, reason = progress.primary
            print(f'FAIL stand [{stage}]: {reason}', flush=True)
        for stage, reason in progress.cleanup:
            print(f'FAIL cleanup [{stage}]: {reason}', flush=True)
        return 1
    finally:
        signal.alarm(0)
        os.umask(umask)
    print('PASS scoped A/B readback and cleanup; no visual acceptance', flush=True)
    return 0


if __name__ == '__main__':
    raise SystemExit(main())
