"""Bounded, write-only lifecycle evidence for a fresh popup stand."""

import json
import os
import stat
import struct
from contextlib import suppress

NAME = 'cleanup-v1.journal'
MAX_RECORDS = 512
MAX_BYTES = 256 * 1024
ROLES = {'stand', 'server-a', 'server-b', 'client-1', 'client-2', 'picker'}
EVENTS = {
    'identity': {'ok', 'unknown', 'mismatch'},
    'stop': {'ok', 'timeout', 'error'}, 'term': {'ok', 'error'}, 'kill': {'ok', 'error'},
    'wait': {'ok', 'timeout', 'error'}, 'reap': {'ok', 'timeout', 'error'},
    'group': {'absent', 'present', 'unknown'}, 'arm': {'ok', 'unknown'},
    'exit': {'note', 'unknown'}, 'terminal': {'ok', 'error'},
}


class EvidenceError(Exception):
    pass


def require(condition):
    if not condition:
        raise EvidenceError('cleanup evidence unavailable')


def inode(info):
    return info.st_dev, info.st_ino


class Journal:
    def __init__(self, root, initial):
        self.root, self.initial = root, initial
        self.dirfd = self.fd = -1
        self.expected = bytearray()
        self.sequence = 0
        self.failed = False
        self.sealed = False
        try:
            self.dirfd = os.open(root, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
            self.check_root()
            self.fd = os.open(NAME, os.O_RDWR | os.O_CREAT | os.O_EXCL | os.O_APPEND | os.O_NOFOLLOW,
                              0o600, dir_fd=self.dirfd)
            self.file_id = inode(os.fstat(self.fd))
            self.check_file(0)
        except (OSError, EvidenceError):
            with suppress(OSError):
                self.close()
            raise

    def check_root(self):
        try:
            physical = self.root.resolve(strict=True)
            entries = os.fstat(self.dirfd), self.root.lstat()
        except (OSError, RuntimeError) as exc:
            raise EvidenceError('cleanup evidence unavailable') from exc
        require(physical == self.root)
        for info in entries:
            require(inode(info) == self.initial and stat.S_ISDIR(info.st_mode)
                    and stat.S_IMODE(info.st_mode) == 0o700 and info.st_uid == os.geteuid())

    def check_file(self, size):
        self.check_root()
        try:
            entries = os.fstat(self.fd), os.stat(NAME, dir_fd=self.dirfd, follow_symlinks=False)
        except OSError as exc:
            raise EvidenceError('cleanup evidence unavailable') from exc
        for info in entries:
            require(inode(info) == self.file_id and stat.S_ISREG(info.st_mode)
                    and stat.S_IMODE(info.st_mode) == 0o600 and info.st_uid == os.geteuid()
                    and info.st_nlink == 1 and info.st_size == size)

    def before_input(self):
        try:
            require(not self.failed and not self.sealed)
            self.check_file(len(self.expected))
        except EvidenceError:
            self.failed = True
            raise

    def append(self, role, event, outcome, identity=None):
        try:
            require(not self.failed and not self.sealed)
            require(role in ROLES and outcome in EVENTS.get(event, ()))
            if identity is not None:
                require(len(identity) == 6 and all(type(n) is int for n in identity))
                pid, ppid, pgid, sid, sec, usec = identity
                require(min(pid, ppid, pgid, sid) > 0 and sec > 0 and 0 <= usec < 1_000_000)
            sequence = self.sequence + 1
            body = json.dumps([1, sequence, role, event, outcome, identity], separators=(',', ':')).encode('ascii')
            frame = struct.pack('>I', len(body)) + body
            size = len(self.expected)
            require(sequence < MAX_RECORDS and size + len(frame) < MAX_BYTES)
            self.check_file(size)
            require(os.write(self.fd, frame) == len(frame))
            os.fsync(self.fd)
            self.check_file(size + len(frame))
            self.expected.extend(frame)
            self.sequence = sequence
        except (OSError, EvidenceError) as exc:
            self.failed = True
            raise EvidenceError('cleanup evidence unavailable') from exc

    def seal(self, outcome):
        self.append('stand', 'terminal', outcome)
        self.sealed = True
        try:
            os.fsync(self.fd)
            self.check_file(len(self.expected))
            offset = 0
            while offset < len(self.expected):
                data = os.pread(self.fd, len(self.expected) - offset, offset)
                require(data and data == self.expected[offset:offset + len(data)])
                offset += len(data)
            require(not os.pread(self.fd, 1, offset))
            self.check_file(offset)
        except (OSError, EvidenceError) as exc:
            self.failed = True
            raise EvidenceError('cleanup evidence unavailable') from exc

    def close(self):
        try:
            if self.fd >= 0:
                fd, self.fd = self.fd, -1
                os.close(fd)
        finally:
            if self.dirfd >= 0:
                fd, self.dirfd = self.dirfd, -1
                os.close(fd)
