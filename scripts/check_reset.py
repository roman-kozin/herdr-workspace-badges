"""Reset exercise with manual input or a private PTY."""

import json
import os
import selectors
import stat
import subprocess
import time
from contextlib import ExitStack

import check_go_hooks as go
import check_sessions as bench


def expected(spaces, panes, pinned=None):
    view = go.refresh_expected(spaces, panes)
    if pinned is not None:
        view['workspaces'][pinned][1]['wsb_state'] = '7:pinned'
    return view


def fixture(s, count):
    go.blank(s)
    spaces, panes = {}, {}
    pinned = None
    for i in range(count):
        wid, pid = go.create(s, spaces, panes, 7 if i == 0 else None)
        go.control(s, spaces, panes, wid, pid)
        if i == 0:
            pinned = wid
            for kind, ident in (('workspace', wid), ('pane', pid)):
                tokens = {'wsb_07': '■'}
                if kind == 'workspace':
                    tokens['wsb_state'] = '7:pinned'
                reply = s.rpc(f'{kind}.report_metadata', {f'{kind}_id': ident, 'source': go.PLUGIN,
                                                          'tokens': tokens})
                go.require(reply['type'] == 'ok', 'reset-seed')
    return spaces, panes, pinned


def prompt_bytes(path, pins):
    return (f'Reset target: {json.dumps(str(path))}\nWorkspace roots: 2; pinned: {pins}\n'
            'Allocation: random (manual CLI)\n'
            'All pins in this session will be removed. Type RESET to continue:\n').encode()


def invoke(s, binary, deadline, *, prompt=b'', reply=b''):
    # Manual mode inherits fd 0 without changing its terminal attributes.
    automatic = bool(prompt)
    go.require(automatic or os.isatty(0), 'reset-stdin-tty')
    bench.check_interrupt()
    started = time.monotonic()
    end = min(deadline, started + (20 if automatic else 120))
    prompt_end = min(end, started + 10)
    with ExitStack() as stack:
        streams = stack.enter_context(selectors.DefaultSelector())
        master = slave = None
        if automatic:
            master, slave = os.openpty()
            stack.callback(os.close, master)
            stack.callback(os.close, slave)
            go.require(os.isatty(slave), 'reset-pty-slave')
            os.set_blocking(master, False)
        child = subprocess.Popen([str(binary), 'reset'], cwd=s.root, stdin=slave,
                                 env=dict(s.env, HERDR_SOCKET_PATH=str(s.paths[0])),
                                 stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        try:
            assert child.stdout is not None and child.stderr is not None
            stdout, stderr = child.stdout.fileno(), child.stderr.fileno()
            output = {stdout: bytearray(), stderr: bytearray()}
            for pipe in output:
                streams.register(pipe, selectors.EVENT_READ)
            while streams.get_map():
                bench.check_interrupt()
                left = (prompt_end if automatic and reply else end) - time.monotonic()
                go.require(left > 0, 'reset-tty-timeout')
                events = streams.select(min(left, 0.1))
                for key, _ in events:
                    pipe = key.fd
                    chunk = os.read(pipe, 4096)
                    if not chunk:
                        go.require(not (automatic and reply and pipe == stderr), 'reset-prompt-eof')
                        streams.unregister(pipe)
                        continue
                    output[pipe].extend(chunk)
                    go.require(len(output[pipe]) <= 4096, 'reset-output-limit')
                    if automatic:
                        go.require(pipe != stdout, 'reset-unexpected-stdout')
                        if reply:
                            go.require(prompt.startswith(output[stderr]), 'reset-prompt-mismatch')
                    elif pipe == stderr:
                        remaining = memoryview(chunk)
                        while remaining:
                            remaining = remaining[os.write(2, remaining):]
                if automatic and reply and output[stderr] == prompt:
                    bench.check_interrupt()
                    go.require(time.monotonic() < prompt_end, 'reset-tty-timeout')
                    # Reject queued bytes/EOF before the single write; no grace-period guess.
                    if streams.select(0):
                        continue
                    go.require(child.poll() is None, 'reset-prompt-eof')
                    assert master is not None
                    go.require(os.write(master, reply) == len(reply), 'reset-pty-short-write')
                    reply = b''
            code = child.wait(timeout=max(0, end - time.monotonic()))
            bench.check_interrupt()
            return code, bytes(output[stdout]), bytes(output[stderr])
        finally:
            try:
                if child.poll() is None:
                    if automatic:
                        child.terminate()
                        try:
                            child.wait(timeout=1)
                        except subprocess.TimeoutExpired:
                            child.kill()
                            child.wait(timeout=3)
                    else:
                        child.kill()
                        child.wait(timeout=3)
            except (OSError, subprocess.TimeoutExpired):
                s.retain_profile = True
                raise go.StandError('reset-cli-cleanup-unconfirmed') from None
            finally:
                for pipe in (child.stdout, child.stderr):
                    if pipe is not None:
                        pipe.close()


def exercise(a, b, binary, deadline, *, pty=False):
    sessions = (a, b)
    config = a.root / 'c/herdr/config.toml'
    registry = config.with_name('plugins.json')
    go.owned(a.root, config)
    original = config.read_bytes()
    identities = [(s.process.pid, tuple(s.paths), tuple(s.sockets),
                   tuple(go.owned(s.root, path.parent, directory=True) for path in s.paths)) for s in sessions]
    go.require(a.root == b.root and a.process.pid != b.process.pid
               and len({path for _, paths, _, _ in identities for path in paths}) == 4
               and len({inode for _, _, sockets, _ in identities for inode in sockets}) == 4,
               'reset-endpoint-overlap')

    def read():
        bench.check_interrupt()
        go.require(time.monotonic() < deadline, 'reset-scenario-timeout')
        go.owned(a.root, config)
        go.require(config.read_bytes() == original and not os.path.lexists(registry), 'reset-config-or-registry')
        views = []
        for s, (pid, paths, sockets, parents) in zip(sessions, identities, strict=True):
            for path, parent in zip(paths, parents, strict=True):
                info = path.parent.lstat()
                go.require(path.parent.resolve(strict=True) == path.parent and path.parent.is_relative_to(a.root)
                           and info.st_uid == os.getuid() and stat.S_ISDIR(info.st_mode)
                           and not info.st_mode & 0o022 and bench.identity(info) == parent, 'reset-socket-parent')
            go.require((s.process.pid, tuple(s.paths), tuple(s.socket_identities())) == (pid, paths, sockets),
                       'reset-endpoint-changed')
            reply = s.rpc('plugin.list')
            go.require(reply.get('type') == 'plugin_list' and reply.get('plugins') == [], 'reset-registry')
            views.append(go.refresh_view(bench.snapshot(s)))
            bench.check_interrupt()
            go.require(time.monotonic() < deadline, 'reset-scenario-timeout')
        go.owned(a.root, config)
        go.require(config.read_bytes() == original and not os.path.lexists(registry), 'reset-config-or-registry')
        return tuple(views)

    read()
    spaces, panes, pinned = fixture(a, 2)
    bs, bp, bpin = fixture(b, 1)
    before_a, before_b = expected(spaces, panes, pinned), expected(bs, bp, bpin)
    go.require(len(spaces) == len(panes) == 2 and len(bs) == len(bp) == 1
               and len(before_a['tabs']) == 2 and len(before_b['tabs']) == 1
               and read() == (before_a, before_b), 'reset-fixture-readback')
    collision = bool(spaces.keys() & bs.keys() and panes.keys() & bp.keys())
    print(f"{'PASS' if collision else 'SKIP'} Reset A/B ID collision", flush=True)
    previous = before_a
    for text, code, pins in (('NO', 1, 1), ('RESET', 0, 1), ('RESET', 0, 0)):
        prompt = prompt_bytes(a.paths[0], pins)
        if pty:
            actual, stdout, stderr = invoke(a, binary, deadline, prompt=prompt, reply=(text + '\n').encode())
        else:
            print(f'Type {text} and press Enter after the prompt.', flush=True)
            actual, stdout, stderr = invoke(a, binary, deadline)
        view, other = read()
        go.require(other == before_b, 'reset-readback-B')
        if code:
            go.require(view == before_a, 'reset-cancel-readback')
            result = 'badges: Reset cancelled; no metadata written'
        else:
            go.require(go.learn_refresh(view, spaces, panes, spaces), 'reset-readback-A')
            result = 'Reset complete: no changes needed.' if view == previous else 'Reset complete.'
        go.require((actual, stdout, stderr) == (code, b'', prompt + (result + '\n').encode()), 'reset-cli-contract')
        previous = view
        print(f'PASS {result}', flush=True)
    print('PASS Reset readback: A assignments, B isolation, shared TOML and registry', flush=True)
