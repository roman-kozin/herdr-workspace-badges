"""Offline manual launcher checks; no Herdr, Go, TTY or sockets."""

import hashlib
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
                         [('change-badge', [binary, 'change-badge']), ('refresh', [binary, 'refresh'])])
        self.assertEqual(data['panes'][0]['command'], [binary, 'badge-picker'])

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
                  patch.object(manual, 'attach', side_effect=manual.bench.CheckError('secret attach failure')),
                  patch.object(manual.hooks, 'stop', side_effect=stop),
                  patch.object(manual.popup, 'stop_child', side_effect=lambda *_: phases.append('fallback')),
                  patch.object(manual, 'print', create=True) as output):
                self.assertEqual(manual.run(Path('/fake/herdr'), 'a' * 40), 1)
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
