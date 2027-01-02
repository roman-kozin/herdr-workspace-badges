"""Offline Setup stand tests: fake streams, children and RPC; no PTY is opened."""

import errno
import os
import tempfile
import time
import unittest
from contextlib import redirect_stdout
from io import StringIO
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import check_setup as setup


def setUpModule():
    for module, name in ((os, 'openpty'), (setup.subprocess, 'Popen')):
        guard = patch.object(module, name, side_effect=AssertionError(f'unexpected offline {name}'))
        unittest.addModuleCleanup(guard.stop)
        guard.start()


class PromptTests(unittest.TestCase):
    def drain(self, chunks, *, prompt=b'full preview\n', queued=False, expire=False, expire_cli=False, tty=True, send=None):
        child = Mock()
        child.stdout.fileno.return_value = 10
        child.stderr.fileno.return_value = 11
        child.poll.return_value = None
        child.wait.return_value = 0
        selector = Mock()
        fds = {}
        selector.register.side_effect = lambda fd, _, idx: fds.update({fd: SimpleNamespace(fd=fd, data=idx)})
        selector.unregister.side_effect = fds.pop
        selector.get_map.side_effect = lambda: fds
        chunks = iter(chunks)
        buffered = (-1, b'')

        def select(timeout):
            nonlocal buffered
            if timeout:
                buffered = next(chunks)
                return [(fds[buffered[0]], 1)]
            return [(fds[11], 1)] if queued else []

        selector.select.side_effect = select
        now = time.monotonic()
        with (patch.object(setup.selectors, 'DefaultSelector') as factory,
              patch.object(setup.os, 'read', side_effect=lambda *_: buffered[1])):
            factory.return_value.__enter__.return_value = selector
            return setup.drain(child, tty, now - 1 if expire_cli else now + 5,
                               now - 1 if expire else now + 5, prompt=prompt, send=send)

    def test_fragmented_preview_sends_once(self):
        send = Mock()
        self.assertEqual(self.drain([(11, b'full '), (11, b'preview\n'), (11, b'done\n'),
                                     (11, b''), (10, b'')], send=send), (0, b'', b'full preview\ndone\n'))
        send.assert_called_once_with()

    def test_refusals_never_send(self):
        for fault, chunks in (
            ('prompt-mismatch', [(11, b'wrong')]),
            ('prompt-mismatch', [(11, b'full preview\nextra')]),
            ('prompt-eof', [(11, b'full '), (11, b'')]),
            ('unexpected-stdout', [(10, b'x')]),
            ('output-limit', [(11, b'x' * (setup.LIMIT + 1))]),
            ('prompt-timeout', []),
        ):
            send = Mock()
            with self.subTest(fault=fault), self.assertRaisesRegex(setup.driver.StandError, fault):
                self.drain(chunks, send=send, expire=not chunks)
            send.assert_not_called()

    def test_confirmation_does_not_ignore_queued_bytes(self):
        send = Mock()
        with self.assertRaisesRegex(setup.driver.StandError, 'prompt-mismatch'):
            self.drain([(11, b'full preview\n'), (11, b'queued'), (11, b'')], queued=True, send=send)
        send.assert_not_called()

    def test_cli_timeout_and_no_raw_streams(self):
        with self.assertRaisesRegex(setup.driver.StandError, 'cli-timeout'):
            self.drain([], expire_cli=True)
        self.assertEqual(setup.stream(b'config with secret path'), 'redacted(23 bytes)')

    def test_denial_and_spawn_failure_close_owned_descriptors(self):
        args = (['fake'], Path('/unused'), {}, time.monotonic() + 5, {})
        with (patch.object(setup.os, 'openpty', side_effect=OSError(errno.EPERM, 'private')),
              self.assertRaisesRegex(setup.Skip, 'private-pty-unavailable')):
            setup.invoke(*args, tty=True, label='fake')
        with (patch.object(setup.os, 'openpty', return_value=(70, 71)), patch.object(setup.os, 'close') as close,
              patch.object(setup.os, 'isatty', return_value=True), patch.object(setup.os, 'set_blocking'),
              patch.object(setup.subprocess, 'Popen', side_effect=OSError), self.assertRaises(OSError)):
            setup.invoke(*args, tty=True, label='fake')
        self.assertEqual([x.args for x in close.call_args_list], [(71,), (70,)])


class ReadbackTests(unittest.TestCase):
    def test_native_fixtures_and_exact_environment(self):
        cases = iter(((setup.SKELETON, (0, b'config: ok\n', b'')), (b'[broken\n', (1, b'private', b'')),
                      (None, (0, b'config: ok\n', b''))))

        def fake(argv, cwd, env, *_args, **_kwargs):
            data, answer = next(cases)
            self.assertEqual(argv, ['/fake/herdr', 'config', 'check'])
            self.assertEqual(tuple(env), ('HERDR_CONFIG_PATH',))
            self.assertEqual(list(cwd.iterdir()), [])
            path = Path(env['HERDR_CONFIG_PATH'])
            self.assertEqual(path.parent.parent, cwd.parent)
            self.assertEqual(path.read_bytes() if path.exists() else None, data)
            return answer

        with (tempfile.TemporaryDirectory() as tmp, patch.object(setup, 'invoke', side_effect=fake) as invoke,
              redirect_stdout(StringIO())):
            setup.native(Path('/fake/herdr'), Path(tmp).resolve(), time.monotonic() + 10, {})
            self.assertEqual(invoke.call_count, 3)

    def test_native_effects_fail_even_on_success_exit(self):
        def fake(_argv, _cwd, env, *_args, **_kwargs):
            Path(env['HERDR_CONFIG_PATH']).write_bytes(b'drift')
            return 0, b'config: ok\n', b''

        with (tempfile.TemporaryDirectory() as tmp, patch.object(setup, 'invoke', side_effect=fake) as invoke,
              self.assertRaisesRegex(setup.driver.StandError, 'native-file-effects')):
            setup.native(Path('/fake/herdr'), Path(tmp).resolve(), time.monotonic() + 10, {})
        invoke.assert_called_once()

    def test_drift_phase_fail_closed(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            config = root / 'c/herdr'
            config.mkdir(parents=True)
            (config / 'config.toml').write_bytes(b'boot')
            sessions = []
            for i in range(2):
                socket_dir = root / str(i)
                socket_dir.mkdir()
                sockets = [(i, 1), (i, 2)]
                sessions.append(SimpleNamespace(root=root, paths=(socket_dir / 's', socket_dir / 't'),
                                                sockets=sockets, process=SimpleNamespace(pid=i + 10),
                                                socket_identities=Mock(return_value=sockets),
                                                rpc=Mock(return_value={'type': 'plugin_list', 'plugins': []})))
            a, b = sessions

            def fake(argv, _cwd, env, *_args, label, prompt, reply, before_send, **kwargs):
                self.assertEqual(argv, ['/fake/badges', 'setup'])
                self.assertEqual(env['HERDR_SOCKET_PATH'], str(a.paths[0]))
                self.assertEqual(reply, b'NO\n' if label == 'setup-cancel' else b'YES\n')
                target = Path(env['HERDR_CONFIG_PATH'])
                before_send()
                if label == 'setup-cancel':
                    self.assertFalse(target.exists())
                    return 1, b'', prompt + b'badges: confirmation cancelled; no config written\n'
                if label == 'setup-create':
                    target.write_bytes(setup.SKELETON.replace(b'"state_icon"', b'"state_icon"' + setup.BLOCK))
                    target.chmod(0o600)
                    return 0, b'', prompt + b'setup: config updated.\nsetup: session refreshed. Allocation: random (manual CLI).\n'
                self.assertEqual(label, 'setup-drift')
                self.assertTrue(target.read_bytes().endswith(b'# external drift\n'))
                target.write_bytes(b'bad write by fake child')
                return 1, b'', prompt + b'badges: config changed after preview; run setup again\n'

            empty = {'workspaces': {}, 'panes': {}, 'tabs': {}}
            with (patch.object(setup, 'invoke', side_effect=fake) as invoke, redirect_stdout(StringIO()),
                  patch.object(setup.bench, 'snapshot', return_value={key: [] for key in empty}),
                  patch.object(setup.reset, 'expected', return_value=empty),
                  patch.object(setup.reset, 'fixture', side_effect=lambda *_: ({}, {}, 'pin')),
                  patch.object(setup.driver, 'create', return_value=('w', 'p')),
                  patch.object(setup.driver, 'control', side_effect=lambda _, spaces, *_args: spaces.update(w=(None, 'survive'))),
                  self.assertRaisesRegex(setup.driver.StandError, 'drift-not-preserved')):
                setup.exercise(a, b, Path('/fake/badges'), {}, time.monotonic() + 10, {})
            self.assertEqual([x.kwargs['label'] for x in invoke.call_args_list],
                             ['setup-cancel', 'setup-create', 'setup-drift'])

    def test_exact_preview_includes_warning_and_override(self):
        target = Path('/private/tmp/ws-test/config.toml')
        text = setup.preview(target, 'resetup', 'RESTYLE')
        self.assertTrue(text.startswith(b'Target config: "/private/tmp/ws-test/config.toml"\n'))
        self.assertIn(b'RESTYLE ui.sidebar.agents.rows_by_agent #1 markers=1 edits=3 before=$wsb_03@r1:t1', text)
        self.assertTrue(text.endswith(setup.WARN['resetup'] + setup.PROMPT))
        self.assertNotIn(setup.PROMPT, setup.preview(target, 'resetup', 'KEEP'))

    def test_unconfirmed_cleanup_retains_root(self):
        child = Mock(pid=42)
        child.poll.return_value = None
        child.wait.side_effect = setup.subprocess.TimeoutExpired('fake', 3)
        state = {}
        with self.assertRaisesRegex(setup.driver.StandError, 'child-cleanup-unconfirmed'):
            setup.reap(child, state)
        child.kill.assert_called_once_with()
        child.stdout.close.assert_called_once_with()
        self.assertTrue(state['retain'])
        with tempfile.TemporaryDirectory() as tmp, patch.object(setup.driver, 'stop_pair') as stop:
            root = Path(tmp).resolve()
            initial = setup.bench.identity(root.lstat())
            with self.assertRaisesRegex(setup.driver.StandError, 'cleanup-unconfirmed'):
                setup.cleanup(root, initial, ('A', 'B'), state)
            stop.assert_called_once_with('A', 'B')
            self.assertTrue(root.exists())
            with self.assertRaisesRegex(setup.driver.StandError, 'cleanup-root'):
                setup.cleanup(root, (-1, -1), (), {})
            stop.assert_called_once()
            self.assertTrue(root.exists())

    def test_failed_server_teardown_retains_profile(self):
        with (tempfile.TemporaryDirectory() as tmp,
              patch.object(setup.driver, 'stop_pair', side_effect=setup.driver.StandError('cleanup-pair'))):
            root = Path(tmp).resolve()
            with self.assertRaisesRegex(setup.driver.StandError, 'cleanup-pair'):
                setup.cleanup(root, setup.bench.identity(root.lstat()), ('A', 'B'), {})
            self.assertTrue(root.exists())
