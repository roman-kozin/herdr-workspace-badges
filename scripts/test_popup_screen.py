"""Synthetic pinned-renderer bytes, fake clients and fake exit witness only."""

import subprocess
import unittest
from itertools import zip_longest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import check_production_popup as stand
import check_sessions as bench
import popup_exit as witness
import popup_screen as screen

HEADING = stand.picker_heading('w1', {'w1': (1, 'auto')})
IDENT = (42, 10, 1000, 20)
BEGIN, END = b'\x1b[?2026h', b'\x1b[?2026l'


def at(y, x, text):
    return f'\x1b[{y + 1};{x + 1}H{text}'.encode()


def frame(mode='list', target=HEADING[0], typed='', *, top=4, clear=True, detail=HEADING[3], cursor=1, menu_tail=None):
    current, counts = HEADING[1:3]
    grid = ['        ' + ' '.join(f'[{glyph}]' if row * 8 + col == cursor else f' {glyph} '
                                 for col in range(1, 9)).rstrip() for row, glyph in enumerate('■▲◆▮')]
    if menu_tail is None:
        menu_tail = ['                      33', detail, '    [ Unpin current badge ] (disabled)',
                     '    [ Reset session badges… ]', screen.MENU]
    body = {
        'list': [*grid, *menu_tail],
        'swap': [screen.SWAP, 'Other: w2', '', 'Current: ' + current, 'Requested: Green square', *screen.SWAP_WARNING],
        'reset': ['Reset all badges in this session?', counts, '', screen.LOSS, '', screen.RESET, 'Allocation: random', '> ' + typed],
    }[mode]
    lines = [f'{target} · {current}', screen.WARNING, *body]
    width = 90
    border = '┌Change Badge' + '─' * (width - 14) + '┐'
    rows = [border, *('│' + line.ljust(width - 2) + '│' for line in lines),
            *('│' + ' ' * (width - 2) + '│' for _ in range(16 - len(lines))),
            '└' + '─' * (width - 2) + '┘']
    data = b''.join(at(top + i, 15, row) for i, row in enumerate(rows))
    return BEGIN + (b'\x1b[2J' if clear else b'') + data + END


class ScreenTests(unittest.TestCase):
    def test_graphical_grid_keys(self):
        self.assertEqual(stand.select_graphical(2), stand.HOME + b'\x1b[C' + stand.ENTER)
        self.assertEqual(stand.select_graphical(10), stand.HOME + stand.DOWN + b'\x1b[C' + stand.ENTER)

    def test_refuses_stale_target_and_wrong_starting_slot(self):
        s = screen.Screen()
        s.feed(frame())
        self.assertTrue(s.ready(*HEADING, 'list', 0))
        # Age one evidence region at a time; all other parts remain fresh.
        for row, cols in ((5, slice(16, 18)), (7, slice(24, 27)), (12, slice(16, 50))):
            with self.subTest(row=row):
                saved = s.writes[row][cols]
                s.writes[row][cols] = [0] * len(saved)
                self.assertFalse(s.ready(*HEADING, 'list', 0))
                s.writes[row][cols] = saved
                self.assertTrue(s.ready(*HEADING, 'list', 0))
        for cursor in (2, 9):
            s.feed(frame(cursor=cursor))
            self.assertFalse(s.ready(*HEADING, 'list', 0))
        s.feed(frame(detail='Green square · Current'))
        self.assertFalse(s.ready(*HEADING, 'list', 0))

    def test_list_transition_requires_more_than_fresh_footer(self):
        s = screen.Screen()
        s.feed(frame())
        transition = s.clock
        s.feed(BEGIN + at(15, 16, ' ' + '\x1b[1D' + screen.MENU) + END)
        self.assertTrue(s.writes[15][16] > transition)
        self.assertFalse(s.ready(*HEADING, 'list', 0, transition=transition))
        s.feed(frame())
        self.assertTrue(s.ready(*HEADING, 'list', 0, transition=transition))

    def test_incomplete_or_reordered_menu_never_ready(self):
        numeric, detail = ' 33', HEADING[3]
        unpin, reset = '    [ Unpin current badge ] (disabled)', '    [ Reset session badges… ]'
        for tail in ([detail, unpin, reset], [numeric, detail, reset], [numeric, detail, unpin],
                     [numeric, detail, reset, unpin]):
            with self.subTest(tail=tail):
                s = screen.Screen()
                s.feed(frame(menu_tail=[*tail, screen.MENU]))
                self.assertFalse(s.ready(*HEADING, 'list', 0))

    def test_fragmented_utf8_ansi_relative_and_interleaved_clients(self):
        a, b = screen.Screen(), screen.Screen()
        boot = b'\x1b[?1016$p\x1b[?u\x1b[c\x1b[?1049h\x1b[?7l\x1b]2;synthetic\x1b\\\x1b]8;;\x1b\\'
        data = boot + frame()
        data = data.replace(b'Change Badge', b'Change\x1b[1C\x1b[0mBadge', 1)
        for chunk1, chunk2 in zip_longest(data, boot + frame(target='w2')):
            if chunk1 is not None:
                a.feed(bytes((chunk1,)))
            if chunk2 is not None:
                b.feed(bytes((chunk2,)))
        self.assertTrue(a.ready(*HEADING, 'list', 0))
        self.assertFalse(b.ready(*HEADING, 'list', 0))
        self.assertTrue(a.modal() and b.modal())

    def test_unchanged_stale_erased_and_reappearing(self):
        s = screen.Screen()
        s.feed(frame())
        epoch = s.clock
        s.feed(frame(clear=False))
        self.assertFalse(s.ready(*HEADING, 'list', epoch))
        s.feed(BEGIN + at(5, 16, '\x1b[0K') + END)
        self.assertFalse(s.ready(*HEADING, 'list', 0))
        s.feed(frame())
        self.assertTrue(s.ready(*HEADING, 'list', epoch))
        s.feed(frame(top=1))
        s.feed(frame(clear=False, top=20))
        self.assertFalse(s.ready(*HEADING, 'list', 0))

    def test_incomplete_unsupported_and_oversize_never_ready(self):
        for suffix in (b'\x1b', b'\xe2', BEGIN, b'\x1b[1;20r', b'\x1b[S', b'\x1b[8;30;120t', b'\x1b[9d',
                       b'\x1bP', b'\x1b_', b'\x1b^', b'\x1b[8m', '界'.encode(), b'\x1b]2;' + b'a' * 4097):
            with self.subTest(suffix=suffix[:16]):
                s = screen.Screen()
                s.feed(frame() + suffix)
                self.assertFalse(s.ready(*HEADING, 'list', 0))

    def test_reset_delta_and_fresh_typed_cell(self):
        s = screen.Screen()
        s.feed(frame())
        transition = s.clock
        s.feed(frame('reset', clear=False))
        self.assertFalse(s.ready(*HEADING, 'list', 0))
        self.assertTrue(s.ready(*HEADING, 'reset', 0, transition=transition))
        transition = s.clock
        update = BEGIN + at(14, 18, 'RE') + END
        s.feed(update[:-1])
        self.assertFalse(s.ready(*HEADING, 'reset', 0, transition=transition, typed='RE'))
        s.feed(update[-1:])
        self.assertTrue(s.ready(*HEADING, 'reset', 0, transition=transition, typed='RE'))
        transition = s.clock
        self.assertFalse(s.ready(*HEADING, 'reset', 0, transition=transition, typed='RE'))
        s.feed(BEGIN + at(14, 20, 'SET') + END)
        self.assertTrue(s.ready(*HEADING, 'reset', 0, transition=transition, typed='RESET'))


class TrialGateTests(unittest.TestCase):
    def scenario(self, variant):
        clients = [Mock(screen=screen.Screen()), Mock(screen=screen.Screen())]
        for client in clients:
            client.drain.return_value = True
        if variant == 'prior-modal':
            clients[1].screen.feed(frame())
        slots = {'w1': (1, 'auto')}
        progress = stand.Progress()
        session = SimpleNamespace(process=object())
        lib = Mock()
        lib.identities.return_value = [IDENT]

        def open_action(*_args, **_kw):
            clients[0].screen.feed(frame())
            if variant != 'wrong-client':
                clients[1].screen.feed(frame())
            if variant == 'second-picker':
                lib.identities.side_effect = [[IDENT], [IDENT], [IDENT, (43, 10, 1001, 21)]]

        def arm(identities, _queue):
            self.assertEqual(identities(), [IDENT])
            self.assertEqual(identities(), [IDENT])
            return 42

        a, b = clients

        def send_a(data):
            for client in clients:
                if data == b'choose':
                    client.screen.feed(frame('reset', clear=False))
                else:
                    client.screen.feed(BEGIN + at(14, 18, 'RE') + END)

        def send_b(data):
            if data == b'SET':
                for client in clients[1:] if variant == 'mixed-stale' else clients:
                    client.screen.feed(BEGIN + at(14, 20, 'SET') + END)

        a.send.side_effect, b.send.side_effect = send_a, send_b
        mixed = variant.startswith('mixed')
        keys = ((0, b'choose'), (0, b'RE'), (1, b'SET'), (1, stand.ENTER)) if mixed else ((1, stand.ESC),)
        times = {'wrong-client': (0, 6), 'mixed-stale': (0, 0, 0, 0, 6)}.get(variant)
        with (patch.object(stand, 'select', SimpleNamespace(kqueue=Mock())),
              patch.object(stand, 'project', return_value={}), patch.object(stand, 'action', side_effect=open_action) as action,
              patch.object(witness, 'arm', side_effect=arm),
              patch.object(witness, 'exited', side_effect=lambda _q, _p, t: t > 0 or variant == 'early-exit'),
              patch.object(stand.time, 'monotonic', return_value=0, side_effect=times),
              patch.object(stand, 'print', create=True)):
            args = (session, Path('/fixture/bin'), clients, lib, variant, {}, slots)
            if variant == 'mixed':
                stand.trial(*args, root='w1', progress=progress, mixed=True, prompt=stand.RESET, keys=keys)
            else:
                with self.assertRaises(bench.CheckError), progress.capture():
                    stand.trial(*args, root='w1', progress=progress, mixed=mixed,
                                prompt=stand.RESET if mixed else None, keys=keys)
        if variant == 'prior-modal':
            action.assert_not_called()
        return a.send, b.send, progress

    def test_wrong_recipient_and_second_picker_refuse_input(self):
        for variant in ('wrong-client', 'second-picker'):
            with self.subTest(variant=variant):
                a, b, progress = self.scenario(variant)
                a.assert_not_called()
                b.assert_not_called()
                assert progress.primary is not None
                self.assertEqual(progress.primary[0], 'popup-menu')
                if variant == 'wrong-client':
                    self.assertIn('client-1=ready, client-2=not-ready', progress.primary[1])

    def test_prior_modal_and_positive_exit_do_not_send(self):
        for variant, stage, diagnostic in (
            ('prior-modal', 'popup-before', 'client-2=modal'),
            ('early-exit', 'popup-menu', 'NOTE_EXIT observed'),
        ):
            with self.subTest(variant=variant):
                a, b, progress = self.scenario(variant)
                a.assert_not_called()
                b.assert_not_called()
                assert progress.primary is not None
                self.assertEqual(progress.primary[0], stage)
                self.assertIn(diagnostic, progress.primary[1])

    def test_split_reset_separate_enter(self):
        a, b, _ = self.scenario('mixed')
        self.assertEqual([call.args[0] for call in a.call_args_list], [b'choose', b'RE'])
        self.assertEqual([call.args[0] for call in b.call_args_list], [b'SET', stand.ENTER])
        a, b, _ = self.scenario('mixed-stale')
        self.assertEqual([call.args[0] for call in a.call_args_list], [b'choose', b'RE'])
        b.assert_called_once_with(b'SET')


class StopTests(unittest.TestCase):
    def test_stop_failures_keep_fixed_budgets_and_separate_labels(self):
        timeout = subprocess.TimeoutExpired('private command', 1)
        for responses, group, expected in (
            ([timeout, timeout], None, 'TERM timeout; KILL timeout'),
            ([0, timeout], None, 'reap timeout'),
            ([0, 0], bench.CheckError('cleanup: process group still present'), 'process group timeout'),
            ([timeout, 0, 0], bench.CheckError('cleanup: process group still present'), 'process group timeout after TERM timeout and KILL'),
        ):
            with self.subTest(expected=expected):
                child = Mock(pid=42)
                child.poll.return_value = None
                child.wait.side_effect = responses
                with (patch.object(stand, 'wait_group', side_effect=group) as wait_group,
                      self.assertRaisesRegex(stand.go.StandError, expected)):
                    stand.stop_child(child, stand.Progress(), 'client-1')
                child.terminate.assert_called_once()
                self.assertEqual(child.kill.call_count, int(responses[0] is timeout))
                self.assertEqual([call.kwargs['timeout'] for call in child.wait.call_args_list],
                                 ([2, 3, 0] if responses[0] is timeout else [2, 0])[:len(responses)])
                if group:
                    wait_group.assert_called_once_with(42, seconds=3)
