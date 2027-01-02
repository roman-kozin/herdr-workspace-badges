"""Offline contract tests. No Herdr, Git subprocess, or Go executable is run."""

import contextlib
import copy
import errno
import io
import json
import os
import signal
import socket
import sys
import tempfile
import tomllib  # pyright: ignore[reportMissingImports]
import unittest
from pathlib import Path
from types import SimpleNamespace
from typing import Any
from unittest.mock import Mock, patch

import check_clear_cycle as cycle
import check_go_hooks as go
import check_reset as reset

BINARY = Path('/private/probe/badges')


def setUpModule():
    # Any path not explicitly supplying a fake PTY must fail before touching the OS.
    guard = patch.object(os, 'openpty', side_effect=AssertionError('unexpected offline openpty'))
    unittest.addModuleCleanup(guard.stop)
    guard.start()


class CompatibilityTests(unittest.TestCase):
    def test_binary_version_and_ping(self):
        bench = go.bench
        for version in ('0.9.5', '0.9.6'):
            with (self.subTest(version=version),
                  patch.object(bench.subprocess, 'run', return_value=SimpleNamespace(
                      stdout=f'herdr {version}\n'.encode(), returncode=0)) as run):
                s = bench.Session.__new__(bench.Session)
                s.version = bench.binary_version(BINARY, {}, BINARY.parent)
                run.assert_called_once()
                self.assertEqual(run.call_args.args[0], [str(BINARY), '--version'])
                self.assertEqual(s.version, version)
                with patch.object(s, 'rpc', return_value={'type': 'pong', 'version': version}):
                    s.check_ping()
                for reply in ({'type': 'wrong', 'version': version}, {'type': 'pong', 'version': '1.0.0'}):
                    with patch.object(s, 'rpc', return_value=reply), self.assertRaises(bench.CheckError):
                        s.check_ping()
        for stdout in (b'herdr \n', b'herdr 0.9.6\nprivate', b'herdr v0.9.6\n', b'herdr \xff\n'):
            with (patch.object(bench.subprocess, 'run', return_value=SimpleNamespace(stdout=stdout, returncode=0)),
                  self.assertRaisesRegex(bench.CheckError, '^invalid Herdr binary version$')):
                bench.binary_version(BINARY, {}, BINARY.parent)

    def test_snapshot_and_envelope_validation(self):
        bench = go.bench
        for version, protocol, message in (
                ('0.9.6', 22, None), ('0.9.5', 22, 'did not match'),
                ('0.9.6', 23, 'expected 22, got 23; update the plugin'),
                ('private payload', 23, 'invalid version'), ('0.9.6', None, 'invalid version'),
                ('0.9.6', True, 'invalid version'), ('0.9.6', 23.0, 'invalid version'),
                ('0.9.6', '23', 'invalid version'), ('0.9.6', -23, 'invalid version')):
            with self.subTest(version=version, protocol=protocol):
                data = {'version': version, 'protocol': protocol, 'workspaces': [], 'panes': [], 'tabs': []}
                s = SimpleNamespace(version='0.9.6', rpc=Mock(return_value={'type': 'session_snapshot', 'snapshot': data}))
                if message:
                    with self.assertRaisesRegex(bench.CheckError, message):
                        bench.snapshot(s)
                else:
                    self.assertEqual(bench.snapshot(s), data)
        for line in (b'{"id":"x","result":{"protocol":22,"Protocol":23}}',
                     b'{"id":"x","result":{},"error":{}}', b'{"id":"y","result":{}}',
                     b'{"id":"x","result":{"protocol":NaN}}', b'not JSON'):
            with self.assertRaises(bench.CheckError):
                bench.decode_reply(line, 'x', 'session.snapshot')


class ResetTests(unittest.TestCase):
    def test_pty_prompt_and_cleanup(self):
        target = Path('/private/probe/a.sock')
        prompt = reset.prompt_bytes(target, 1)
        for fault in ('ok', 'target', 'extra', 'queued-extra', 'stdout', 'limit', 'timeout', 'eof', 'spawn', 'sigint'):
            with self.subTest(fault=fault), contextlib.ExitStack() as stack:
                s = SimpleNamespace(root=target.parent, paths=[target], env={'LANG': 'C'})
                selector = stack.enter_context(patch.object(reset.selectors, 'DefaultSelector')).return_value
                streams = selector.__enter__.return_value
                child = Mock()
                child.stdout.fileno.return_value = 10
                child.stderr.fileno.return_value = 11
                child.poll.return_value = None
                child.wait.return_value = 0
                events = [(11, prompt[:17]), (11, prompt[17:]), (11, b'done\n'), (11, b''), (10, b'')]
                if fault == 'queued-extra':
                    events[2] = (11, b'x')
                elif fault not in ('ok', 'spawn'):
                    events[1] = (10 if fault == 'stdout' else 11, {
                        'target': b'/wrong', 'extra': prompt[17:] + b'x', 'stdout': b'x',
                        'limit': b'x' * 4096, 'timeout': b'', 'eof': b'', 'sigint': prompt[17:],
                    }[fault])
                pending = iter(events)
                active = {10, 11}
                streams.get_map.side_effect = lambda active=active: active
                streams.unregister.side_effect = active.remove
                clock = [0]
                reader = stack.enter_context(patch.object(reset.os, 'read'))

                def select(wait, fault=fault, pending=pending, clock=clock, reader=reader):
                    if wait == 0 and fault != 'queued-extra':
                        return []
                    if fault == 'timeout':
                        clock[0] = 11
                        return []
                    if fault == 'sigint':
                        go.bench.interrupt(signal.SIGINT, None)
                    fd, chunk = next(pending)
                    reader.return_value = chunk
                    return [(SimpleNamespace(fd=fd), None)]

                streams.select.side_effect = select
                stack.enter_context(patch.object(go.bench, 'interrupted', None))
                stack.enter_context(patch.object(reset.time, 'monotonic', side_effect=lambda clock=clock: clock[0]))
                master, slave = os.pipe()
                stack.enter_context(patch.object(reset.os, 'openpty', return_value=(master, slave)))
                isatty = stack.enter_context(patch.object(reset.os, 'isatty', return_value=True))
                writer = stack.enter_context(patch.object(reset.os, 'write', return_value=6))
                spawn = stack.enter_context(patch.object(reset.subprocess, 'Popen', return_value=child,
                                                         side_effect=OSError if fault == 'spawn' else None))
                if fault == 'ok':
                    self.assertEqual(reset.invoke(s, BINARY, 420, prompt=prompt, reply=b'RESET\n'),
                                     (0, b'', prompt + b'done\n'))
                    writer.assert_called_once_with(master, b'RESET\n')
                else:
                    with self.assertRaises((go.bench.CheckError, OSError)):
                        reset.invoke(s, BINARY, 420, prompt=prompt, reply=b'RESET\n')
                    writer.assert_not_called()
                if fault != 'spawn':
                    child.terminate.assert_called_once()
                    child.stdout.close.assert_called_once()
                    child.stderr.close.assert_called_once()
                isatty.assert_called_once_with(slave)
                self.assertEqual(spawn.call_args.kwargs['stdin'], slave)
                for fd in (master, slave):
                    with self.assertRaises(OSError):
                        os.fstat(fd)

    def test_pty_rejects_other_scenarios_before_run(self):
        for args in ([], ['--scenario', 'doctor']):
            with (patch.object(sys, 'argv', ['runner', str(BINARY), str(BINARY), '--pty', *args]),
                  patch.object(go, 'run') as run, contextlib.redirect_stderr(io.StringIO()),
                  self.assertRaises(SystemExit) as error):
                go.main()
            self.assertEqual(error.exception.code, 2)
            run.assert_not_called()

    def test_driver(self):
        for fault in ('ok', 'reroll', 'code', 'stdout', 'stderr', 'b-drift', 'toml-drift', 'interrupt'):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                config = root / 'c/herdr/config.toml'
                config.parent.mkdir(parents=True)
                config.write_bytes(b'baseline')
                sessions = []
                for pid in (1, 2):
                    folder = root / str(pid)
                    folder.mkdir(mode=0o700)
                    sockets = [(pid, 1), (pid, 2)]
                    sessions.append(SimpleNamespace(root=root, process=SimpleNamespace(pid=pid),
                                                    paths=[folder / 'api', folder / 'client'], sockets=sockets,
                                                    socket_identities=lambda sockets=sockets: sockets,
                                                    rpc=lambda method: {'type': 'plugin_list', 'plugins': []}))
                a, b = sessions
                spaces = {'w2': (7, 'survive'), 'w10': (None, 'survive')}
                panes = {'p2': ('w2', 'term2', 'tab2', 'survive'), 'p10': ('w10', 'term10', 'tab10', 'survive')}
                bs, bp = {'w2': (7, 'survive')}, {'p2': panes['p2']}
                views = {1: {}, 2: {}}
                fixtures = iter(((spaces, panes, 'w2'), (bs, bp, 'w2')))

                def fixture(session, count, fixtures=fixtures, views=views):
                    ws, ps, pinned = next(fixtures)
                    self.assertEqual(len(ws), count)
                    views[session.process.pid] = reset.expected(ws, ps, pinned)
                    return ws, ps, pinned

                calls = []

                def invoke(session, binary, deadline, a=a, calls=calls, fault=fault, views=views,
                           panes=panes, config=config):
                    self.assertIs(session, a)
                    self.assertEqual(binary, BINARY)
                    self.assertGreater(deadline, reset.time.monotonic())
                    i = len(calls)
                    calls.append(i)
                    if fault == 'interrupt':
                        raise go.bench.CheckError('interrupted')
                    if i == 1:
                        views[1] = reset.expected({'w2': (10, 'survive'), 'w10': (1, 'survive')}, panes)
                    if i == 2 and fault == 'reroll':
                        views[1] = reset.expected({'w2': (28, 'survive'), 'w10': (19, 'survive')}, panes)
                    if fault == 'b-drift':
                        views[2] = {}
                    if fault == 'toml-drift':
                        config.write_bytes(b'changed')
                    result = ('badges: Reset cancelled; no metadata written', 'Reset complete.',
                              'Reset complete: no changes needed.')[i]
                    if i == 2 and fault == 'reroll':
                        result = 'Reset complete.'
                    stderr = (f'Reset target: {json.dumps(str(a.paths[0]))}\n'
                              f'Workspace roots: 2; pinned: {int(i < 2)}\n'
                              'Allocation: random (manual CLI)\n'
                              'All pins in this session will be removed. Type RESET to continue:\n'
                              f'{result}\n').encode()
                    return (2 if fault == 'code' else int(i == 0), b'x' if fault == 'stdout' else b'',
                            b'x' if fault == 'stderr' else stderr)

                with (patch.object(reset, 'fixture', side_effect=fixture),
                      patch.object(go.bench, 'snapshot', side_effect=lambda s, views=views: views[s.process.pid]),
                      patch.object(go, 'refresh_view', side_effect=lambda v: v),
                      patch.object(reset, 'invoke', side_effect=invoke), contextlib.redirect_stdout(io.StringIO())):
                    if fault in ('ok', 'reroll'):
                        reset.exercise(a, b, BINARY, reset.time.monotonic() + 10)
                        self.assertEqual(calls, [0, 1, 2])
                    else:
                        with self.assertRaises(go.bench.CheckError):
                            reset.exercise(a, b, BINARY, reset.time.monotonic() + 10)
                        self.assertEqual(calls, [0])

    def test_interrupt_and_cleanup_uncertainty(self):
        for uncertain, pty in ((False, False), (True, False), (False, True)):
            with self.subTest(uncertain=uncertain, pty=pty), tempfile.TemporaryDirectory() as tmp:
                root = Path(tmp).resolve()
                a = SimpleNamespace(ready=lambda: None, process=SimpleNamespace(pid=42), retain_profile=uncertain)
                b = SimpleNamespace(ready=lambda: None)
                out = io.StringIO()
                with (contextlib.ExitStack() as stack, contextlib.redirect_stdout(out)):
                    replacements = (
                        (go.platform, 'system', 'Darwin'), (go.platform, 'machine', 'arm64'),
                        (go.os, 'isatty', True), (go.os, 'getpgid', 42), (go.os, 'getsid', 42),
                        (go.os, 'getpgrp', 41), (go.tempfile, 'mkdtemp', str(root)),
                        (go.os, 'uname', SimpleNamespace(sysname='Darwin', machine='arm64')),
                    )
                    for owner, attr, result in replacements:
                        stack.enter_context(patch.object(owner, attr, return_value=result))
                    preflight = stack.enter_context(patch.object(go.bench, 'preflight', return_value='0.9.6'))
                    stack.enter_context(patch.object(go, 'executable', side_effect=lambda path: path))
                    inherited = {'HERDR_SOCKET_PATH': '/live', 'HOME': '/live', 'LC_ALL': 'hostile'} if pty else {}
                    stack.enter_context(patch.dict(go.os.environ, {'TERM_PROGRAM': 'ghostty', **inherited}, clear=True))
                    child = stack.enter_context(patch.object(go.subprocess, 'run', return_value=SimpleNamespace(
                        stdout=b'herdr 0.9.5\n', returncode=0)))
                    sessions = stack.enter_context(patch.object(go.bench, 'Session', side_effect=[a, b]))
                    stack.enter_context(patch.object(reset, 'exercise', side_effect=go.bench.CheckError('interrupt')))
                    stop = stack.enter_context(patch.object(go, 'stop_pair'))
                    cleanup = stack.enter_context(patch.object(go, 'cleanup'))
                    self.assertEqual(go.run(BINARY, BINARY, 'reset', pty=pty), 1)
                    preflight.assert_called_once()
                    self.assertEqual([c.args[4] for c in sessions.call_args_list], ['0.9.6', '0.9.6'])
                    if pty:
                        self.assertEqual(len(child.call_args_list), 1)
                        self.assertEqual(len(sessions.call_args_list), 2)
                        for env in [child.call_args.kwargs['env'], preflight.call_args.args[1],
                                    *(c.args[2] for c in sessions.call_args_list)]:
                            self.assertFalse(set(env) & {'HERDR_SOCKET_PATH', 'TERM_PROGRAM'})
                            self.assertEqual((env['LC_ALL'], env['TERM']), ('C', 'xterm-256color'))
                            self.assertEqual(env['HOME'], str(root / 'h'))
                            self.assertEqual((root / 'h').stat().st_mode & 0o777, 0o700)
                stop.assert_called_once_with(a, b)
                if uncertain:
                    cleanup.assert_not_called()
                    self.assertIn('FAIL cleanup:cleanup-unconfirmed', out.getvalue())
                else:
                    cleanup.assert_called_once()
                    self.assertIn('PASS cleanup', out.getvalue())

    def test_pty_eperm_preflight_refuses_before_server_or_input(self):
        with tempfile.TemporaryDirectory() as tmp, contextlib.ExitStack() as stack:
            out = stack.enter_context(contextlib.redirect_stdout(io.StringIO()))
            root = Path(tmp).resolve() / 'profile'
            root.mkdir(mode=0o700)
            stack.enter_context(patch.object(go.tempfile, 'mkdtemp', return_value=str(root)))
            stack.enter_context(patch.object(go.os, 'uname', return_value=SimpleNamespace(
                sysname='Darwin', machine='arm64')))
            stack.enter_context(patch.object(go, 'executable', side_effect=lambda path: path))
            stack.enter_context(patch.dict(os.environ, {'HERDR_SOCKET_PATH': '/live'}, clear=True))
            child = stack.enter_context(patch.object(go.subprocess, 'run', return_value=SimpleNamespace(
                stdout=b'herdr 0.9.5\n', returncode=0)))
            spawn = stack.enter_context(patch.object(go.subprocess, 'Popen'))
            pty = stack.enter_context(patch.object(os, 'openpty', side_effect=PermissionError(errno.EPERM, 'fake')))
            write = stack.enter_context(patch.object(os, 'write'))
            session = stack.enter_context(patch.object(go.bench, 'Session'))
            self.assertEqual(go.run(BINARY, BINARY, 'reset', pty=True), 1)
            self.assertEqual([call.args[0][1] for call in child.call_args_list], ['build', '--version'])
            self.assertNotIn('HERDR_SOCKET_PATH', child.call_args.kwargs['env'])
            pty.assert_called_once_with()
            spawn.assert_not_called()
            write.assert_not_called()
            session.assert_not_called()
            self.assertIn('FAIL server-preflight:', out.getvalue())
            self.assertIn('PASS cleanup', out.getvalue())
            self.assertFalse(root.exists())

    def test_wrong_environment_does_not_create_temp(self):
        with (patch.object(go.os, 'isatty', return_value=False),
              patch.object(go.tempfile, 'mkdtemp') as temp, contextlib.redirect_stdout(io.StringIO())):
            self.assertEqual(go.run(BINARY, BINARY, 'reset'), 1)
        temp.assert_not_called()


class CycleTests(unittest.TestCase):
    def test_gate_parent_event_and_exact_exec(self):
        from check_uninstall import read

        for fault in ('ok', 'parent', 'group', 'event', 'target', 'release', 'timeout'):
            with (self.subTest(fault=fault), tempfile.TemporaryDirectory(dir='/tmp') as tmp,
                  socket.socket(socket.AF_UNIX) as api):
                folder = Path(tmp).resolve()
                path = folder / 'api'
                api.bind(str(path))
                info = path.stat()
                binary = folder / 'badges'
                binary.touch()
                (folder / 'grant').write_text(json.dumps({'pid': 101, 'socket': str(path), 'plugin': go.PLUGIN,
                                                              'identity': [info.st_dev, info.st_ino], 'workspace': 'w', 'role': 'old', 'deadline': 0 if fault == 'timeout' else 20}))
                (folder / 'old.release').write_text('43' if fault == 'release' else '42')
                env = {'HERDR_SOCKET_PATH': str(path), 'HERDR_PLUGIN_ID': go.PLUGIN,
                       'HERDR_PLUGIN_EVENT': 'pane.moved' if fault == 'event' else cycle.EVENT,
                       'HERDR_PLUGIN_CONTEXT_JSON': json.dumps({'invocation_source': 'api', 'correlation_id': cycle.EVENT,
                                                                    'workspace_id': 'other' if fault == 'target' else 'w'}),
                       'HERDR_PLUGIN_EVENT_JSON': json.dumps({'event': 'pane_created', 'data': {'type': 'pane_created',
                           'pane': {'workspace_id': 'w', 'pane_id': 'p', 'tab_id': 't', 'terminal_id': 'tty'}}})}
                with (patch.dict(cycle.os.environ, env, clear=True), patch.object(cycle.os, 'getpid', return_value=42),
                      patch.object(cycle.os, 'getppid', return_value=102 if fault == 'parent' else 101),
                      patch.object(cycle.os, 'getpgrp', return_value=102 if fault == 'group' else 101),
                      patch.object(cycle.os, 'getsid', return_value=101),
                      patch.object(cycle.signal, 'signal'), patch.object(cycle.signal, 'alarm'),
                      patch.object(cycle.signal, 'pthread_sigmask'), patch.object(cycle.time, 'monotonic', return_value=10),
                      patch.object(cycle.os, 'execve', side_effect=SystemExit) as execute):
                    with self.assertRaises(SystemExit if fault == 'ok' else ValueError):
                        cycle.gate(folder)
                    if fault == 'ok':
                        execute.assert_called_once_with(binary, [str(binary)], cycle.os.environ)
                        self.assertEqual(read(folder, 'old.enter'), [42, 'p', 't', 'tty'])
                        self.assertFalse((folder / 'old.stage').exists())
                    else:
                        execute.assert_not_called()

    def test_pair_cleanup_attempts_both_even_after_partial_start(self):
        a, b = [SimpleNamespace(process=SimpleNamespace(pid=pid)) for pid in (101, 102)]
        with (patch.object(go, 'stop', side_effect=[go.StandError('not-ready'), None]) as stop,
              patch.object(a.process, 'poll', create=True, return_value=None),
              patch.object(a.process, 'kill', create=True) as kill,
              patch.object(a.process, 'wait', create=True), patch.object(go, 'wait_group') as group):
            with self.assertRaisesRegex(go.StandError, 'cleanup-pair'):
                go.stop_pair(a, b)
            self.assertEqual([call.args for call in stop.call_args_list], [(a,), (b,)])
            kill.assert_called_once_with()
            group.assert_called_once_with(101, seconds=6)


def row(event='pane.created', status='succeeded', code: int | None = 0):
    return event, status, code, [str(BINARY)], 'ok'


class LogTests(unittest.TestCase):
    def settle(self, observations, *, match=True, events=('pane.created',), seconds=2, burst=False):
        output = io.StringIO()
        tick = iter(i / 10 for i in range(100))
        with (patch.object(go, 'logs', side_effect=observations),
              patch.object(go.bench, 'snapshot', return_value={}),
              patch.object(go.time, 'monotonic', side_effect=lambda: next(tick)),
              patch.object(go.time, 'sleep'), contextlib.redirect_stdout(output)):
            try:
                go.settle(None, {}, 'mock', events, BINARY, lambda _: match, seconds, burst=burst)
            finally:
                self.output = output.getvalue()

    def test_exact_argv_and_readback(self):
        self.settle([{'1': row()}] * 10)
        for entry, match, tag in ((row(), False, 'hook-readback'),
                                  ((*row()[:3], ['/other'], 'ok'), True, 'hook-command-mismatch')):
            with self.assertRaisesRegex(go.StandError, tag):
                self.settle([{'1': entry}] * 10, match=match)

    def test_extra_missing_and_failed(self):
        for entries, tag in (({'1': row(), '2': row()}, 'hook-extra-invocation'),
                             ({}, 'hook-timeout'),
                             ({'1': row(status='failed', code=1)}, 'hook-failed')):
            with self.assertRaisesRegex(go.StandError, tag):
                self.settle([entries] * 25)
        self.assertIn('readback=match', self.output)

    def test_overlap_only_in_one_snapshot(self):
        events = go.CREATE
        final = {'1': row(events[0]), '2': row(events[1])}
        run = {key: row(value[0], 'running', None) for key, value in final.items()}
        self.settle([run] + [final] * 15, events=events, burst=True, seconds=2)
        self.assertIn('overlap=observed', self.output)
        self.settle([{'1': run['1']}, {'1': final['1'], '2': run['2']}] + [final] * 15,
                    events=events, burst=True, seconds=2)
        self.assertIn('overlap=not-observed', self.output)


class Session:
    def __init__(self, root):
        self.root, self.name = root, 'fixture'
        self.paths = [root / 'c/herdr/sessions/fixture' / name for name in ('api', 'client')]
        self.sockets, self.process = [1, 2], SimpleNamespace(pid=101)
        self.spaces, self.panes = [], []
        self.child = None
        self.mark = True
        self.slots = {}

    def pair(self, label):
        wid = f'w{len(self.spaces) + 1}'
        w = {'workspace_id': wid, 'label': label, 'pane_count': 0, 'tokens': {}}
        self.spaces.append(w)
        self.slots[wid] = 1 + 9 * (len(self.spaces) - 1)
        return {'workspace': w, 'root_pane': self.pane(wid)}

    def pane(self, wid):
        number = len(self.panes) + 1
        p = {'workspace_id': wid, 'pane_id': f'p{number}', 'tab_id': wid + ':t1',
             'terminal_id': f'terminal-{number}', 'tokens': {}}
        self.panes.append(p)
        next(w for w in self.spaces if w['workspace_id'] == wid)['pane_count'] += 1
        return p

    def rpc(self, method, params):
        if method == 'workspace.create':
            return {'type': 'workspace_created', **self.pair(params['label'])}
        if method == 'pane.split':
            owner = next(p['workspace_id'] for p in self.panes if p['pane_id'] == params['target_pane_id'])
            return {'type': 'pane_info', 'pane': self.pane(owner)}
        if method == 'pane.move':
            moved = next(p for p in self.panes if p['pane_id'] == params['pane_id'])
            self.panes.remove(moved)
            next(w for w in self.spaces if w['workspace_id'] == moved['workspace_id'])['pane_count'] -= 1
            tab = params['destination']['tab_id']
            owner = next(p['workspace_id'] for p in self.panes if p['tab_id'] == tab)
            pane = self.pane(owner)
            pane.update(pane_id='moved', terminal_id=moved['terminal_id'], tokens=moved['tokens'])
            return {'type': 'pane_move', 'move_result': {'changed': True, 'previous_pane_id': moved['pane_id'], 'pane': pane}}
        kind = method.split('.')[0]
        assert method == f'{kind}.report_metadata' and set(params['tokens']) == {go.CONTROL}
        ident = kind + '_id'
        rows = self.spaces if kind == 'workspace' else self.panes
        next(r for r in rows if r[ident] == params[ident])['tokens'].update(params['tokens'])
        return {'type': 'ok'}

    def snapshot(self) -> dict[str, Any]:
        data = copy.deepcopy({'workspaces': self.spaces, 'panes': self.panes})
        if self.mark:
            for w in data['workspaces']:
                wid = w['workspace_id']
                if wid != self.child:
                    slot = self.slots[wid]
                    w['tokens'].update(wsb_state=f'{slot}:auto', **go.graphical_marker(slot))
            for p in data['panes']:
                slot = self.slots[p['workspace_id']]
                p['tokens'].update(go.graphical_marker(slot))
        return data

    def launch(self):
        self.process, self.sockets = SimpleNamespace(pid=102), [3, 4]
        self.mark = True

    def ready(self):
        pass


class ScenarioTests(unittest.TestCase):
    def setUp(self):
        temp = tempfile.TemporaryDirectory()
        self.addCleanup(temp.cleanup)
        self.s = Session(Path(temp.name).resolve())
        self.bad_phase = ''
        self.phases = []
        for p in (patch.object(go, 'logs', return_value={}),
                  patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
                  patch.object(go, 'settle', side_effect=self.settle)):
            p.start()
            self.addCleanup(p.stop)

    def settle(self, s, before, phase, events, binary, check, **kwargs):
        self.phases.append((phase, events))
        data = s.snapshot()
        if phase == self.bad_phase == 'startup':
            data['workspaces'][0]['label'] = 'false-restore'
        if phase == self.bad_phase == 'linked':
            data['panes'][-1]['tokens'] = {'wsb_02': '■'}
        if phase == self.bad_phase == 'burst':
            data['workspaces'][0]['tokens'].pop(go.CONTROL)
        go.require(check(data), 'mock-readback')
        return before

    def startup(self):
        s = self.s
        s.mark = False
        config = s.root / 'c/herdr'
        for path in (s.paths[0].parent, config / 'plugins/config' / go.PLUGIN,
                     s.root / 's/herdr/plugins' / go.PLUGIN,
                     *(s.root / d for d in ('h', 'd', 'k', 'r', 't', 'probe'))):
            path.mkdir(parents=True, mode=0o700)
        binary = s.root / 'probe/badges'
        for path, text in ((binary, ''), (binary.with_name('herdr-plugin.toml'), go.manifest(binary, 'startup')),
                           (config / 'config.toml', ''), (config / 'plugins.json', json.dumps([]))):
            path.write_text(text, encoding='utf-8')
        with (patch.object(go, 'stop', side_effect=lambda s: (s.paths[0].parent / 'session.json').write_text('{}')),
              patch.object(go.os, 'getpgid', side_effect=lambda pid: pid),
              patch.object(go.os, 'getsid', side_effect=lambda pid: pid), patch.object(go.os, 'getpgrp', return_value=99)):
            go.exercise_startup(s, binary)

    def linked(self):
        def link(s, primary, verify, label):
            reply = s.pair(label)
            child, pid = reply['workspace']['workspace_id'], reply['root_pane']['pane_id']
            s.child = child
            s.slots[child] = 1
            for w in s.spaces:
                if w['workspace_id'] in (primary, child):
                    w['worktree'] = {'repo_key': 'fixture', 'is_linked_worktree': w['workspace_id'] == child}
            return (child, pid), s.root / label

        with patch.object(go, 'git_fixture', return_value=(self.s.root, None)), patch.object(go, 'linked', link):
            go.exercise_linked(self.s, BINARY)

    def test_startup(self):
        self.startup()
        self.assertEqual(self.phases, [('startup', ('startup',))])

    def test_false_restore(self):
        self.bad_phase = 'startup'
        with self.assertRaisesRegex(go.StandError, 'mock-readback'):
            self.startup()

    def test_linked(self):
        self.linked()
        self.assertEqual(self.phases[-1], ('linked', (*go.CREATE, 'worktree.created')))

    def test_wrong_inheritance(self):
        self.bad_phase = 'linked'
        with self.assertRaisesRegex(go.StandError, 'mock-readback'):
            self.linked()

    def test_smoke(self):
        go.exercise(self.s, BINARY)
        self.assertEqual(self.phases, [('create-1', go.CREATE), ('create-2', go.CREATE),
                                       ('split', ('pane.created',)), ('move', ('pane.moved',))])

    def test_burst(self):
        go.exercise_burst(self.s, BINARY)
        self.assertEqual(self.phases[-3:], [('repeat-1', ('pane.created',)), ('repeat-2', ('pane.created',)),
                                           ('burst', go.CREATE * 2)])

    def test_control_loss(self):
        self.bad_phase = 'burst'
        with self.assertRaisesRegex(go.StandError, 'mock-readback'):
            go.exercise_burst(self.s, BINARY)

    def test_cleanup_retains_if_unconfirmed(self):
        root = self.s.root
        initial = go.bench.identity(root.lstat())
        with (patch.object(go, 'stop', side_effect=go.StandError('cleanup-stop')),
              self.assertRaisesRegex(go.StandError, 'cleanup-stop')):
            go.cleanup(root, initial, self.s)
        self.assertTrue(root.is_dir())
        with patch.object(go, 'stop') as stop:
            go.cleanup(root, initial, self.s)
        stop.assert_called_once_with(self.s)
        self.assertFalse(root.exists())


class RefreshSession(Session):
    def __init__(self, mode):
        super().__init__(Path('/private/probe'))
        self.mode = mode
        self.mark = False
        self.journal = []
        self.actions = 0

    def record(self, **fields):
        entry: dict[str, Any] = {'log_id': str(len(self.journal) + 1), 'plugin_id': go.PLUGIN,
                                 'status': 'succeeded', 'exit_code': 0, 'command': [str(BINARY)]}
        entry.update(fields)
        self.journal.append(entry)
        return entry

    def rpc(self, method, params):
        if method == 'plugin.log.list':
            assert params == {'plugin_id': go.PLUGIN, 'limit': 20}
            return {'type': 'plugin_log_list', 'logs': copy.deepcopy(self.journal)}
        if method == 'plugin.action.invoke':
            assert params == {'plugin_id': go.PLUGIN, 'action_id': 'refresh'}
            self.actions += 1
            row = self.record(action_id='refresh', command=[str(BINARY), 'refresh'])
            reply = dict(row, status='running', exit_code=None)
            if self.mode == 'wrong-id':
                row['log_id'] = 'wrong'
            elif self.mode == 'wrong-argv':
                row['command'] = [str(BINARY)]
            elif self.mode == 'wrong-status':
                row['exit_code'] = False
            elif self.mode == 'extra-log':
                self.record(event='pane.created')
            elif self.mode == 'timeout':
                row.update(status='running', exit_code=None)
            if self.mode != 'no-action-write' and not (self.mode == 'no-recovery-write' and self.actions >= 3):
                self.mark = True
            if self.mode == 'lost-control' and self.actions == 3:
                self.panes[0]['tokens'].pop(go.CONTROL)
            return {'type': 'plugin_action_invoked', 'log': reply}
        reply = super().rpc(method, params)
        if method == 'workspace.create' and self.actions:
            for event in go.CREATE:
                row = self.record(event=event)
                if self.mode != 'auto':
                    row.update(status='failed', exit_code=1, stderr='badges: unresolved assignment, '
                               'projection, role or token capacity; skipped disputed data\n')
                if self.mode == 'wrong-hook-status':
                    row.update(exit_code=2)
            if self.mode == 'conflict':
                self.spaces[-1]['tokens']['wsb_03'] = 'conflict'
            if self.mode == 'empty-success':
                for row in self.journal[-2:]:
                    row.update(status='succeeded', exit_code=0)
        return reply

    def snapshot(self):
        data = super().snapshot()
        if 0 < self.actions < 3 and self.mode != 'auto':
            for row in [*data['workspaces'][1:], *data['panes'][1:]]:
                row['tokens'] = {k: v for k, v in row['tokens'].items() if not k.startswith('wsb_') or v == 'conflict'}
        if self.mode == 'no-recovery-write' and self.actions >= 3:
            for row in [*data['workspaces'][1:], *data['panes'][1:]]:
                row['tokens'] = {}
        return dict(data, version='0.9.5', protocol=22,
                    tabs=[{k: p[k] for k in ('tab_id', 'workspace_id')} for p in data['panes']])


class RefreshTests(unittest.TestCase):
    def test_readback_rejects_repeated_shape(self):
        spaces = {'a': (None, None), 'b': (None, None)}
        view = go.refresh_expected({'a': (1, None), 'b': (2, None)}, {})
        self.assertFalse(go.learn_refresh(view, spaces, {}, spaces))
        self.assertEqual(spaces, {'a': (None, None), 'b': (None, None)})

    def exercise(self, mode):
        self.session = RefreshSession(mode)
        tick = iter(i / 10 for i in range(500))
        self.output = io.StringIO()
        with (patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
              patch.object(go.time, 'monotonic', side_effect=lambda: next(tick)),
              patch.object(go.time, 'sleep'), contextlib.redirect_stdout(self.output)):
            fixture = go.prepare_refresh(self.session)
            go.exercise_refresh(self.session, BINARY, fixture)

    def test_manifest(self):
        manifest = tomllib.loads(go.manifest(BINARY, 'refresh'))
        self.assertNotIn('startup', manifest)
        self.assertEqual(manifest['events'], [{'on': e, 'command': [str(BINARY)]} for e in go.CREATE])
        self.assertEqual(manifest['actions'], [{'id': 'refresh', 'title': 'Refresh', 'command': [str(BINARY), 'refresh']}])
        for scenario in ('startup', 'linked', 'smoke', 'burst'):
            self.assertNotIn('actions', tomllib.loads(go.manifest(BINARY, scenario)))

    def test_recovery(self):
        self.exercise('recover')
        self.assertEqual(self.session.actions, 4)
        self.assertIn('failed-plan-unresolved=4', self.output.getvalue())
        self.assertIn('PASS refresh recovery:', self.output.getvalue())

    def test_self_convergence(self):
        self.exercise('auto')
        self.assertEqual(self.session.actions, 2)
        self.assertIn('SKIP refresh recovery:', self.output.getvalue())
        self.assertNotIn('PASS refresh recovery:', self.output.getvalue())

    def test_fail_closed(self):
        for mode, tag, actions in (
            ('wrong-id', 'refresh-log-kind', 1), ('wrong-argv', 'refresh-log-argv', 1),
            ('wrong-status', 'refresh-log-status', 1), ('extra-log', 'refresh-log-kind', 1),
            ('timeout', 'refresh-phase-timeout', 1), ('no-action-write', 'refresh-action-readback', 1),
            ('wrong-hook-status', 'refresh-log-status', 2), ('conflict', 'refresh-burst-unsafe-recovery', 2),
            ('empty-success', 'refresh-burst-unexpected-readback', 2),
            ('lost-control', 'refresh-action-readback', 3), ('no-recovery-write', 'refresh-action-readback', 3),
        ):
            with self.subTest(mode=mode):
                with self.assertRaisesRegex(go.StandError, tag):
                    self.exercise(mode)
                self.assertEqual(self.session.actions, actions)
                self.assertNotIn('PASS refresh recovery:', self.output.getvalue())


class ClearSession(RefreshSession):
    def rpc(self, method, params):
        if method != 'plugin.action.invoke' or params['action_id'] != 'clear':
            return super().rpc(method, params)
        assert params == {'plugin_id': go.PLUGIN, 'action_id': 'clear'}
        self.actions += 1
        row = self.record(action_id='clear', command=[str(BINARY), 'clear'])
        reply = dict(row, status='running', exit_code=None)
        if self.mode == 'clear-failed':
            row.update(status='failed', exit_code=1)
        elif self.mode == 'wrong-clear-log':
            row.update(action_id='refresh')
        return {'type': 'plugin_action_invoked', 'log': reply}

    def snapshot(self):
        data = super().snapshot()
        if self.actions in (2, 3) and self.mode != 'no-clear':
            for row in [*data['workspaces'], *data['panes']]:
                row['tokens'].pop('wsb_01', None)
            if self.mode == 'lost-state':
                data['workspaces'][0]['tokens'].pop('wsb_state')
            if self.mode == 'lost-clear-control':
                data['panes'][0]['tokens'].pop(go.CONTROL)
        return data


class ClearTests(unittest.TestCase):
    def test_manifest(self):
        manifest = tomllib.loads(go.manifest(BINARY, 'clear'))
        self.assertNotIn('startup', manifest)
        self.assertNotIn('events', manifest)
        self.assertEqual([(a['id'], a['command']) for a in manifest['actions']],
                         [(name, [str(BINARY), name]) for name in ('refresh', 'clear')])

    def exercise(self, mode):
        session = ClearSession(mode)
        tick = iter(i / 10 for i in range(500))
        with (patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
              patch.object(go.time, 'monotonic', side_effect=lambda: next(tick)),
              patch.object(go.time, 'sleep'), contextlib.redirect_stdout(io.StringIO())):
            go.exercise_clear(session, BINARY, go.prepare_refresh(session))
        return [row['action_id'] for row in session.journal]

    def test_cycle(self):
        self.assertEqual(self.exercise('ok'), ['refresh', 'clear', 'clear', 'refresh'])

    def test_failures(self):
        for mode, tag in (('clear-failed', 'refresh-log-status'), ('wrong-clear-log', 'refresh-log-kind'),
                          ('lost-state', 'refresh-action-readback'), ('lost-clear-control', 'refresh-action-readback'),
                          ('no-clear', 'refresh-action-readback')):
            with self.subTest(mode=mode), self.assertRaisesRegex(go.StandError, tag):
                self.exercise(mode)


class ClearCLISession(RefreshSession):
    def __init__(self, mode, root):
        super().__init__('ok')
        self.mode, self.root = mode, root
        self.paths = [root / 'api', root / 'client']
        self.env = {'HOME': str(root), 'PATH': '/usr/bin:/bin',
                    'HERDR_PLUGIN_STATE_DIR': 'discard', 'HERDR_SESSION': 'discard'}
        self.cleared, self.cli_calls, self.registered = 0, [], True
        registry = root / 'c/herdr/plugins.json'
        registry.parent.mkdir(parents=True)
        registry.write_text('[{"plugin_id":"wsb-go-check"}]')
        registry.chmod(0o600)

    def socket_identities(self):
        return [9, 9] if self.mode == 'endpoint' and self.cli_calls else self.sockets

    def rpc(self, method, params=None):
        if method == 'plugin.unlink':
            assert params == {'plugin_id': go.PLUGIN}
            self.registered = False
            if self.mode != 'disk-registry':
                (self.root / 'c/herdr/plugins.json').write_text('[]')
            return {'type': 'plugin_unlinked', 'plugin_id': go.PLUGIN,
                    'removed': self.mode != 'unlink-failed'}
        if method == 'plugin.list':
            return {'type': 'plugin_list', 'plugins': [{}] if self.mode == 'server-registry' else []}
        result = super().rpc(method, params)
        if method == 'plugin.action.invoke':
            self.cleared = 0
        return result

    def cli(self, argv, **kw):
        assert argv[:2] == [str(BINARY), 'clear'] and argv[2:] in ([], ['--all'])
        assert {k: v for k, v in kw['env'].items() if k.startswith('HERDR_')} == {
            'HERDR_SOCKET_PATH': str(self.paths[0])}
        assert kw['stdin'] == go.subprocess.DEVNULL and kw['capture_output'] is True and kw['timeout'] == 6
        self.cli_calls.append(argv[2:])
        if self.mode == 'timeout-cli':
            raise go.subprocess.TimeoutExpired(argv, 6)
        self.cleared = 2 if argv[2:] else 1
        if self.mode == 'no-all' and argv[2:]:
            self.cleared = 1
        if self.mode == 'no-clear':
            self.cleared = 0
        return SimpleNamespace(returncode=1 if self.mode == 'exit' else False if self.mode == 'bool-exit' else 0,
                               stdout=b'private', stderr=b'private')

    def snapshot(self):
        data = super().snapshot()
        for row in [*data['workspaces'], *data['panes']]:
            if self.cleared:
                row['tokens'].pop('wsb_01', None)
            if self.cleared == 2 or self.mode == 'lost-state-cli' and self.cli_calls:
                row['tokens'].pop('wsb_state', None)
        if self.mode == 'lost-control-cli' and self.cli_calls:
            data['panes'][0]['tokens'].pop(go.CONTROL)
        if self.mode == 'unlink-cleared' and not self.registered:
            data['workspaces'][0]['tokens'] = {}
        return data


class CycleSession(ClearCLISession):
    def __init__(self, mode, root, pid):
        RefreshSession.__init__(self, 'ok')
        self.mode, self.root, self.enabled, self.cleared = mode, root, True, 0
        self.paths = [root / f'{pid}-{kind}' for kind in ('api', 'client')]
        self.sockets, self.process = [(1, pid), (2, pid)], SimpleNamespace(pid=pid)
        self.env, self.cli_calls, self.command = {}, [], []

    def rpc(self, method, params=None):
        registry = self.root / 'c/herdr/plugins.json'
        if method == 'plugin.list':
            return {'type': 'plugin_list', 'plugins': json.loads(registry.read_text())}
        if method in ('plugin.enable', 'plugin.disable'):
            self.enabled = method == 'plugin.enable'
            entry = {'plugin_id': go.PLUGIN, 'enabled': self.enabled}
            registry.write_text(json.dumps([entry]))
            return {'type': method.replace('.', '_') + 'd', 'plugin': entry}
        if method == 'plugin.action.invoke':
            assert params is not None
            name = params['action_id']
            if not (self.mode == 'no-refresh' and self.actions == 4):
                self.cleared = int(name == 'clear')
            self.actions += 1
            row = self.record(action_id=name, command=[str(self.root / 'probe/badges'), name])
            return {'type': 'plugin_action_invoked', 'log': dict(row, status='running', exit_code=None)}
        reply = RefreshSession.rpc(self, method, params)
        if method == 'pane.split' and self.enabled:
            folder = self.root / 'probe'
            role = json.loads((folder / 'grant').read_text())['role']
            pane: Any = go.bench.result_payload(reply, 'pane_info', 'pane')
            if self.mode != 'timeout':
                (folder / f'{role}.enter').write_text(json.dumps([301 if role == 'old' else 302,
                    *[pane[k] for k in ('pane_id', 'tab_id', 'terminal_id')]]))
            self.record(event='pane.moved' if self.mode == 'bad-log' else cycle.EVENT,
                        command=self.command, status='running', exit_code=None, started_unix_ms=1000)
        return reply

    def snapshot(self):
        data = Session.snapshot(self)
        for row in [*data['workspaces'], *data['panes']]:
            tokens = row['tokens']
            if self.actions:
                if 'pane_id' not in row and self.cleared != 2:
                    tokens['wsb_state'] = '1:auto'
                if not self.cleared and (row.get('pane_id', 'p1') == 'p1' or not self.enabled or self.actions == 5
                                         or self.mode == 'premature'):
                    tokens['wsb_01'] = '■'
        return dict(data, version='0.9.5', protocol=22, tabs=[{'tab_id': 'w1:t1', 'workspace_id': 'w1'}])


class CycleDriverTests(unittest.TestCase):
    def exercise(self, mode):
        import check_uninstall

        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            a, b = CycleSession(mode, root, 101), CycleSession('ok', root, 102)
            binary = root / 'probe/badges'
            binary.parent.mkdir()
            registry = root / 'c/herdr/plugins.json'
            registry.parent.mkdir(parents=True)

            def register(session, executable, *, manifest_text):
                self.assertIs(session, a)
                self.assertEqual(binary, executable)
                data = tomllib.loads(manifest_text)
                self.assertNotIn('startup', data)
                self.assertEqual([x['on'] for x in data['events']], [cycle.EVENT])
                a.command = data['events'][0]['command']
                self.assertEqual([x['command'] for x in data['actions']],
                                 [[str(binary), name] for name in ('refresh', 'clear')])
                registry.write_text(json.dumps([{'plugin_id': go.PLUGIN, 'enabled': True}]))

            def cli(argv, **kwargs):
                self.assertEqual(kwargs['env']['HERDR_SOCKET_PATH'], str(a.paths[0]))
                self.assertEqual(kwargs['cwd'], root)
                a.cleared = 2 if argv[-1] == '--all' or mode == 'lost-state' else 1
                if mode == 'lost-control':
                    a.panes[0]['tokens'].pop(go.CONTROL)
                if mode == 'b-write':
                    b.cleared = 1
                return SimpleNamespace(returncode=0)

            publish = check_uninstall.publish

            def release(folder, name, value):
                publish(folder, name, value)
                if name.endswith('.release'):
                    row = [r for r in a.journal if r.get('event')][0 if name.startswith('old') else 1]
                    row.update(status='succeeded', exit_code=0, finished_unix_ms=1000)
                    if mode != 'no-late':
                        a.cleared = 0

            tick = iter(i / 10 for i in range(1500))
            with (patch.object(go, 'register', side_effect=register), patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
                  patch.object(go.time, 'monotonic', side_effect=lambda: next(tick)), patch.object(go.time, 'time_ns', return_value=10**9),
                  patch.object(go.time, 'sleep'), patch.object(go.subprocess, 'run', side_effect=cli),
                  patch.object(cycle.os, 'getpgid', return_value=101), patch.object(cycle.os, 'getsid', return_value=101),
                  patch.object(check_uninstall, 'publish', side_effect=release), contextlib.redirect_stdout(io.StringIO())):
                cycle.exercise(a, b, binary)

    def test_cycle(self):
        self.exercise('ok')

    def test_fail_closed(self):
        for mode, reason in (('bad-log', 'cycle-hook-log'), ('premature', 'cycle-premature-write'),
                             ('no-late', 'cycle-late-readback'), ('no-refresh', 'refresh-action-readback'),
                             ('lost-state', 'clear-cli-readback'), ('lost-control', 'clear-cli-readback'),
                             ('b-write', 'cycle-b-changed'), ('timeout', 'probe phase timed out')):
            with self.subTest(mode=mode), self.assertRaisesRegex(go.bench.CheckError, reason):
                self.exercise(mode)


class ClearCLITests(unittest.TestCase):
    def test_manifest(self):
        manifest = tomllib.loads(go.manifest(BINARY, 'clear-cli'))
        self.assertNotIn('startup', manifest)
        self.assertNotIn('events', manifest)
        self.assertEqual([(a['id'], a['command']) for a in manifest['actions']],
                         [(name, [str(BINARY), name]) for name in ('refresh', 'clear')])

    def exercise(self, mode):
        with tempfile.TemporaryDirectory() as root:
            self.s = ClearCLISession(mode, Path(root).resolve())
            tick = iter(i / 10 for i in range(500))
            with (patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
                  patch.object(go.time, 'monotonic', side_effect=lambda: next(tick)),
                  patch.object(go.time, 'sleep'), patch.object(go.subprocess, 'run', side_effect=self.s.cli),
                  contextlib.redirect_stdout(io.StringIO())):
                go.exercise_clear_cli(self.s, BINARY, go.prepare_refresh(self.s))

    def test_cycle(self):
        self.exercise('ok')
        self.assertEqual(self.s.cli_calls, [[], ['--all'], ['--all'], ['--all']])
        self.assertEqual(self.s.actions, 3)
        self.assertFalse(self.s.registered)

    def test_failures(self):
        for mode, tag in (('exit', 'clear-cli-exit'), ('bool-exit', 'clear-cli-exit'),
                          ('lost-state-cli', 'clear-cli-readback'), ('lost-control-cli', 'clear-cli-readback'),
                          ('no-all', 'clear-cli-readback'), ('no-clear', 'clear-cli-readback'),
                          ('unlink-failed', 'clear-cli-unlink'), ('disk-registry', 'clear-cli-unlink-registry'),
                          ('server-registry', 'clear-cli-unlink-registry'), ('unlink-cleared', 'clear-cli-unlink-readback'),
                          ('endpoint', 'clear-cli-endpoint')):
            with self.subTest(mode=mode), self.assertRaisesRegex(go.StandError, tag):
                self.exercise(mode)
        with self.assertRaises(go.subprocess.TimeoutExpired):
            self.exercise('timeout-cli')


class DoctorTests(unittest.TestCase):
    def test_driver(self):
        manifest = tomllib.loads(go.manifest(BINARY, 'doctor'))
        self.assertNotIn('events', manifest)
        self.assertNotIn('startup', manifest)
        self.assertEqual([a['command'] for a in manifest['actions']],
                         [[str(BINARY), name] for name in ('refresh', 'doctor')])
        cfg = tomllib.loads(go.doctor_config(go.bench.CONFIG))
        self.assertEqual(len(cfg['ui']['sidebar']['agents']['rows_by_agent']['claude'][0]), 10)
        for fault, tag in ((None, ''), ('cli-leak', 'doctor-cli-report'), ('action-leak', 'doctor-action-report'),
                           ('action-status', 'refresh-log-status'), ('action-mutation', 'refresh-action-readback'),
                           ('file-mutation', 'doctor-cli-mutated')):
            with self.subTest(fault=fault), tempfile.TemporaryDirectory() as root:
                s = ClearCLISession('ok', Path(root).resolve())
                file = s.root / 'c/herdr/config.toml'
                file.write_text(go.doctor_config(go.bench.CONFIG), encoding='ascii')
                original_rpc = s.rpc

                def result(file=file):
                    code = int(file.read_bytes().count(b'$wsb_08') == 2)
                    return code, go.doctor_output(code), ('badges: Doctor reported findings or unchecked input\n' if code else '')

                def cli(argv, *, env, file=file, fault=fault, result=result, **kwargs):
                    self.assertEqual(argv, [str(BINARY), 'doctor'])
                    self.assertEqual({k for k in env if k.startswith('HERDR_')}, {'HERDR_SOCKET_PATH'})
                    code, stdout, stderr = result()
                    if fault == 'file-mutation':
                        file.write_text('mutated', encoding='ascii')
                    if fault == 'cli-leak':
                        stdout += 'private fixture'
                    return go.subprocess.CompletedProcess(argv, code, stdout.encode(), stderr.encode())

                def rpc(method, params=None, *, original_rpc=original_rpc, s=s, fault=fault, result=result):
                    if method != 'plugin.action.invoke' or not params or params.get('action_id') != 'doctor':
                        return original_rpc(method, params)
                    code, stdout, stderr = result()
                    row = s.record(action_id='doctor', command=[str(BINARY), 'doctor'])
                    reply = dict(row, status='running', exit_code=None)
                    row.update(status='failed' if code else 'succeeded', exit_code=code, stdout=stdout, stderr=stderr)
                    if fault == 'action-leak':
                        row['stdout'] += 'private fixture'
                    if fault == 'action-status':
                        row['exit_code'] = 7
                    if fault == 'action-mutation':
                        s.panes[0]['tokens'].pop(go.CONTROL)
                    return {'type': 'plugin_action_invoked', 'log': reply}

                tick = iter(i / 10 for i in range(500))
                with (patch.object(s, 'rpc', side_effect=rpc), patch.object(go.bench, 'snapshot', side_effect=lambda s: s.snapshot()),
                      patch.object(go.time, 'monotonic', side_effect=lambda tick=tick: next(tick)), patch.object(go.time, 'sleep'),
                      patch.object(go.subprocess, 'run', side_effect=cli), contextlib.redirect_stdout(io.StringIO()) as output):
                    fixture = go.prepare_refresh(s)
                    if tag:
                        with self.assertRaisesRegex(go.StandError, tag):
                            go.exercise_doctor(s, BINARY, fixture)
                        self.assertNotIn('PASS doctor', output.getvalue())
                    else:
                        go.exercise_doctor(s, BINARY, fixture)
                        self.assertIn('PASS doctor', output.getvalue())


if __name__ == '__main__':
    unittest.main()
