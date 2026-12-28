"""Offline journal and lifecycle fakes; no process, PTY, libproc or kqueue access."""

import json
import os
import struct
import subprocess
import tempfile
import unittest
from pathlib import Path
from types import SimpleNamespace
from unittest.mock import Mock, patch

import check_production_popup as stand
import popup_journal as journal
from test_check_production_popup import SLOTS, mock_clients

IDENTITY = (42, 10, 42, 42, 1000, 20)


def parse(data):
    records = []
    while data:
        if len(data) < 4:
            raise ValueError('truncated header')
        size, = struct.unpack_from('>I', data)
        if not 0 < size <= len(data) - 4:
            raise ValueError('truncated frame')
        record = json.loads(data[4:4 + size])
        if record[:2] != [1, len(records) + 1]:
            raise ValueError('version or sequence')
        records.append(record)
        data = data[4 + size:]
    if not records or records[-1][2:4] != ['stand', 'terminal']:
        raise ValueError('missing terminal')
    if any(row[3] == 'terminal' for row in records[:-1]):
        raise ValueError('early terminal')
    return records


class JournalTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name).resolve() / 'profile'
        self.root.mkdir(mode=0o700)
        self.initial = journal.inode(self.root.lstat())
        self.path = self.root / journal.NAME

    def open(self):
        item = journal.Journal(self.root, self.initial)
        self.addCleanup(item.close)
        return item

    def test_exact_framing_sync_and_terminal(self):
        item = self.open()
        with (patch.object(journal.os, 'write', wraps=os.write) as write,
              patch.object(journal.os, 'fsync', wraps=os.fsync) as sync,
              patch.object(journal.os, 'pread', wraps=os.pread) as read):
            item.append('client-1', 'identity', 'ok', IDENTITY)
            item.seal('ok')
        self.assertEqual(write.call_count, 2)
        self.assertEqual(sync.call_count, 3)
        self.assertTrue(all(call.args[0] == item.fd for call in read.call_args_list))
        raw = self.path.read_bytes()
        self.assertEqual(parse(raw), [[1, 1, 'client-1', 'identity', 'ok', list(IDENTITY)],
                                      [1, 2, 'stand', 'terminal', 'ok', None]])
        for bad in (raw[:-1], raw[:2], raw.replace(b'[1,2,', b'[1,1,')):
            with self.assertRaises(ValueError):
                parse(bad)

    def test_short_write_is_sticky_and_never_retried(self):
        item = self.open()
        with patch.object(journal.os, 'write', return_value=2) as write:
            for _ in range(2):
                with self.assertRaises(journal.EvidenceError):
                    item.append('client-1', 'reap', 'ok')
            write.assert_called_once()
        self.assertTrue(item.failed)

    def test_failed_fsync_and_final_readback(self):
        item = self.open()
        with patch.object(journal.os, 'fsync', side_effect=OSError), self.assertRaises(journal.EvidenceError):
            item.append('client-1', 'reap', 'ok')
        self.assertTrue(item.failed)
        item.close()
        self.path.unlink()
        item = self.open()
        with patch.object(journal.os, 'pread', return_value=b''), self.assertRaises(journal.EvidenceError):
            item.seal('ok')
        self.assertTrue(item.failed)

    def test_record_and_byte_limits(self):
        item = self.open()
        with patch.object(journal, 'MAX_RECORDS', 2):
            item.append('client-1', 'reap', 'ok')
            with self.assertRaises(journal.EvidenceError):
                item.seal('ok')
        item.close()
        self.path.unlink()
        item = self.open()
        with patch.object(journal, 'MAX_BYTES', 4), self.assertRaises(journal.EvidenceError):
            item.seal('ok')

    def test_owner_modes_root_and_leaf_symlinks(self):
        self.root.chmod(0o755)
        with self.assertRaises(journal.EvidenceError):
            self.open()
        self.root.chmod(0o700)
        with (patch.object(journal.os, 'geteuid', return_value=os.geteuid() + 1),
              self.assertRaises(journal.EvidenceError)):
            self.open()
        self.path.symlink_to('absent')
        with self.assertRaises(OSError):
            self.open()
        self.path.unlink()
        moved = self.root.with_name('moved')
        self.root.rename(moved)
        self.root.symlink_to(moved, target_is_directory=True)
        with self.assertRaises(OSError):
            self.open()

    def test_file_mode_nlink_and_name_drift(self):
        for drift in ('mode', 'nlink', 'replacement'):
            with self.subTest(drift=drift):
                item = self.open()
                other = self.root / 'other'
                if drift == 'mode':
                    self.path.chmod(0o644)
                elif drift == 'nlink':
                    os.link(self.path, other)
                else:
                    self.path.rename(other)
                    self.path.touch(mode=0o600)
                with self.assertRaises(journal.EvidenceError):
                    item.seal('ok')
                item.close()
                self.path.unlink()
                other.unlink(missing_ok=True)

    def test_name_drift_after_write(self):
        item = self.open()
        sync = os.fsync

        def swap(fd):
            sync(fd)
            self.path.rename(self.root / 'other')
            self.path.symlink_to('other')

        with patch.object(journal.os, 'fsync', side_effect=swap), self.assertRaises(journal.EvidenceError):
            item.append('client-1', 'reap', 'ok')


class LifecycleTest(unittest.TestCase):
    def test_identity_mismatch_and_write_failure_do_not_preempt_existing_waits(self):
        progress = stand.Progress()
        lib, sink = Mock(), Mock()
        lib.full_identity.side_effect = [IDENTITY, (*IDENTITY[:-1], 21), IDENTITY]
        sink.append.side_effect = [None, journal.EvidenceError(), *([None] * 7)]
        for name, value in (('lib', lib), ('journal', sink)):
            mocked = patch.object(progress, name, value)
            mocked.start()
            self.addCleanup(mocked.stop)
        child = Mock(pid=42, returncode=None)
        child.poll.return_value = None
        child.wait.side_effect = [subprocess.TimeoutExpired('fake', 2), 0, 0]
        progress.direct_identity('client-1', child, spawn=True)
        with patch.object(stand, 'wait_group') as group:
            stand.stop_child(child, progress, 'client-1')
        child.terminate.assert_called_once()
        child.kill.assert_called_once()
        group.assert_called_once_with(42, seconds=3)
        self.assertEqual([call.args[:3] for call in sink.append.call_args_list], [
            ('client-1', 'identity', 'ok'), ('client-1', 'identity', 'mismatch'), ('client-1', 'term', 'ok'),
            ('client-1', 'wait', 'timeout'), ('client-1', 'identity', 'ok'), ('client-1', 'kill', 'ok'),
            ('client-1', 'wait', 'ok'), ('client-1', 'reap', 'ok'), ('client-1', 'group', 'absent'),
        ])
        self.assertEqual(progress.cleanup, [('journal', 'cleanup evidence unavailable')])

    def test_arm_write_failure_blocks_keys_and_profile_removal(self):
        progress = stand.Progress()
        session, clients, lib = SimpleNamespace(process=object()), mock_clients(), Mock()
        queue, sink = Mock(), Mock(sealed=False, failed=True)
        lib.identities.return_value = [IDENTITY]
        sink.append.side_effect = journal.EvidenceError()

        def arm(identities, _queue):
            identities()
            return IDENTITY[0]

        with (patch.object(progress, 'journal', sink),
              patch.object(stand, 'select', SimpleNamespace(kqueue=Mock(return_value=queue))),
              patch.object(stand, 'project', return_value={}), patch.object(stand, 'action'),
              patch.object(stand.popup_exit, 'arm', side_effect=arm),
              patch.object(stand.popup_exit, 'exited', return_value=False),
              patch.object(stand, 'remove_profile') as remove):
            with self.assertRaises(stand.CleanupFailed):
                stand.trial(session, Path('/fixture/bin'), clients, lib, 'trial', {}, SLOTS,
                            progress=progress, root='root', keys=((1, stand.ESC),))
            with self.assertRaises(stand.CleanupFailed):
                stand.finish_profile(Path('/unused'), None, progress)
        clients[1].send.assert_not_called()
        queue.close.assert_called_once()
        sink.close.assert_called_once()
        remove.assert_not_called()
        self.assertTrue(session.retain_profile)

    def test_final_picker_sample_before_close_cannot_replace_primary(self):
        for late_note in (False, True):
            with self.subTest(late_note=late_note):
                progress = stand.Progress()
                events = Mock()
                queue = events.queue
                session = SimpleNamespace(process=object())
                clients = mock_clients()
                lib = Mock()
                lib.identities.return_value = [IDENTITY]

                def arm(identities, _queue):
                    self.assertEqual(identities(), [IDENTITY])
                    return IDENTITY[0]

                with (patch.object(progress, 'journal', events.journal),
                      patch.object(stand, 'select', SimpleNamespace(kqueue=Mock(return_value=queue))),
                      patch.object(stand, 'project', return_value={}), patch.object(stand, 'action'),
                      patch.object(stand, 'wait_prompt', side_effect=stand.MenuUnknown('no menu')),
                      patch.object(stand.popup_exit, 'arm', side_effect=arm),
                      patch.object(stand.popup_exit, 'exited', return_value=late_note) as sample,
                      self.assertRaises(stand.MenuUnknown)):
                    stand.trial(session, Path('/fixture/bin'), clients, lib, 'trial', {}, SLOTS,
                                progress=progress, root='root', keys=((1, stand.ESC),))
                sample.assert_called_once_with(queue, 42, 0)
                self.assertEqual(events.mock_calls[-2].args,
                                 ('picker', 'exit', 'note' if late_note else 'unknown', IDENTITY))
                self.assertEqual(events.mock_calls[-1][0], 'queue.close')
                self.assertEqual(progress.primary, ('popup-menu', 'no menu'))
                self.assertTrue(session.retain_profile)
                clients[1].send.assert_not_called()
