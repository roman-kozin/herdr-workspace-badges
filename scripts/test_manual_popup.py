"""Offline manual launcher checks; no Herdr, Go, TTY or sockets."""

import hashlib
import os
import stat
import tempfile
import tomllib  # pyright: ignore[reportMissingImports] — launcher requires Python 3.11+
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import manual_popup as manual


class ManualTests(unittest.TestCase):
    def test_private_config_only_prepends_onboarding_opt_out(self):
        config = manual.config_text().encode('ascii')
        line, _, original = config.partition(b'\n')
        self.assertEqual(line, b'onboarding = false')
        self.assertIs(tomllib.loads(config.decode('ascii'))['onboarding'], False)
        self.assertNotIn('onboarding', tomllib.loads(original.decode('ascii')))
        # SHA-256 of the generated synthetic fixture before the opt-out.
        self.assertEqual(hashlib.sha256(original).hexdigest(),
                         'cd3dae827f7916664f3c7b8b151ab3af46a30e37b769643059b5991de87c2eb9')

    def test_config_preserves_standard_rows_after_markers(self):
        config = tomllib.loads(manual.config_text())
        self.assertEqual(config['terminal']['default_shell'], '/bin/sh')
        self.assertEqual(config['terminal']['shell_mode'], 'non_login')
        self.assertEqual(config['keys']['command'][0]['key'], 'prefix+f12')
        for section, other in (('spaces', ['workspace']), ('agents', ['machine', 'workspace', 'tab'])):
            row = config['ui']['sidebar'][section]['rows'][0]
            self.assertEqual(row[0], 'state_icon')
            self.assertEqual(row[1:9], [{'token': f'$wsb_{i:02}', 'fg': color}
                                        for i, color in enumerate(manual.CONTRAST, 1)])
            self.assertEqual(row[9:], other)
        self.assertEqual(config['ui']['sidebar']['spaces']['rows'][1], ['branch', 'git_status'])
        self.assertEqual(config['ui']['sidebar']['agents']['rows'][1], ['agent'])

    def test_manifest_only_private_argv(self):
        binary = '/private/tmp/fake/build/herdr-workspace-badges'
        fixture = manual.popup.MANIFEST.read_text(encoding='ascii')
        data = tomllib.loads(manual.manifest_text(fixture, Path(binary)))
        self.assertEqual([(r['on'], r['command']) for r in data['events']],
                         [(e, [binary]) for e in ('workspace.created', 'pane.created', 'worktree.created')])
        self.assertEqual([(r['id'], r['command']) for r in data['actions']],
                         [('change-badge', [binary, 'change-badge']),
                          ('verify-setup', ['./herdr-workspace-badges', 'verify-setup']),
                          ('refresh', [binary, 'refresh'])])
        self.assertEqual(data['panes'][0]['command'], [binary, 'badge-picker'])

    def test_picker_copy_is_distinct_and_exclusive_to_the_popup_entry(self):
        fixture = manual.popup.MANIFEST.read_text(encoding='ascii')
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            binary = root / 'original'
            binary.write_bytes(b'fake build')
            digest = manual.popup.physical(binary)
            picker, identity = manual.copy_picker(root, binary, digest)
            self.assertEqual(picker, root / 'badge-picker')
            self.assertEqual(picker.stat().st_nlink, 1)
            self.assertEqual(stat.S_IMODE(picker.stat().st_mode), 0o500)
            self.assertNotEqual(identity, manual.bench.identity(binary.stat()))
            self.assertEqual(manual.popup.physical(picker), digest)
            default = tomllib.loads(manual.manifest_text(fixture, binary))
            observed = tomllib.loads(manual.manifest_text(fixture, binary, picker))
            self.assertEqual(observed['panes'][0]['command'], [str(picker), 'badge-picker'])
            observed['panes'][0]['command'][0] = str(binary)
            self.assertEqual(observed, default)
            with self.assertRaises(FileExistsError):
                manual.copy_picker(root, binary, digest)
            (root / 'extra-link').hardlink_to(picker)
            with self.assertRaises(manual.bench.CheckError):
                manual.picker_file(picker, binary)
            (root / 'extra-link').unlink()
            picker.chmod(0o700)
            with self.assertRaises(manual.bench.CheckError):
                manual.picker_file(picker, binary)
            picker.unlink()
            picker.symlink_to(binary)
            with self.assertRaises(manual.bench.CheckError):
                manual.picker_file(picker, binary)
            picker.unlink()
            with self.assertRaises(manual.bench.CheckError):
                manual.copy_picker(root, binary, bytes(32))

    def picker_watch(self):
        server, lib, queue, client = Mock(pid=10), Mock(), Mock(), Mock()
        server.poll.return_value = client.poll.return_value = None
        lib.identity.return_value = (10, os.getpid(), 100, 1)
        lib.identities.return_value = [(42, 10, 42, 10, 101, 2)]
        lib.resident_bytes.return_value = 4096
        picker = Path('/fake/private/badge-picker')
        return manual.PickerWatch(server, picker, lib, queue), client

    def test_single_sample_and_exit_before_client_detach(self):
        watch, client = self.picker_watch()
        with (patch.object(manual.popup_exit, 'arm', side_effect=lambda find, _: find()[0][0]) as arm,
              patch.object(manual.popup_exit, 'exited', side_effect=[False, False, True]) as exited):
            watch.tick(client)
            self.assertEqual(watch.rss, 4096)
            self.assertFalse(watch.observed)
            watch.tick(client)
            watch.tick(client)
        self.assertTrue(watch.observed)
        watch.lib.resident_bytes.assert_called_once_with(42)
        watch.lib.identities.assert_called_with(watch.server, watch.picker)
        self.assertEqual(arm.call_count, 1)
        self.assertEqual(exited.call_count, 3)

    def test_denial_pid_reuse_and_exit_race_do_not_publish_rss_or_retry(self):
        for fault in ('deny', 'reuse', 'exit'):
            with self.subTest(fault=fault):
                watch, client = self.picker_watch()

                def read_rss(_pid, fault=fault, watch=watch):
                    if fault == 'deny':
                        raise OSError('private')
                    if fault == 'reuse':
                        watch.lib.identities.return_value = [(42, 10, 42, 10, 102, 3)]
                    return 4096

                watch.lib.resident_bytes.side_effect = read_rss
                with (patch.object(manual.popup_exit, 'arm', return_value=42) as arm,
                      patch.object(manual.popup_exit, 'exited', side_effect=[False, True, True])):
                    watch.tick(client)
                    watch.tick(client)
                self.assertIsNone(watch.rss)
                watch.lib.resident_bytes.assert_called_once_with(42)
                arm.assert_called_once()

    def test_ambiguity_abandons_observation_and_detach_never_drains_event(self):
        watch, client = self.picker_watch()
        watch.lib.identities.return_value += [(43, 10, 43, 10, 101, 3)]
        watch.tick(client)  # Real arm rejects ambiguity before even touching the fake queue.
        watch.tick(client)
        watch.queue.control.assert_not_called()
        watch.lib.resident_bytes.assert_not_called()
        self.assertTrue(watch.done)
        for poll in ([0], [None, 0]):
            with self.subTest(poll=poll):
                watch, client = self.picker_watch()
                watch.pid = 42
                client.poll.side_effect = poll
                with patch.object(manual.popup_exit, 'exited', return_value=True) as exited:
                    watch.tick(client)
                    self.assertEqual(exited.call_count, len(poll) - 1)
                self.assertFalse(watch.observed)

    def test_observer_close_failure_never_replaces_attach_exception(self):
        session, queue, watcher = Mock(), Mock(), Mock()
        queue.close.side_effect = OSError('private observer close error')
        with (patch.object(manual.select, 'kqueue', return_value=queue, create=True),
              patch.object(manual.popup_exit, 'Libproc'), patch.object(manual, 'PickerWatch', return_value=watcher),
              patch.object(manual, 'attach', side_effect=KeyboardInterrupt) as attach):
            with self.assertRaises(KeyboardInterrupt):
                manual.attach_observed(session, Path('/fake/private/badge-picker'))
            attach.assert_called_once_with(session, watch_client=watcher.tick)
            queue.close.assert_called_once_with()
            attach.side_effect = None
            self.assertIsNone(manual.attach_observed(session, Path('/fake/private/badge-picker')))
            watcher.tick.assert_not_called()  # No late drain after attach or while stopping the server.

    def test_observer_setup_denial_keeps_plain_attach(self):
        session, queue = Mock(), Mock()
        with (patch.object(manual.select, 'kqueue', return_value=queue, create=True),
              patch.object(manual.popup_exit, 'Libproc', side_effect=OSError('private denial')),
              patch.object(manual, 'attach') as attach):
            self.assertIsNone(manual.attach_observed(session, Path('/fake/private/badge-picker')))
        attach.assert_called_once_with(session)
        queue.close.assert_called_once_with()

    def test_bad_tool_hash_stops_before_command_and_retains_root(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            with (patch.object(manual.tempfile, 'mkdtemp', return_value=str(root)),
                  patch.object(manual.hooks, 'profile_env', return_value={}),
                  patch.object(manual.popup, 'physical', return_value=bytes(32)),
                  patch.object(manual.popup, 'command') as command,
                  patch.object(manual, 'print', create=True) as output):
                self.assertEqual(manual.run(Path('/fake/herdr'), 'a' * 40), 1)
            command.assert_not_called()
            self.assertTrue(root.is_dir())
            output.assert_any_call(f'Private profile retained (do not reuse): {root}', flush=True)

    def test_postcheck_labels_are_fixed_and_ambiguous_evidence_is_unknown(self):
        private = '/secret/path: raw data'
        progress = manual.popup.Progress()
        roles = {'root', 'tool', 'build', 'config', 'manifest', 'registry', 'checkout'}
        self.assertEqual(manual.POSTCHECK_ROLES, roles)
        for role in sorted(roles):
            check = Mock(return_value=False)
            progress.close('postcheck', manual.require_unchanged, check, private)
            check.assert_called_once_with()
            self.assertEqual(progress.cleanup.pop(), ('postcheck', 'isolation-or-api-check'))
            with progress.teardown('postcheck'):
                manual.require_unchanged(check, private, postcheck_role=role)
            self.assertEqual(progress.cleanup.pop(), ('postcheck', f'{role}/mismatch'))
        for role, expected in (('checkout', 'checkout/unknown'), ('registry', 'registry/unknown'),
                               (private, 'scope/unknown')):
            # Even an error mentioning a mismatch may combine several failed predicates.
            check = Mock(side_effect=manual.bench.CheckError(f'mismatch or read failure: {private}'))
            with progress.teardown('postcheck'):
                manual.require_unchanged(check, private, postcheck_role=role)
            self.assertEqual(progress.cleanup.pop(), ('postcheck', expected))

    def test_final_postcheck_keeps_primary_and_stop_failure(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp).resolve()
            binary = root / 'fake-build'
            (root / 'c').mkdir()
            session = Mock()
            phases = []

            def build(_root, _env, tracked):
                tracked[binary] = ('build', bytes(32))
                return binary

            def stop(_session):
                phases.append('stop')
                raise manual.bench.CheckError('secret stop failure')

            def physical(path):
                if path.name == 'plugins.json' and phases:
                    phases.append('postcheck')
                    return b'changed registry'
                return bytes(32)

            with (patch.object(manual.tempfile, 'mkdtemp', return_value=str(root)),
                  patch.object(manual.hooks, 'profile_env', return_value={}),
                  patch.object(manual, 'GO_SHA', '00' * 32), patch.object(manual, 'HERDR_SHA', '00' * 32),
                  patch.object(manual.popup, 'physical', side_effect=physical),
                  patch.object(manual.popup, 'repository', return_value='fake checkout'),
                  patch.object(manual.popup, 'command', return_value=b'/fake/developer'),
                  patch.object(manual, 'build', side_effect=build),
                  patch.object(manual.bench, 'binary_version', return_value='0.9.5'),
                  patch.object(manual.bench, 'Session', return_value=session),
                  patch.object(manual.popup, 'project', return_value={'workspaces': {}, 'tabs': {}, 'panes': {}}),
                  patch.object(manual.bench, 'result_payload', return_value={
                      'plugin_id': manual.popup.PLUGIN, 'manifest_path': str(root / 'herdr-plugin.toml'), 'enabled': True}),
                  patch.object(manual, 'seed'),
                  patch.object(manual, 'copy_picker') as copy,
                  patch.object(manual.select, 'kqueue', create=True) as queue,
                  patch.object(manual, 'attach', side_effect=manual.bench.CheckError('secret attach failure')) as attach,
                  patch.object(manual.hooks, 'stop', side_effect=stop),
                  patch.object(manual.popup, 'stop_child', side_effect=lambda *_: phases.append('fallback')),
                  patch.object(manual, 'print', create=True) as output):
                self.assertEqual(manual.run(Path('/fake/herdr'), 'a' * 40), 1)
            copy.assert_not_called()
            queue.assert_not_called()
            attach.assert_called_once_with(session)
            self.assertEqual(phases, ['stop', 'fallback', 'postcheck'])
            lines = [entry.args[0] for entry in output.call_args_list]
            self.assertEqual([line for line in lines if line.startswith('FAIL')], [
                'FAIL manual [attach]: isolation-or-api-check',
                'FAIL cleanup [server-stop]: isolation-or-api-check',
                'FAIL cleanup [postcheck]: registry/mismatch',
            ])

    def test_linked_readiness_rejects_independent_marker(self):
        marker = {'wsb_01': '■'}
        root = {'tokens': marker | {'wsb_state': '1:auto'}}
        child = {'tokens': marker}
        view = {'workspaces': {'a': root, 'c': child},
                'panes': {'pc': {'workspace_id': 'c', 'tokens': marker}}}
        with (patch.object(manual.popup, 'project', return_value=view),
              patch.object(manual.popup, 'bounded') as bounded):
            manual.ready_marker(Mock(), 'c', 'pc', 1, linked_to='a')
            predicate = bounded.call_args.args[0]
            self.assertFalse(predicate())
            child['tokens'] = {}
            self.assertTrue(predicate())

    def test_seed_waits_for_each_marker_before_next_creation(self):
        session = Mock(root=Path('/fake'))
        flow = Mock()
        flow.primary.side_effect = [('a', 'pa'), ('b', 'pb')]
        flow.linked.return_value = (('c', 'pc'), None)
        flow.ready.side_effect = [1, 10, 1]
        workspaces = {key: {'worktree': {'repo_key': 'repo', 'is_linked_worktree': key == 'c'}} for key in 'abc'}
        with (patch.object(manual, 'git_fixture', return_value=(Path('/fake/repo'), Mock())),
              patch.object(manual, 'primary', flow.primary), patch.object(manual, 'linked', flow.linked),
              patch.object(manual, 'ready_marker', flow.ready), patch.object(Path, 'mkdir'),
              patch.object(manual.popup, 'project', return_value={'workspaces': workspaces}),
              patch.object(manual.popup, 'focus', flow.focus)):
            manual.seed(session)
        self.assertEqual([call[0] for call in flow.mock_calls],
                         ['primary', 'ready', 'primary', 'ready', 'linked', 'ready', 'focus'])
        flow.ready.assert_called_with(session, 'c', 'pc', 1, linked_to='a')
