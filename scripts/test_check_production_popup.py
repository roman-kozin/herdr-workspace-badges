"""Offline fakes only: never load libproc or open a PTY/socket."""

import ctypes
import errno
import stat
import struct
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import check_production_popup as stand
import check_sessions as bench
import popup_exit as witness

SELECT = SimpleNamespace(kevent=lambda pid, **kw: (pid, kw), KQ_FILTER_PROC=-5,
                         KQ_EV_ADD=1, KQ_EV_ONESHOT=16, KQ_NOTE_EXIT=0x80000000, KQ_EV_ERROR=0x4000)
ID = (42, 10, 1000, 20)
NOTE = SimpleNamespace(ident=42, filter=-5, flags=0, fflags=SELECT.KQ_NOTE_EXIT)


class WitnessTests(unittest.TestCase):
    def test_proc_bsdinfo_sdk_15_4_bytes(self):
        # Independent layout fixture from the compiler-checked SDK header (handoff ABI note).
        raw = bytearray(136)
        struct.pack_into('=II', raw, 12, 42, 10)
        struct.pack_into('=QQ', raw, 32, 1111, 2222)  # Competing offsets; also a plausible timestamp.
        struct.pack_into('=QQ', raw, 120, 1_700_000_123, 456789)
        for returned_size in (136, 135, 137, 0):
            with self.subTest(returned_size=returned_size):
                def info(pid, flavor, arg, buf, size, returned_size=returned_size):
                    self.assertEqual((pid, flavor, arg, size), (42, 3, 0, 136))
                    ctypes.memmove(buf, bytes(raw), len(raw))
                    return returned_size

                probe = witness.Libproc.__new__(witness.Libproc)  # Never load actual libproc.
                with patch.object(probe, 'info', info, create=True):
                    if returned_size == 136:
                        self.assertEqual(probe.identity(42, 10), (42, 10, 1_700_000_123, 456789))
                    else:
                        with self.assertRaises(witness.Unarmed):
                            probe.identity(42, 10)

    def test_requires_stable_identity_and_no_pending_event(self):
        with patch.object(witness, 'select', SELECT):
            for first, second, events, arm_calls in (
                ([], [], [], 0), ([ID, (43, 10, 1000, 21)], [ID], [], 0),
                ([ID], [], [], 1), ([ID], [(42, 11, 1000, 20)], [], 1),
                ([ID], [(42, 10, 1000, 21)], [], 1), ([ID], [ID], [NOTE], 2),
            ):
                with self.subTest(first=first, second=second, events=events):
                    queue = Mock()
                    queue.control.side_effect = [[], events]
                    with self.assertRaises(witness.Unarmed):
                        witness.arm(Mock(side_effect=[first, second]), queue)
                    self.assertEqual(queue.control.call_count, arm_calls)
            queue = Mock()
            queue.control.side_effect = OSError(errno.EPERM, 'test denial')
            with self.assertRaises(witness.Unarmed):
                witness.arm(lambda: [ID], queue)
            queue.control.side_effect = [[], []]
            self.assertEqual(witness.arm(lambda: [ID], queue), 42)

    def test_only_exact_exit_event_counts(self):
        with patch.object(witness, 'select', SELECT):
            queue = Mock()
            queue.control.return_value = []
            self.assertFalse(witness.exited(queue, 42, 0))
            queue.control.return_value = [NOTE]
            self.assertTrue(witness.exited(queue, 42, 0))
            for data in ({'ident': 43}, {'filter': -1}, {'fflags': 0}, {'flags': SELECT.KQ_EV_ERROR}):
                queue.control.return_value = [SimpleNamespace(**(vars(NOTE) | data))]
                with self.assertRaises(bench.CheckError):
                    witness.exited(queue, 42, 0)


class WorkspaceFixtureTests(unittest.TestCase):
    def test_prepare_uses_real_primary_and_linked_guards(self):
        with tempfile.TemporaryDirectory() as tmp:
            base = Path(tmp).resolve()
            calls = []

            def session(label):
                root = base / label
                root.mkdir(mode=0o700)

                def rpc(method, params):
                    if method == 'workspace.create':
                        cwd = Path(params['cwd'])
                        self.assertEqual(cwd.parent, root)
                        self.assertTrue(cwd.is_dir())
                        self.assertEqual(stat.S_IMODE(cwd.stat().st_mode), 0o700)
                        self.assertTrue(params['focus'])
                        kind = 'workspace_created'
                    else:
                        self.assertEqual(method, 'worktree.create')
                        self.assertEqual(params['workspace_id'], 'A-primary')
                        self.assertFalse(params['trust_repository'])
                        cwd = Path(params['path'])
                        cwd.mkdir(mode=0o700)
                        kind = 'worktree_created'
                    calls.append((label, method, params['label'], cwd))
                    wid = f"{label}-{params['label']}"
                    return {'type': kind, 'workspace': {'workspace_id': wid},
                            'root_pane': {'workspace_id': wid, 'pane_id': f'{wid}:p1'}}

                return SimpleNamespace(root=root, env={}, rpc=rpc)

            a, b = session('A'), session('B')
            repo = a.root / 'synthetic'
            repo.mkdir(mode=0o700)
            verify = Mock()
            git = base / 'developer/usr/bin/git'
            with (patch.object(stand, 'git_fixture', return_value=(repo, verify)),
                  patch.object(stand, 'command', return_value=str(base / 'developer').encode())):
                self.assertEqual(stand.prepare_workspaces(a, b, git), ('A-primary', 'A-control', 'A-linked'))
            verify.assert_called_once_with(a.root / 'linked')
            self.assertEqual(calls, [
                ('A', 'workspace.create', 'primary', repo),
                ('A', 'workspace.create', 'control', a.root / 'control-cwd'),
                ('A', 'worktree.create', 'linked', a.root / 'linked'),
                ('B', 'workspace.create', 'primary', b.root / 'primary-cwd'),
                ('B', 'workspace.create', 'control', b.root / 'control-cwd'),
                ('B', 'workspace.create', 'linked', b.root / 'linked-cwd'),
            ])
            with self.assertRaises(bench.CheckError):
                stand.primary(a, a.root, 'must-refuse')

    def test_failure_reports_stage_without_exception_details(self):
        argv = ['stand', '--herdr', '/h', '--go', '/g', '--git', '/git', '--revision', 'a' * 40,
                '--herdr-sha', 'b' * 64, '--approved-offline-live']
        for stage in ('preflight', 'registry', 'workspace-fixture', 'cleanup'):
            with self.subTest(stage=stage):
                def fail(_args, progress, stage=stage):
                    if stage != 'preflight':
                        progress.stage = stage
                    raise bench.CheckError('private exception payload')

                with (patch.object(stand.sys, 'argv', argv),
                      patch.object(stand, 'signal', Mock()),
                      patch.object(stand.os, 'umask', return_value=0o077),
                      patch.object(stand, 'run', side_effect=fail),
                      patch.object(stand, 'print', create=True) as output):
                    self.assertEqual(stand.main(), 1)
                    output.assert_called_once_with(f'FAIL stand [{stage}]: isolation-or-api-check', flush=True)


class TrialTests(unittest.TestCase):
    def setUp(self):
        output = patch.object(stand, 'print', create=True)
        output.start()
        self.addCleanup(output.stop)

    def test_fixture_uses_only_fixed_argv(self):
        source = stand.MANIFEST.read_text(encoding='ascii')
        generated = stand.fixture_text(source, Path('/fixture/bin'))
        self.assertIn('command = ["/fixture/bin", "change-badge"]', generated)
        self.assertIn('command = ["/fixture/bin", "badge-picker"]', generated)
        with self.assertRaises(bench.CheckError):
            stand.fixture_text(source.replace('"badge-picker"]', '"badge-picker", "extra"]'), Path('/fixture/bin'))

    def test_no_input_unarmed_or_unready_missing_exit_retains(self):
        for mode, expected_inputs in (('unarmed', 0), ('unready', 0), ('no-note', 1), ('ok', 1)):
            with self.subTest(mode=mode):
                queue = Mock()
                servers = SimpleNamespace(process=object())
                clients = [Mock(), Mock()]
                for c in clients:
                    c.drain.return_value = stand.MENU
                lib = Mock()
                with (patch.object(stand, 'select', SimpleNamespace(kqueue=Mock(return_value=queue))),
                      patch.object(stand, 'project', return_value={}),
                      patch.object(stand, 'action'),
                      patch.object(stand, 'wait_prompt', side_effect=bench.CheckError('absent') if mode == 'unready' else None),
                      patch.object(witness, 'arm', return_value=42,
                                   side_effect=witness.Unarmed('denied') if mode == 'unarmed' else None),
                      patch.object(witness, 'exited', side_effect=lambda _q, _p, seconds, mode=mode: mode == 'ok' and seconds > 0)):
                    args = (servers, Path('/fixture/bin'), clients, lib, mode, {}, {})
                    if mode == 'ok':
                        stand.trial(*args, keys=((1, stand.ESC),))
                        self.assertFalse(getattr(servers, 'retain_profile', False))
                    else:
                        with self.assertRaises(bench.CheckError):
                            stand.trial(*args, keys=((1, stand.ESC),))
                        self.assertTrue(servers.retain_profile)
                self.assertEqual(clients[1].send.call_count, expected_inputs)
                clients[0].send.assert_not_called()
                queue.close.assert_called_once()

    def test_expected_linked_projection_does_not_create_linked_assignment(self):
        baseline = {'workspaces': {'root': {'tokens': {'old': 'keep'}}, 'linked': {'tokens': {}}},
                    'panes': {'p': {'workspace_id': 'linked', 'tokens': {'foreign': 'yes'}}}}
        result = stand.assignments(baseline, {'root': (2, 'pinned')}, {'linked': 'root'})
        self.assertEqual(result['workspaces']['root']['tokens'], {'old': 'keep', 'wsb_02': '■', 'wsb_state': '2:pinned'})
        self.assertEqual(result['workspaces']['linked']['tokens'], {})
        self.assertEqual(result['panes']['p']['tokens'], {'foreign': 'yes', 'wsb_02': '■'})
        self.assertEqual(baseline['panes']['p']['tokens'], {'foreign': 'yes'})

    def test_busy_uses_second_action_and_only_then_sends_escape(self):
        session, clients, lib = SimpleNamespace(process=object()), [Mock(), Mock()], Mock()
        sequence = Mock()
        sequence.attach_mock(clients[1], 'writer')
        with (patch.object(stand, 'select', SimpleNamespace(kqueue=Mock())),
              patch.object(stand, 'project', return_value={}),
              patch.object(stand, 'action', sequence.action),
              patch.object(stand, 'wait_prompt'),
              patch.object(witness, 'arm', return_value=42),
              patch.object(witness, 'exited', side_effect=lambda _q, _p, seconds: seconds > 0)):
            binary = Path('/fixture/bin')
            stand.trial(session, binary, clients, lib, 'busy', {}, {}, opener=0, busy=True, keys=((1, stand.ESC),))
        self.assertEqual([x[0] for x in sequence.mock_calls if x[0] != 'writer.drain'],
                         ['action', 'action', 'writer.send'])
        self.assertEqual(sequence.action.call_args.kwargs, {'busy': True})


if __name__ == '__main__':
    unittest.main()
