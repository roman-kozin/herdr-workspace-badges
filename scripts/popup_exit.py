"""Darwin exit witness for one identified direct child; never signals it."""

import ctypes
import os
import select
import struct
import time

import check_sessions as bench


class Unarmed(bench.CheckError):
    """No safe exit witness was established before input."""


class Libproc:
    def __init__(self):
        lib = ctypes.CDLL('/usr/lib/libproc.dylib', use_errno=True)
        self.children = lib.proc_listchildpids
        self.children.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_int]
        self.path = lib.proc_pidpath
        self.path.argtypes = [ctypes.c_int, ctypes.c_void_p, ctypes.c_uint32]
        self.info = lib.proc_pidinfo
        self.info.argtypes = [ctypes.c_int, ctypes.c_int, ctypes.c_uint64, ctypes.c_void_p, ctypes.c_int]

    def identity(self, pid, ppid):
        # SDK 15.4 arm64/x86_64: sizeof and offsets verified in docs/POPUP_STAND.md.
        info = ctypes.create_string_buffer(136)
        if self.info(pid, 3, 0, info, len(info)) != len(info):
            raise Unarmed('child disappeared or identity unavailable')
        observed, parent = struct.unpack_from('=II', info, 12)
        sec, usec = struct.unpack_from('=QQ', info, 120)
        if (observed, parent) != (pid, ppid) or sec == 0 or usec >= 1_000_000:
            raise Unarmed('child identity drift')
        return pid, parent, sec, usec

    def resident_bytes(self, pid):
        # Darwin SDK 15.4, arm64/x86_64: proc_taskinfo size 96, resident size at offset 8.
        info = ctypes.create_string_buffer(96)
        if self.info(pid, 4, 0, info, len(info)) != len(info):
            raise Unarmed('task info unavailable')
        virtual, resident = struct.unpack_from('=QQ', info)
        if not 0 < resident <= virtual:
            raise Unarmed('invalid resident size')
        return resident

    def full_identity(self, pid, ppid):
        before = self.identity(pid, ppid)
        try:
            pgid, sid = os.getpgid(pid), os.getsid(pid)
        except OSError as exc:
            raise Unarmed('group or session unavailable') from exc
        if min(pgid, sid) <= 0 or self.identity(pid, ppid) != before:
            raise Unarmed('child identity drift')
        return pid, ppid, pgid, sid, before[2], before[3]

    def identities(self, server, binary):
        if server.poll() is not None or server.pid <= 1:
            raise Unarmed('server not an owned live child')
        server_id = self.identity(server.pid, os.getpid())
        pids = (ctypes.c_int * 256)()
        size = ctypes.sizeof(pids)
        count = self.children(server.pid, pids, size)  # libproc returns number of PIDs, not bytes.
        if not 0 < count < len(pids):
            raise Unarmed('direct-child enumeration empty, denied or truncated')
        matches = []
        for pid in pids[:count]:
            if pid <= 1:
                raise Unarmed('invalid direct child')
            identity = self.identity(pid, server.pid)
            path = ctypes.create_string_buffer(4096)
            if self.path(pid, path, len(path)) <= 0:
                raise Unarmed('direct child path unavailable')
            if path.value == os.fsencode(binary):
                full = self.full_identity(pid, server.pid)
                if full[:2] + full[4:] != identity:
                    raise Unarmed('picker identity changed during path check')
                matches.append(full)
        if server.poll() is not None or self.identity(server.pid, os.getpid()) != server_id:
            raise Unarmed('server identity changed during enumeration')
        return matches


def arm(identities, queue):
    before = identities()
    if len(before) != 1:
        raise Unarmed('picker absent or ambiguous')
    pid = before[0][0]
    try:
        queue.control([select.kevent(pid, filter=select.KQ_FILTER_PROC,
                                     flags=select.KQ_EV_ADD | select.KQ_EV_ONESHOT,
                                     fflags=select.KQ_NOTE_EXIT)], 0, 0)
        if identities() != before or queue.control([], 1, 0):
            raise Unarmed('picker changed or exited during arming')
    except OSError as exc:
        raise Unarmed('cannot arm picker exit witness') from exc
    return pid


def exited(queue, pid, timeout):
    end = time.monotonic() + timeout
    while True:
        events = queue.control([], 1, max(0, min(0.1, end - time.monotonic())))
        if events:
            item = events[0]
            bench.require(item.ident == pid and item.filter == select.KQ_FILTER_PROC
                          and item.fflags & select.KQ_NOTE_EXIT and not item.flags & select.KQ_EV_ERROR,
                          'unexpected picker exit event')
            return True
        if time.monotonic() >= end:
            return False
        bench.check_interrupt()
