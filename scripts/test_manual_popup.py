"""Offline manual launcher checks; no Herdr, Go, TTY or sockets."""

import tempfile
import tomllib  # pyright: ignore[reportMissingImports] — launcher requires Python 3.11+
import unittest
from pathlib import Path
from unittest.mock import Mock, patch

import manual_popup as manual


class ManualTests(unittest.TestCase):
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
