"""One private Herdr TUI for manual Change Badge UX; no automated verdict."""

import argparse
import json
import os
import re
import select
import shutil
import signal
import stat
import subprocess
import sys
import tempfile
from pathlib import Path

import check_go_hooks as hooks
import check_production_popup as popup
import check_sessions as bench
import popup_exit
from check_worktrees import linked, primary
from preview_badges import CONTRAST, attach, git_fixture

GO = Path('/opt/homebrew/Cellar/go/1.26.1/libexec/bin/go')
GO_SHA = '46a15c0bf6c9bfb4a4c8e8acd32790daafbf4384113700d878aac11b51d6fc4a'
HERDR_SHA = 'fb77c2232a05a8035421382c894392f4174e4e38a18e48af3dd0290157c3a7e2'
GIT = Path('/usr/bin/git')
XCODE = Path('/usr/bin/xcode-select')
POSTCHECK_ROLES = frozenset({'root', 'tool', 'build', 'config', 'manifest', 'registry', 'checkout'})


def require_unchanged(condition, message, *, postcheck_role=None):
    if postcheck_role is None:
        bench.require(condition(), message)
        return
    role = postcheck_role if postcheck_role in POSTCHECK_ROLES else 'scope'
    try:
        unchanged = condition()
    except Exception:  # noqa: BLE001 — incomplete evidence, never expose raw errors.
        raise hooks.StandError(f'{role}/unknown') from None
    if not unchanged:
        outcome = 'mismatch' if role != 'scope' else 'unknown'
        raise hooks.StandError(f'{role}/{outcome}')


def config_text():
    markers = ', '.join(f'{{ token = "$wsb_{i:02}", fg = "{color}" }}'
                        for i, color in enumerate(CONTRAST, 1))
    return 'onboarding = false\n' + popup.CONFIG + f'''
[ui.sidebar.spaces]
rows = [["state_icon", {markers}, "workspace"], ["branch", "git_status"]]
[ui.sidebar.agents]
rows = [["state_icon", {markers}, "machine", "workspace", "tab"], ["agent"]]
'''


def manifest_text(fixture, binary, picker=None):
    argv = json.dumps([str(binary)])
    text = popup.fixture_text(fixture, binary)
    if picker is not None:
        entry = json.dumps([str(binary), 'badge-picker'])
        bench.require(text.count(entry) == 1, 'unexpected picker fixture argv')
        text = text.replace(entry, json.dumps([str(picker), 'badge-picker']))
    return (text
            + ''.join(f'\n[[events]]\non = "{event}"\ncommand = {argv}\n'
                      for event in (*hooks.CREATE, 'worktree.created'))
            + '\n[[actions]]\nid = "refresh"\ntitle = "Refresh"\n'
            + f'command = {json.dumps([str(binary), "refresh"])}\n')


def build(root, env, tracked):
    folder = root / 'build'
    folder.mkdir(mode=0o700)
    goenv = dict(env, GOENV='off', GOWORK='off', GOTOOLCHAIN='local', GOPROXY='off', GOSUMDB='off',
                 GOVCS='*:off', GOTELEMETRY='off', GOFLAGS='-mod=vendor', CGO_ENABLED='0',
                 GOCACHE=str(folder / 'cache'), GOPATH=str(folder / 'path'), GOMODCACHE=str(folder / 'mod'))

    def go(*args, seconds=5):
        return popup.command([GO, *args], goenv, popup.PROJECT, seconds).strip()

    bench.require(go('version').split()[2:3] == [b'go1.26.1'], 'unexpected Go version')
    telemetry = Path(os.fsdecode(go('env', 'GOTELEMETRYDIR')))
    bench.require(telemetry.is_absolute() and telemetry.resolve() == telemetry and telemetry.is_relative_to(root),
                  'Go telemetry directory not private')
    go('telemetry', 'off')
    bench.require(go('telemetry') == b'off', 'Go telemetry not off')
    tools = Path(os.fsdecode(go('env', 'GOTOOLDIR')))
    bench.require(tools.is_relative_to(GO.parent.parent), 'Go tool directory not pinned')
    for name in ('asm', 'compile', 'link'):
        path = tools / name
        tracked[path] = ('tool', popup.physical(path))
    binary = folder / 'herdr-workspace-badges'
    go('build', '-trimpath', '-buildvcs=false', '-o', binary, './cmd/herdr-workspace-badges', seconds=120)
    tracked[binary] = ('build', popup.physical(binary))
    return binary


def picker_file(path, binary):
    info = path.lstat()
    bench.require(path.resolve(strict=True) == path and stat.S_ISREG(info.st_mode)
                  and info.st_uid == os.geteuid() and stat.S_IMODE(info.st_mode) == 0o500
                  and info.st_nlink == 1 and bench.identity(info) != bench.identity(binary.lstat()),
                  'unsafe picker copy')
    return bench.identity(info)


def copy_picker(root, binary, digest):
    picker = root / 'badge-picker'
    with binary.open('rb') as source, picker.open('xb') as target:
        shutil.copyfileobj(source, target)
        os.fchmod(target.fileno(), 0o500)
    identity = picker_file(picker, binary)
    bench.require(popup.physical(picker) == digest and picker_file(picker, binary) == identity,
                  'picker copy mismatch')
    return picker, identity


class PickerWatch:
    def __init__(self, server, picker, lib, queue):
        self.server, self.picker, self.lib, self.queue = server, picker, lib, queue
        bench.require(server.poll() is None, 'picker server not live')
        self.server_id = lib.identity(server.pid, os.getpid())
        self.pid = self.rss = None
        self.observed = self.done = False

    def check_server(self):
        bench.require(self.server.poll() is None
                      and self.lib.identity(self.server.pid, os.getpid()) == self.server_id,
                      'picker server changed')

    def identities(self):
        self.check_server()
        found = self.lib.identities(self.server, self.picker)
        self.check_server()
        return found

    def tick(self, client):
        if self.done:
            return
        try:
            if client.poll() is not None:
                self.done = True
            elif self.pid is not None:
                self.check_exit(client)
            else:
                before = self.identities()
                if not before:
                    return
                self.pid = popup_exit.arm(self.identities_for(before), self.queue)
                self.sample(client, before)
        except Exception:  # noqa: BLE001 — observation must never interrupt the manual scene.
            self.done = True

    def identities_for(self, before):
        def stable():
            current = self.identities()
            bench.require(current == before, 'picker identity changed')
            return current
        return stable

    def check_exit(self, client):
        if popup_exit.exited(self.queue, self.pid, 0):
            self.check_server()
            self.observed = client.poll() is None
            self.done = True
        return self.done

    def sample(self, client, before):
        stable = self.identities_for(before)
        try:
            stable()
        except (OSError, bench.CheckError):
            return
        if self.check_exit(client) or client.poll() is not None:
            return
        try:
            rss = self.lib.resident_bytes(self.pid)
            stable()
        except (OSError, bench.CheckError):
            # The armed NOTE_EXIT remains useful even when the single RSS attempt fails.
            return
        if not self.check_exit(client) and client.poll() is None:
            self.rss = rss


def attach_observed(session, picker):
    watcher = queue = None
    try:
        try:
            queue = select.kqueue()
            watcher = PickerWatch(session.process, picker, popup_exit.Libproc(), queue)
        except Exception:  # noqa: BLE001 — unavailable observation is not a scene failure.
            watcher = None
        if watcher is None:
            attach(session)
        else:
            attach(session, watch_client=watcher.tick)
    finally:
        if queue is not None:
            try:
                queue.close()
            except Exception:  # noqa: BLE001 — cannot certify the observation; continue cleanup.
                watcher = None
    return watcher


def ready_marker(session, workspace, pane, slot=None, *, linked_to=None):
    def markers(row):
        return {key: value for key, value in (row['tokens'] or {}).items() if key.startswith('wsb_')}

    def ready():
        view = popup.project(session)
        space = markers(view['workspaces'][workspace])
        parent = space if linked_to is None else markers(view['workspaces'][linked_to])
        actual = hooks.graphical_auto(parent)
        if actual is None or slot is not None and actual != slot:
            return None
        marker = hooks.graphical_marker(actual)
        target = view['panes'][pane]
        if (parent == (marker | {'wsb_state': f'{actual}:auto'}) and (linked_to is None or not space)
                and target['workspace_id'] == workspace and markers(target) == marker):
            return actual
        return None

    return popup.bounded(ready, 12, 'fixture hook markers not ready')


def seed(session):
    repo, verify = git_fixture(session)
    atlas, pane = primary(session, repo, 'Atlas')
    atlas_slot = ready_marker(session, atlas, pane)
    control = session.root / 'control'
    control.mkdir(mode=0o700)
    boreal, pane = primary(session, control, 'Boreal')
    boreal_slot = ready_marker(session, boreal, pane)
    bench.require(hooks.balanced_small([atlas_slot, boreal_slot]), 'fixture badges not balanced')
    (child, pane), _ = linked(session, atlas, verify, 'Atlas-linked')
    ready_marker(session, child, pane, atlas_slot, linked_to=atlas)
    workspaces = popup.project(session)['workspaces']
    parent, member = (workspaces[wid]['worktree'] for wid in (atlas, child))
    bench.require(set(workspaces) == {atlas, boreal, child}
                  and parent['is_linked_worktree'] is False and member['is_linked_worktree'] is True
                  and parent['repo_key'] and parent['repo_key'] == member['repo_key'], 'fixture ownership not confirmed')
    popup.focus(session, atlas)


def run(herdr, revision, *, observe_picker=False):
    progress = popup.Progress()
    root = Path(tempfile.mkdtemp(prefix='wm-', dir='/private/tmp'))
    session = None
    postcheck = None
    tracked = {}
    picker = picker_identity = watcher = None
    try:
        progress.stage = 'private-root'
        info = root.lstat()
        bench.require(root.resolve(strict=True) == root and stat.S_ISDIR(info.st_mode)
                      and stat.S_IMODE(info.st_mode) == 0o700 and info.st_uid == os.geteuid(), 'invalid private root')
        initial = bench.identity(info)
        env = hooks.profile_env(root)
        env.update(GIT_OPTIONAL_LOCKS='0', GIT_TERMINAL_PROMPT='0', GIT_CEILING_DIRECTORIES=str(root), LC_ALL='C')
        progress.stage = 'inputs'
        for tool in (herdr, GO, GIT, XCODE, Path(sys.executable).resolve(), Path('/bin/sh')):
            tracked[tool] = ('tool', popup.physical(tool))
        bench.require(tracked[herdr][1].hex() == HERDR_SHA and tracked[GO][1].hex() == GO_SHA, 'pinned tool SHA mismatch')
        developer = Path(os.fsdecode(popup.command([XCODE, '-p'], env, root, 5).strip()))
        native_git = developer / 'usr/bin/git'
        tracked[native_git] = ('tool', popup.physical(native_git))
        checkout = popup.repository(native_git, env, revision)

        def guard(*, final=False):
            require_unchanged(lambda: root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial,
                              'private root changed', postcheck_role='root' if final else None)
            for path, (role, digest) in tracked.items():
                require_unchanged(lambda path=path, digest=digest: popup.physical(path) == digest, 'stand input SHA changed',
                                  postcheck_role=role if final else None)
            if picker is not None:
                require_unchanged(lambda: picker_file(picker, binary) == picker_identity, 'picker copy changed',
                                  postcheck_role='build' if final else None)

        def verify(*, final=False):
            guard(final=final)
            require_unchanged(lambda: popup.repository(native_git, env, revision) == checkout,
                              'checkout manifest changed', postcheck_role='checkout' if final else None)

        def verify_final():
            verify(final=True)

        postcheck = verify_final

        progress.stage = 'build'
        binary = build(root, env, tracked)
        if observe_picker:
            picker, picker_identity = copy_picker(root, binary, tracked[binary][1])
            tracked[picker] = ('build', tracked[binary][1])
        config = root / 'c/herdr/config.toml'
        config.parent.mkdir(mode=0o700)
        config.write_text(config_text(), encoding='ascii')
        env['HERDR_CONFIG_PATH'] = str(config)
        manifest = binary.with_name('herdr-plugin.toml')
        with manifest.open('x', encoding='ascii') as stream:
            stream.write(manifest_text(popup.MANIFEST.read_text(encoding='ascii'), binary, picker))
        for role, path in (('config', config), ('manifest', manifest)):
            tracked[path] = (role, popup.physical(path))

        verify()
        print(f'checkout manifest {checkout}; production binary {tracked[binary][1].hex()}', flush=True)
        progress.stage = 'server'
        bench.require(bench.binary_version(herdr, env, root) == '0.9.5', 'expected Herdr 0.9.5')
        session = bench.Session(herdr, root, env, 'M', '0.9.5')
        session.ready()
        progress.stage = 'registration'
        view = popup.project(session)
        bench.require(not any(view[kind] for kind in ('workspaces', 'tabs', 'panes')), 'initial server not empty')
        registry = root / 'c/herdr/plugins.json'
        bench.require(not os.path.lexists(registry), 'private registry already exists')
        entry = bench.result_payload(session.rpc('plugin.link', {'path': str(manifest), 'enabled': True}),
                                     'plugin_linked', 'plugin')
        bench.require(entry['plugin_id'] == popup.PLUGIN and entry['manifest_path'] == str(manifest)
                      and entry['enabled'] is True and not entry.get('warnings'), 'private link not confirmed')
        tracked[registry] = ('registry', popup.physical(registry))
        progress.stage = 'workspaces'
        seed(session)
        progress.stage = 'attach'
        guard()
        session.check_ping()
        print('Change Badge: Ctrl+B, then F12. Cancel popup: Esc. Detach: Ctrl+B, then q.\n'
              'Only fixture workspaces: no personal commands or secrets. No automatic UX verdict.', flush=True)
        if observe_picker:
            print('Open once, hold the picker open for a few seconds, close it and wait before detaching.', flush=True)
            watcher = attach_observed(session, picker)
        else:
            attach(session)
    except Exception as exc:  # noqa: BLE001 — classify without exposing private data.
        progress.record(exc)
    finally:
        if session is not None:
            try:
                hooks.stop(session)
            except Exception as exc:  # noqa: BLE001 — preserve failure and still check inputs.
                progress.cleanup.append(('server-stop', hooks.reason(exc)))
                progress.close('server-fallback', popup.stop_child, session.process, progress, 'server-a')
        interrupted, bench.interrupted = bench.interrupted, None
        try:
            if postcheck is not None:
                progress.close('postcheck', postcheck)
        finally:
            bench.interrupted = interrupted
            print(f'Private profile retained (do not reuse): {root}', flush=True)
        progress.close('interrupt', bench.check_interrupt)
    if observe_picker:
        if progress.primary or progress.cleanup:
            watcher = None
        rss = f'{watcher.rss} bytes (one sample)' if watcher is not None and watcher.rss is not None else 'unknown'
        outcome = 'observed before detach' if watcher is not None and watcher.observed else 'unknown'
        print(f'Picker RSS: {rss}\nPicker exit: {outcome}', flush=True)
    if progress.primary:
        stage, reason = progress.primary
        print(f'FAIL manual [{stage}]: {reason}', flush=True)
    for stage, reason in progress.cleanup:
        print(f'FAIL cleanup [{stage}]: {reason}', flush=True)
    if progress.primary or progress.cleanup:
        print('Stop; do not retry. If your terminal is broken after a crash, use stty sane.', flush=True)
        return 1
    print('Detached; scoped cleanup verified. Report manual observations, not live automation PASS.', flush=True)
    return 0


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--herdr', type=Path, required=True, help='physical absolute pinned Herdr executable')
    parser.add_argument('--revision', required=True, help='separately approved clean checkout HEAD')
    parser.add_argument('--approved-offline-live', action='store_true', help='attest live approval and external network sandbox')
    parser.add_argument('--observe-picker', action='store_true', help='sample one picker RSS and witness its exit')
    args = parser.parse_args()
    if not (args.approved_offline_live and re.fullmatch('[0-9a-f]{40}', args.revision)):
        parser.error('requires separate live approval, network sandbox and exact revision')
    if (sys.platform != 'darwin' or os.environ.get('TERM_PROGRAM') != 'ghostty'
            or not all(os.isatty(fd) for fd in (0, 1, 2)) or any(k.startswith('HERDR_') for k in os.environ)):
        parser.error('use an ordinary Ghostty TTY on Darwin outside Herdr')
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    old = os.umask(0o077)
    try:
        try:
            return run(args.herdr, args.revision, observe_picker=args.observe_picker)
        except (OSError, subprocess.SubprocessError):
            print('FAIL manual: preflight or IO error; stop, do not retry.', flush=True)
            return 1
    finally:
        os.umask(old)


if __name__ == '__main__':
    raise SystemExit(main())
