"""Manual Herdr 0.9.5 Go hook smoke test (macOS arm64, Ghostty outside Herdr)."""

import argparse
import json
import os
import platform
import shutil
import signal
import stat
import subprocess
import tempfile
import time
from collections import Counter
from pathlib import Path

import check_sessions as bench
from check_hooks import read_json, wait_group
from check_lifecycle import owned
from check_worktrees import linked
from preview_badges import git_fixture

CREATE = ("workspace.created", "pane.created")

PLUGIN = "wsb-go-check"
CONTROL = "check_control"


class StandError(bench.CheckError):
    """Only fixed diagnostics assigned by this driver, never RPC text."""


def require(ok, tag):
    if not ok:
        raise StandError(tag)


def reason(exc):
    if isinstance(exc, (StandError, bench.ProtocolMismatch)):
        return str(exc)
    if isinstance(exc, (TimeoutError, subprocess.TimeoutExpired)):
        return "timeout"
    if isinstance(exc, bench.RpcError):
        return "rpc-refused"
    if isinstance(exc, bench.CheckError):
        # Session.rpc emits these two fixed suffixes for its own time budget.
        if str(exc).endswith((": request timeout", ": response timeout")):
            return "timeout"
        return "isolation-or-api-check"
    if isinstance(exc, subprocess.CalledProcessError):
        return "child-failed"
    return "io-or-wire"


def manifest(binary, scenario="smoke"):
    argv = json.dumps([str(binary)])
    events = () if scenario in ("startup", "clear", "clear-cli", "doctor") else CREATE + (
        ("worktree.created",) if scenario == "linked" else ("pane.moved",) if scenario == "smoke" else ())
    startup = f'\n[[startup]]\ncommand = {argv}\n' if scenario == "startup" else ""
    actions = {"refresh": ("refresh",), "clear": ("refresh", "clear"), "clear-cli": ("refresh", "clear"),
               "doctor": ("refresh", "doctor")}.get(scenario, ())
    action = ''.join(f'\n[[actions]]\nid = "{name}"\ntitle = "{name.title()}"\n'
                     f'command = {json.dumps([str(binary), name])}\n' for name in actions)
    return (f'id = "{PLUGIN}"\nname = "Go badge probe"\nversion = "0.1.0"\n'
            'min_herdr_version = "0.9.5"\nplatforms = ["macos"]\n'
            + ''.join(f'\n[[events]]\non = "{event}"\ncommand = {argv}\n'
                      for event in events) + startup + action)


def executable(path):
    bench.require(path.is_absolute(), "executable-path")
    try:
        path = path.resolve(strict=True)
        bench.require(path.is_file() and os.access(path, os.X_OK), "executable-unavailable")
    except OSError:
        raise bench.CheckError("executable-unavailable") from None
    return path


def register(s, binary, scenario="smoke", *, manifest_text=None):
    root = s.root
    registry = root / "c/herdr/plugins.json"
    state = root / "s/herdr/plugins" / PLUGIN
    config = root / "c/herdr/plugins/config" / PLUGIN
    for p in (registry, state, config):
        bench.require(p.resolve() == p and not os.path.lexists(p), "profile-not-empty")
    lock = registry.with_name(".plugins.lock")
    if os.path.lexists(lock):
        owned(root, lock)
    owned(root, binary.parent, directory=True)
    owned(root, binary)
    path = binary.parent / "herdr-plugin.toml"
    with path.open("x", encoding="utf-8") as f:
        f.write(manifest(binary, scenario) if manifest_text is None else manifest_text)
    result = s.rpc("plugin.link", {"path": str(path), "enabled": True})
    entry = bench.result_payload(result, "plugin_linked", "plugin")
    for p in (registry, state, config):
        bench.require(p.resolve(strict=True) == p and p.stat().st_uid == os.getuid(), "profile-routing")
    bench.require(registry.is_file() and state.is_dir() and config.is_dir(), "profile-types")
    rows = read_json(registry)
    bench.require(isinstance(rows, list) and len(rows) == 1, "registry-count")
    for item in (entry, rows[0]):
        bench.require(item["plugin_id"] == PLUGIN and item["enabled"] is True
                      and item["source"]["kind"] == "local" and not item.get("warnings")
                      and item["manifest_path"] == str(path) and item["plugin_root"] == str(binary.parent),
                      "registry-entry")


GO_DIAGNOSTICS = {
    "expected a Herdr hook invocation without arguments": "argv",
    "expected a Herdr hook invocation without arguments or the Refresh action": "argv",
    "expected a Herdr hook, Refresh/Clear action, or clear [--all]": "argv",
    "invalid hook context": "context",
    "unsafe or busy session lock": "lock",
    "unsafe, changed or disconnected API endpoint": "endpoint",
    "unresolved assignment, projection, role or token capacity; skipped disputed data": "plan-unresolved",
    "metadata or membership changed before patch": "prepatch-stale",
    "API disconnected or changed; patch outcome unknown": "patch-endpoint",
    "patch failed; readback unavailable": "patch-readback-unavailable",
    "patch failed; state reread, no rollback": "patch-refused",
    "disappearance replan limit reached": "patch-replan-limit",
    "patch readback differed from expected state": "readback-mismatch",
    **{f"{phase}: {message}": f"{tag}-{cause}"
       for phase, tag in (("snapshot", "snapshot"), ("prepatch snapshot", "prepatch"), ("readback", "readback"))
       for message, cause in (("invalid API response", "wire"), ("API rejected request", "rpc"),
                              ("unsafe, changed or disconnected API endpoint", "endpoint"))},
}


def diagnostic(row):
    status, code, error = row.get("status"), row.get("exit_code"), row.get("error")
    if status == "succeeded" and type(code) is int and code == 0:
        return "ok"
    if status == "running" and code is None:
        return "pending"
    if status != "failed":
        return "unknown"
    if type(code) is int and code == 1 and error is None:
        stderr = row.get("stderr")
        if isinstance(stderr, str) and stderr.startswith("badges: ") and stderr.endswith("\n"):
            text = stderr[len("badges: "):-1]
            prefix = "reconciliation incomplete after confirmed writes: "
            tag = GO_DIAGNOSTICS.get(text.removeprefix(prefix))
            if tag is not None:
                return f"partial-{tag}" if text.startswith(prefix) else tag
    if code is None:
        if isinstance(error, str):
            if error.startswith("could not start plugin command: "):
                return "launch-thread"
            if error.startswith("could not start output reader: "):
                return "runtime-output-reader"
            return "launch-or-runtime"
        return "exit-code-unavailable"
    return "unknown"


def logs(s):
    result = s.rpc("plugin.log.list", {"plugin_id": PLUGIN, "limit": 20})
    rows = result["logs"]
    require(result["type"] == "plugin_log_list" and isinstance(rows, list) and len(rows) < 20
            and all(isinstance(row, dict) and row.get("plugin_id") == PLUGIN and not row.get("action_id") for row in rows), "hook-log-invalid")
    entries = {row["log_id"]: (row["event"], row["status"], row.get("exit_code"), row["command"], diagnostic(row))
               for row in rows}
    bench.require(len(entries) == len(rows), "hook-log-duplicate")
    return entries


def settle(s, before, phase, events, binary, check, seconds=12, *, burst=False):
    deadline = time.monotonic() + seconds
    expected_events = Counter(events)
    stable, since = None, 0.0
    fresh, observed, failed, readback = [], False, False, "not-checked"
    overlap = False
    try:
        while time.monotonic() < deadline:
            bench.check_interrupt()
            current = logs(s)
            fresh = [value for key, value in current.items() if key not in before]
            require(all(current.get(key) == value for key, value in before.items()), "hook-log-changed")
            observed = True
            require(Counter(row[0] for row in fresh) <= expected_events, "hook-extra-invocation")
            require(all(row[3] == [str(binary)] for row in fresh), "hook-command-mismatch")
            overlap |= sum(status == "running" for _, status, _, _, _ in fresh) >= 2
            failed |= any(not (status == "running" and code is None
                               or status == "succeeded" and type(code) is int and code == 0)
                          for _, status, code, _, _ in fresh)
            if current != stable:
                stable, since = current, time.monotonic()
            if (len(fresh) == len(events) and all(row[1] != "running" for row in fresh)
                    and time.monotonic() - since >= 0.35 and time.monotonic() < deadline):
                readback = "unavailable"
                matches = check(bench.snapshot(s))
                if time.monotonic() < deadline and logs(s) == current and time.monotonic() < deadline:
                    readback = "match" if matches else "mismatch"
                    require(not failed, "hook-failed")
                    require(matches, "hook-readback")
                    print(f"PASS {phase}: Go hooks and independent readback", flush=True)
                    return current
            time.sleep(0.05)
        raise StandError("hook-failed-timeout" if failed else "hook-timeout")
    except (bench.CheckError, OSError, ValueError, TypeError, KeyError, AttributeError) as exc:
        for name in expected_events:
            rows = [r for r in fresh if r[0] == name]
            if not rows:
                status = "not-observed" if observed else "unknown"
                print(f"OBS {phase} {name} status={status}", flush=True)
            for _, status, code, cmd, tag in rows:
                status = status if status in ("running", "succeeded", "failed") else "unknown"
                exit_code = code if type(code) is int and 0 <= code <= 255 else "unavailable"
                if cmd != [str(binary)]:
                    tag = "command-mismatch"
                print(f"OBS {phase} {name} status={status} exit={exit_code} reason={tag}", flush=True)
        print(f"OBS {phase} readback={readback}", flush=True)
        raise StandError(f"{phase}:{reason(exc)}") from None
    finally:
        if burst:
            print(f"OBS overlap={'observed' if overlap else 'not-observed'}", flush=True)


def graphical_marker(slot):
    return {f"wsb_{(slot - 1) % 8 + 1:02d}": ("■", "▲", "◆", "▮")[(slot - 1) // 8]}


def graphical_auto(tokens):
    return next((slot for slot in range(1, 33) if tokens.get("wsb_state") == f"{slot}:auto"), None)


def balanced_small(slots):
    valid = [slot for slot in slots if slot is not None]
    return len(valid) == len(slots) == len({(slot - 1) % 8 for slot in valid}) == len({(slot - 1) // 8 for slot in valid})


def expected(data, spaces, panes, *, child=None):
    def index(rows, field):
        result = {r[field]: r for r in rows}
        bench.require(len(result) == len(rows), "readback-duplicate")
        return result

    def reserved(row):
        tokens = row.get("tokens", {})
        require(isinstance(tokens, dict), "readback-token-map")
        return {k: v for k, v in tokens.items() if k.startswith("wsb_")}

    w = index(data["workspaces"], "workspace_id")
    p = index(data["panes"], "pane_id")
    if w.keys() != spaces.keys() or p.keys() != panes.keys():
        return False
    resolved = {wid: (slot or graphical_auto(w[wid].get("tokens", {})), control)
                for wid, (slot, control) in spaces.items()}
    roots = [slot for wid, (slot, _) in resolved.items() if wid != child]
    if not balanced_small(roots):
        return False
    matches = (all(reserved(w[wid]) == ({} if wid == child else {"wsb_state": f"{slot}:auto", **graphical_marker(slot)})
                and w[wid].get("tokens", {}).get(CONTROL) == control
                and w[wid]["pane_count"] == sum(owner == wid for owner, *_ in panes.values())
                for wid, (slot, control) in resolved.items())
            and all((p[pid]["workspace_id"], p[pid]["terminal_id"], p[pid]["tab_id"]) == (wid, terminal, tab)
                    and reserved(p[pid]) == graphical_marker(resolved[wid][0])
                    and p[pid].get("tokens", {}).get(CONTROL) == control
                    for pid, (wid, terminal, tab, control) in panes.items()))
    if matches:
        spaces.update(resolved)
    return matches


def exercise(s, binary):
    snap = bench.snapshot(s)
    bench.require(not snap["workspaces"] and not snap["panes"] and not logs(s), "initial-state")
    spaces, panes, before = {}, {}, {}
    original = []
    for slot in (1, 2):
        result = s.rpc("workspace.create", {"cwd": str(s.root), "label": f"probe-{slot}"})
        w = bench.result_payload(result, "workspace_created", "workspace")
        p = bench.result_payload(result, "workspace_created", "root_pane")
        wid, pid = w["workspace_id"], p["pane_id"]
        bench.require(wid not in spaces and pid not in panes and p["workspace_id"] == wid, "create-target")
        spaces[wid] = (None, None)
        panes[pid] = (wid, p["terminal_id"], p["tab_id"], None)
        before = settle(s, before, f"create-{slot}", ("workspace.created", "pane.created"),
                        binary, lambda data: expected(data, spaces, panes))
        original.append((wid, pid))
    src, keep = original[0]
    dst, target = original[1]
    split = s.rpc("pane.split", {"target_pane_id": keep, "direction": "right"})
    p = bench.result_payload(split, "pane_info", "pane")
    old, terminal = p["pane_id"], p["terminal_id"]
    bench.require(old not in panes and p["workspace_id"] == src and terminal, "split-target")
    # Only an unrelated key is seeded; the split pane needs a real Go badge
    # before the move, otherwise the move only exercises adding a blank key.
    panes[old] = (src, terminal, p["tab_id"], None)
    before = settle(s, before, "split", ("pane.created",), binary, lambda data: expected(data, spaces, panes))
    for kind, ident in (("workspace", src), ("pane", old)):
        reply = s.rpc(f"{kind}.report_metadata", {f"{kind}_id": ident, "source": PLUGIN,
                                              "tokens": {CONTROL: "survive"}})
        bench.require(reply["type"] == "ok", "control-write")
    spaces[src] = (spaces[src][0], "survive")
    panes[old] = (src, terminal, p["tab_id"], "survive")
    bench.require(expected(bench.snapshot(s), spaces, panes), "control-readback")
    tab = panes[target][2]
    result = s.rpc("pane.move", {"pane_id": old, "destination": {"type": "tab", "tab_id": tab, "split": "right"}})
    move = bench.result_payload(result, "pane_move", "move_result")
    p = move["pane"]
    new = p["pane_id"]
    bench.require(move["changed"] is True and move["previous_pane_id"] == old and new not in panes
                  and p["workspace_id"] == dst and p["terminal_id"] == terminal and p["tab_id"] == tab, "move-target")
    del panes[old]
    panes[new] = (dst, terminal, tab, "survive")
    settle(s, before, "move", ("pane.moved",), binary, lambda data: expected(data, spaces, panes))


def add_pair(result, kind, spaces, panes, slot):
    w = bench.result_payload(result, kind, "workspace")
    p = bench.result_payload(result, kind, "root_pane")
    wid, pid = w["workspace_id"], p["pane_id"]
    require(wid not in spaces and p["workspace_id"] == wid, "create-target")
    add_pane(p, panes)
    spaces[wid] = (slot, None)
    return wid, pid


def add_pane(p, panes):
    pid, terminal, tab = (p[k] for k in ("pane_id", "terminal_id", "tab_id"))
    require(pid not in panes and tab and terminal and all(row[1] != terminal for row in panes.values()), "pane-target")
    panes[pid] = (p["workspace_id"], terminal, tab, None)


def create(s, spaces, panes, slot, cwd=None, *, label=None):
    bench.check_interrupt()
    result = s.rpc("workspace.create", {"cwd": str(cwd or s.root), "label": label or f"probe-{len(spaces) + 1}"})
    return add_pair(result, "workspace_created", spaces, panes, slot)


def control(s, spaces, panes, wid, pid):
    for kind, ident in (("workspace", wid), ("pane", pid)):
        reply = s.rpc(f"{kind}.report_metadata", {f"{kind}_id": ident, "source": PLUGIN,
                                              "tokens": {CONTROL: "survive"}})
        require(reply["type"] == "ok", "control-write")
    spaces[wid] = (spaces[wid][0], "survive")
    panes[pid] = (*panes[pid][:3], "survive")


def blank(s):
    require(not logs(s), "initial-log")
    view = bench.snapshot(s)
    require(not view["workspaces"] and not view["panes"], "initial-state")


def exercise_linked(s, binary):
    blank(s)
    repo, verify = git_fixture(s)
    spaces, panes = {}, {}
    primary, pp = create(s, spaces, panes, None, repo)
    before = settle(s, {}, "primary", CREATE, binary, lambda data: expected(data, spaces, panes))
    independent, ip = create(s, spaces, panes, None)
    before = settle(s, before, "independent", CREATE, binary, lambda data: expected(data, spaces, panes))
    control(s, spaces, panes, primary, pp)
    control(s, spaces, panes, independent, ip)
    initial = bench.snapshot(s)
    require(expected(initial, spaces, panes), "control-readback")
    other = next(row.get("worktree") for row in initial["workspaces"] if row["workspace_id"] == independent)
    # The existing helper validates the checkout and calls worktree.create without trust.
    (child, pid), _ = linked(s, primary, verify, "go-linked")
    require(child not in spaces and pid not in panes, "linked-target")
    # Worktree helper returns only public IDs; obtain terminal/tab from the checked creation snapshot.
    data = bench.snapshot(s)
    created = [row for row in data["panes"] if row["pane_id"] == pid and row["workspace_id"] == child]
    require(len(created) == 1, "linked-target")
    add_pane(created[0], panes)
    spaces[child] = (spaces[primary][0], None)

    def check(view):
        if not expected(view, spaces, panes, child=child):
            return False
        roles = {row["workspace_id"]: row.get("worktree") for row in view["workspaces"]}
        p, c = roles[primary], roles[child]
        return (roles[independent] == other and isinstance(p, dict) and isinstance(c, dict)
                and isinstance(p.get("repo_key"), str) and bool(p["repo_key"])
                and p["repo_key"] == c.get("repo_key") and p.get("is_linked_worktree") is False
                and c.get("is_linked_worktree") is True
                and (other is None or other.get("repo_key") != p["repo_key"]))

    settle(s, before, "linked", CREATE + ("worktree.created",), binary, check)


def refresh_logs(s):
    result = s.rpc("plugin.log.list", {"plugin_id": PLUGIN, "limit": 20})
    rows = result.get("logs")
    require(result.get("type") == "plugin_log_list" and isinstance(rows, list) and len(rows) < 20,
            "refresh-log-list")
    entries = {}
    for row in rows:
        require(isinstance(row, dict), "refresh-log-row")
        key = row.get("log_id")
        require(isinstance(key, str) and key and key not in entries and row.get("plugin_id") == PLUGIN,
                "refresh-log-identity")
        entries[key] = row
    return entries


def wait_refresh_phase(s, before, binary, read, *, action=None, name="refresh", expected_code=0):
    deadline = time.monotonic() + 12
    stable, since = None, 0.0
    wanted = Counter(CREATE * 2 if action is None else (None,))
    argv = [str(binary)] + ([name] if action is not None else [])
    while time.monotonic() < deadline:
        bench.check_interrupt()
        rows = refresh_logs(s)
        require(all(rows.get(key) == row for key, row in before.items()), "refresh-log-history")
        if stable is not None:
            require(all(key in rows and (row["status"] == "running" or rows[key] == row)
                        for key, row in stable.items() if key not in before), "refresh-log-history")
        fresh = {key: row for key, row in rows.items() if key not in before}
        counts = Counter()
        pending = failures = 0
        for key, row in fresh.items():
            event = row.get("event")
            require((event in CREATE and row.get("action_id") is None) if action is None else
                    (event is None and key == action and row.get("action_id") == name), "refresh-log-kind")
            require(row.get("command") == argv, "refresh-log-argv")
            counts[event] += 1
            status, code = row.get("status"), row.get("exit_code")
            if status == "running" and code is None and row.get("error") is None:
                pending += 1
            elif (status == ("failed" if expected_code else "succeeded") and type(code) is int
                  and code == expected_code and row.get("error") is None):
                pass
            elif action is None and diagnostic(row) == "plan-unresolved":
                failures += 1
            else:
                raise StandError("refresh-log-status")
        require(counts <= wanted, "refresh-log-extra")
        if stable != rows:
            stable, since = rows, time.monotonic()
        if counts == wanted and not pending and time.monotonic() - since >= 0.35:
            view = read()
            if (read() == view and refresh_logs(s) == rows and time.monotonic() < deadline):
                return rows, failures, view
        time.sleep(0.05)
    raise StandError("refresh-phase-timeout")


def refresh_view(data):
    view = {}
    for kind, field in (("workspaces", "workspace_id"), ("panes", "pane_id"), ("tabs", "tab_id")):
        require(isinstance(data.get(kind), list), "refresh-snapshot-list")
        rows = {}
        for row in data[kind]:
            require(isinstance(row, dict), "refresh-snapshot-row")
            ident = row[field]
            tokens = row.get("tokens", {})
            require(isinstance(ident, str) and ident and ident not in rows and isinstance(tokens, dict),
                    "refresh-snapshot-row")
            if kind == "workspaces":
                require(row.get("worktree") is None and type(row["pane_count"]) is int, "refresh-root")
                rows[ident] = (row["pane_count"], tokens)
            elif kind == "panes":
                rows[ident] = (row["workspace_id"], row["terminal_id"], row["tab_id"], tokens)
            else:
                rows[ident] = row["workspace_id"]
        view[kind] = rows
    return view


def refresh_expected(spaces, panes, *, visible=True):
    def tokens(slot, marker, *, workspace=False):
        result = {} if marker is None else {CONTROL: marker}
        if slot is not None:
            if visible:
                result.update(graphical_marker(slot))
            if workspace:
                result["wsb_state"] = f"{slot}:auto"
        return result

    return {"workspaces": {wid: (sum(owner == wid for owner, *_ in panes.values()),
                                 tokens(slot, marker, workspace=True)) for wid, (slot, marker) in spaces.items()},
            "panes": {pid: (wid, terminal, tab, tokens(spaces[wid][0], marker))
                      for pid, (wid, terminal, tab, marker) in panes.items()},
            "tabs": {tab: wid for wid, _, tab, _ in panes.values()}}


def learn_refresh(view, spaces, panes, targets):
    resolved = dict(spaces)
    for wid in targets:
        slot = graphical_auto(view["workspaces"].get(wid, (0, {}))[1])
        if slot is None:
            return False
        resolved[wid] = (slot, spaces[wid][1])
    allocated = [slot for slot, _ in resolved.values() if slot is not None]
    if not balanced_small(allocated) or view != refresh_expected(resolved, panes):
        return False
    spaces.update(resolved)
    return True


def prepare_refresh(s):
    blank(s)
    spaces, panes = {}, {}
    wid, pid = create(s, spaces, panes, None)
    control(s, spaces, panes, wid, pid)
    require(refresh_view(bench.snapshot(s)) == refresh_expected(spaces, panes), "refresh-before-link")
    return spaces, panes, wid


def invoke_refresh(s, binary, before, read, expected_view, *, name="refresh", expected_code=0):
    bench.check_interrupt()
    require(refresh_logs(s) == before, "refresh-before-action-log")
    reply = s.rpc("plugin.action.invoke", {"plugin_id": PLUGIN, "action_id": name})
    row = bench.result_payload(reply, "plugin_action_invoked", "log")
    key = row.get("log_id")
    require(isinstance(key, str) and key and key not in before and row.get("plugin_id") == PLUGIN
            and row.get("action_id") == name and row.get("event") is None
            and row.get("command") == [str(binary), name]
            and row.get("status") == "running" and row.get("exit_code") is None
            and row.get("error") is None, "refresh-invoke-log")
    after, _, view = wait_refresh_phase(s, before, binary, read, action=key, name=name, expected_code=expected_code)
    require(expected_view(view) if callable(expected_view) else view == expected_view, "refresh-action-readback")
    return after


def exercise_refresh(s, binary, fixture):
    spaces, panes, wid = fixture

    def read():
        return refresh_view(bench.snapshot(s))

    require(not refresh_logs(s) and read() == refresh_expected(spaces, panes), "refresh-after-link")
    before = invoke_refresh(s, binary, {}, read, lambda view: learn_refresh(view, spaces, panes, [wid]))
    wanted = refresh_expected(spaces, panes)
    before = invoke_refresh(s, binary, before, read, wanted)
    print("PASS refresh: initial assignment and unchanged repeat", flush=True)

    targets = [create(s, spaces, panes, None)[0] for _ in range(2)]
    before, failures, view = wait_refresh_phase(s, before, binary, read)
    print(f"OBS refresh burst hooks: succeeded={4 - failures} failed-plan-unresolved={failures}", flush=True)
    if not failures:
        if learn_refresh(view, spaces, panes, targets):
            print("OBS refresh burst readback=match", flush=True)
            print("SKIP refresh recovery: burst converged without Refresh", flush=True)
            return
        print("OBS refresh burst readback=mismatch", flush=True)
        raise StandError("refresh-burst-unexpected-readback")
    clean = view == refresh_expected(spaces, panes)
    print(f"OBS refresh burst readback={'clean-empty-targets' if clean else 'unexpected'}", flush=True)
    require(clean, "refresh-burst-unsafe-recovery")
    before = invoke_refresh(s, binary, before, read, lambda view: learn_refresh(view, spaces, panes, targets))
    wanted = refresh_expected(spaces, panes)
    invoke_refresh(s, binary, before, read, wanted)
    print("PASS refresh recovery: burst assignments and unchanged repeat", flush=True)


def exercise_clear(s, binary, fixture):
    spaces, panes, wid = fixture

    def read():
        return refresh_view(bench.snapshot(s))

    require(not refresh_logs(s) and read() == refresh_expected(spaces, panes), "clear-after-link")
    before = invoke_refresh(s, binary, {}, read, lambda view: learn_refresh(view, spaces, panes, [wid]))
    marked = refresh_expected(spaces, panes)
    cleared = refresh_expected(spaces, panes, visible=False)
    for _ in range(2):
        before = invoke_refresh(s, binary, before, read, cleared, name="clear")
    invoke_refresh(s, binary, before, read, marked)
    print("PASS clear: visible badges removed, repeat unchanged, Refresh restored assignments", flush=True)


def doctor_config(base):
    markers = [f"$wsb_{n:02d}" for n in range(1, 9)]
    spaces = ["state_icon", *markers, "workspace"]
    agents = ["state_icon", *markers, "agent"]
    return (base + "\n[ui.sidebar.spaces]\nrows = " + json.dumps([spaces])
            + "\n[ui.sidebar.agents]\nrows = " + json.dumps([agents])
            + "\n[ui.sidebar.agents.rows_by_agent]\nclaude = " + json.dumps([agents]) + "\n")


def doctor_output(code):
    config = "Config file (invocation environment; not live or full native validation)\n"
    live = "Live API (one snapshot; object numbers apply only to this report)\n"
    ok = "OK: no issues in the checks performed.\n"
    finding = ("WARN ui.sidebar.agents.rows_by_agent override #1 $wsb_08: "
               "This marker cannot render in this layout. Add one occurrence.\n")
    return config + (finding if code else ok) + live + ok


def exercise_doctor(s, binary, fixture):
    spaces, panes, wid = fixture
    config = s.root / "c/herdr/config.toml"
    owned(s.root, config)
    original = doctor_config(bench.CONFIG).encode("ascii")
    require(config.read_bytes() == original, "doctor-config-baseline")
    before = refresh_logs(s)
    require(not before, "doctor-log-baseline")

    def read():
        return refresh_view(bench.snapshot(s))

    require(read() == refresh_expected(spaces, panes), "doctor-unmarked-baseline")
    before = invoke_refresh(s, binary, before, read, lambda view: learn_refresh(view, spaces, panes, [wid]))
    wanted = refresh_expected(spaces, panes)
    env = {k: v for k, v in s.env.items() if not k.startswith("HERDR_")}
    env["HERDR_SOCKET_PATH"] = str(s.paths[0])
    for code in (0, 1):
        if code:
            # Remove exactly one marker in the final (override) layout. Do
            # not reload the server; Doctor checks the file independently.
            head, tail = original.rsplit(b'"$wsb_08", ', 1)
            config.write_bytes(head + tail)
        def file_view():
            info = config.stat()
            return info.st_dev, info.st_ino, info.st_mode, info.st_size, info.st_mtime_ns, info.st_ctime_ns, config.read_bytes()

        original_view = file_view()
        bench.check_interrupt()
        cli = subprocess.run([str(binary), "doctor"], env=env, cwd=s.root, stdin=subprocess.DEVNULL,
                             capture_output=True, timeout=8, check=False)
        stdout = doctor_output(code)
        stderr = "badges: Doctor reported findings or unchecked input\n" if code else ""
        require(cli.returncode == code and cli.stdout == stdout.encode() and cli.stderr == stderr.encode(),
                "doctor-cli-report")
        require(file_view() == original_view and read() == wanted, "doctor-cli-mutated")
        after = invoke_refresh(s, binary, before, read, wanted, name="doctor", expected_code=code)
        row, = (r for key, r in after.items() if key not in before)
        require(row.get("stdout") == stdout and row.get("stderr") == stderr, "doctor-action-report")
        require(file_view() == original_view and read() == wanted, "doctor-action-mutated")
        before = after
    print("PASS doctor: healthy and missing override marker; exact CLI/action reports and unchanged readback", flush=True)


def invoke_clear_cli(s, binary, read, wanted, *, all=False):
    bench.check_interrupt()
    # No plugin admission, registry, fallback or inherited Herdr selection.
    env = {k: v for k, v in s.env.items() if not k.startswith("HERDR_")}
    env["HERDR_SOCKET_PATH"] = str(s.paths[0])
    argv = [str(binary), "clear"] + (["--all"] if all else [])
    result = subprocess.run(argv, env=env, cwd=s.root, stdin=subprocess.DEVNULL, capture_output=True, timeout=6, check=False)
    require(type(result.returncode) is int and result.returncode == 0, "clear-cli-exit")
    require(read() == wanted, "clear-cli-readback")


def unlinked(s):
    registry = s.root / "c/herdr/plugins.json"
    owned(s.root, registry)
    result = s.rpc("plugin.list")
    require(read_json(registry) == [] and result.get("type") == "plugin_list"
            and result.get("plugins") == [], "clear-cli-unlink-registry")


def exercise_clear_cli(s, binary, fixture):
    spaces, panes, wid = fixture
    identity, pid = s.sockets, s.process.pid

    def read():
        require(s.process.pid == pid and s.socket_identities() == identity, "clear-cli-endpoint")
        return refresh_view(bench.snapshot(s))

    require(not refresh_logs(s) and read() == refresh_expected(spaces, panes), "clear-cli-after-link")
    before = invoke_refresh(s, binary, {}, read, lambda view: learn_refresh(view, spaces, panes, [wid]))
    marked = refresh_expected(spaces, panes)
    visible = refresh_expected(spaces, panes, visible=False)
    empty = refresh_expected({key: (None, marker) for key, (_, marker) in spaces.items()}, panes)
    invoke_clear_cli(s, binary, read, visible)
    before = invoke_refresh(s, binary, before, read, marked)
    invoke_clear_cli(s, binary, read, empty, all=True)
    before = invoke_refresh(s, binary, before, read, lambda view: learn_refresh(view, spaces, panes, [wid]))
    marked = refresh_expected(spaces, panes)
    # Positive nonempty evidence immediately before unlink; no target-token seeding.
    require(read() == marked and marked != empty, "clear-cli-before-unlink")
    require(refresh_logs(s) == before, "clear-cli-before-unlink-log")
    owned(s.root, s.root / "c/herdr/plugins.json")
    started = time.monotonic()
    result = s.rpc("plugin.unlink", {"plugin_id": PLUGIN})
    require(time.monotonic() - started < 5 and result.get("type") == "plugin_unlinked"
            and result.get("plugin_id") == PLUGIN and result.get("removed") is True, "clear-cli-unlink")
    unlinked(s)
    require(read() == marked, "clear-cli-unlink-readback")
    for _ in range(2):
        invoke_clear_cli(s, binary, read, empty, all=True)
        unlinked(s)
    print("PASS clear-cli: clear preserved assignments; --all before and after unlink; repeat unchanged", flush=True)


def exercise_burst(s, binary):
    blank(s)
    spaces, panes = {}, {}
    wid, pid = create(s, spaces, panes, None)
    before = settle(s, {}, "base", CREATE, binary, lambda data: expected(data, spaces, panes))
    control(s, spaces, panes, wid, pid)
    require(expected(bench.snapshot(s), spaces, panes), "control-readback")
    for phase in ("repeat-1", "repeat-2"):
        bench.check_interrupt()
        reply = s.rpc("pane.split", {"target_pane_id": pid, "direction": "right"})
        p = bench.result_payload(reply, "pane_info", "pane")
        require(p["workspace_id"] == wid and p["tab_id"] == panes[pid][2], "split-target")
        add_pane(p, panes)
        before = settle(s, before, phase, ("pane.created",), binary, lambda data: expected(data, spaces, panes))
    targets = [create(s, spaces, panes, None)[0] for _ in range(2)]

    def check(data):
        return expected(data, spaces, panes) and expected(bench.snapshot(s), spaces, panes)

    settle(s, before, "burst", CREATE * len(targets), binary, check, burst=True)


def exercise_startup(s, binary):
    blank(s)
    spaces, panes, labels = {}, {}, {}
    for number in (1, 2):
        label = f"{s.name}-fixture-{number}"
        wid, pid = create(s, spaces, panes, None, label=label)
        labels[wid] = label
        if number == 1:
            reply = s.rpc("pane.split", {"target_pane_id": pid, "direction": "right"})
            p = bench.result_payload(reply, "pane_info", "pane")
            require(p["workspace_id"] == wid and p["tab_id"] == panes[pid][2], "split-target")
            add_pane(p, panes)

    def structure(data):
        return ({row["workspace_id"]: (row["label"], row["pane_count"]) for row in data["workspaces"]},
                {p["pane_id"]: (p["workspace_id"], p["tab_id"]) for p in data["panes"]})

    fixture = ({wid: (label, sum(p[0] == wid for p in panes.values())) for wid, label in labels.items()},
               {pid: (row[0], row[2]) for pid, row in panes.items()})
    initial = bench.snapshot(s)
    require(structure(initial) == fixture and len(initial["workspaces"]) == 2 and len(initial["panes"]) == 3
            and all(not row.get("tokens", {}) for key in ("workspaces", "panes") for row in initial[key])
            and not logs(s), "startup-fixture")
    root = s.root
    root_identity = bench.identity(root.lstat())
    folder = s.paths[0].parent
    registry = root / "c/herdr/plugins.json"
    manifest_path = binary.with_name("herdr-plugin.toml")

    def paths():
        info = root.lstat()
        require(root.resolve(strict=True) == root and bench.identity(info) == root_identity
                and info.st_uid == os.getuid() and stat.S_IMODE(info.st_mode) == 0o700, "startup-root")
        directories = {root / key for key in ("h", "c", "s", "d", "k", "r", "t", "probe")}
        directories.update((folder, folder.parent, folder.parent.parent, root / "s/herdr",
                            registry.parent / "plugins", registry.parent / "plugins/config",
                            registry.parent / "plugins/config" / PLUGIN, root / "s/herdr/plugins",
                            root / "s/herdr/plugins" / PLUGIN))
        identities = {p: owned(root, p, directory=True) for p in directories}
        for p in (registry, manifest_path, binary, registry.parent / "config.toml"):
            identities[p] = owned(root, p)
        require(manifest_path.read_text(encoding="utf-8") == manifest(binary, "startup"), "startup-manifest")
        return identities

    private = paths()
    registry_rows = read_json(registry)
    old_process, old_sockets = s.process, s.sockets
    s.retain_profile = True
    stop(s)
    s.retain_profile = False
    require(paths() == private and read_json(registry) == registry_rows, "startup-path-changed")
    saved = folder / "session.json"
    owned(root, saved)
    require(saved.stat().st_size > 0, "startup-save")
    for file in (folder / "session-history.json", registry.with_name(".plugins.lock")):
        if os.path.lexists(file):
            owned(root, file)
    require(not any(os.path.lexists(p) for p in s.paths), "startup-socket-present")
    s.launch()
    s.ready()
    pid = s.process.pid
    require(s.process is not old_process and pid != old_process.pid and s.sockets != old_sockets
            and os.getpgid(pid) == os.getsid(pid) == pid != os.getpgrp(), "startup-generation")

    def check(data):
        if structure(data) != fixture:
            return False
        restored = {p["pane_id"]: (p["workspace_id"], p["terminal_id"], p["tab_id"], None) for p in data["panes"]}
        if not all(row[1] for row in restored.values()) or len({row[1] for row in restored.values()}) != len(restored):
            return False
        # Observe both allocated slots without inferring identity from slot or enumeration order.
        return expected(data, spaces, restored)

    settle(s, {}, "startup", ("startup",), binary, check)


def stop(s):
    if s.process.poll() is None:
        if s.sockets is None:
            s.sockets = s.socket_identities()
        require(s.rpc("server.stop")["type"] == "ok", "cleanup-stop")
        s.process.wait(timeout=5)
    wait_group(s.process.pid, seconds=6)
    require(s.process.returncode == 0 and not any(os.path.lexists(p) for p in s.paths), "cleanup-exit")


def cleanup(root, initial, s):
    bench.require(root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial, "cleanup-root")
    if s is not None:
        require(not getattr(s, "retain_profile", False), "cleanup-unconfirmed")
        stop(s)
    bench.require(root.resolve(strict=True) == root and bench.identity(root.lstat()) == initial, "cleanup-root")
    try:
        shutil.rmtree(root)
    except OSError:
        raise bench.CheckError("cleanup-removal") from None
    bench.require(not os.path.lexists(root), "cleanup-removal")


def profile_env(root):
    env = {"PATH": "/usr/bin:/bin", "LANG": "C", "TERM": "xterm-256color", "SHELL": "/bin/sh",
           "GIT_CONFIG_NOSYSTEM": "1", "GIT_CONFIG_GLOBAL": "/dev/null", "GIT_ALLOW_PROTOCOL": ""}
    for key, name in (("HOME", "h"), ("XDG_CONFIG_HOME", "c"), ("XDG_STATE_HOME", "s"),
                      ("XDG_DATA_HOME", "d"), ("XDG_CACHE_HOME", "k"), ("XDG_RUNTIME_DIR", "r"), ("TMPDIR", "t")):
        (root / name).mkdir(mode=0o700)
        env[key] = str(root / name)
    return env


def run(herdr, go, scenario="smoke", *, pty=False):
    if scenario == "setup":
        import check_setup

        return check_setup.run(herdr, go, pty=pty)
    deadline = time.monotonic() + 420
    stage = "preflight"
    root = None
    initial = None
    session = secondary = None
    failed = False
    try:
        require(not pty or scenario == "reset", "pty-reset-only")
        if pty:
            host = os.uname()
            require((host.sysname, host.machine) == ("Darwin", "arm64"), "pty-darwin-arm64-required")
        else:
            bench.require(platform.system() == "Darwin" and platform.machine() == "arm64"
                          and os.isatty(0) and os.isatty(1) and os.environ.get("TERM_PROGRAM") == "ghostty"
                          and not any(k.startswith("HERDR_") for k in os.environ), "outside-ghostty-required")
        if scenario == "reset" and not pty:
            require(os.isatty(2), "reset-stderr-tty")
        herdr, go = executable(herdr), executable(go)
        root = Path(tempfile.mkdtemp(prefix="wg-", dir="/private/tmp"))
        bench.require(root.resolve(strict=True) == root and stat.S_IMODE(root.stat().st_mode) == 0o700, "private-root")
        initial = bench.identity(root.lstat())
        env = profile_env(root)
        if pty:
            env["LC_ALL"] = "C"
        if scenario == "linked":
            env.update(GIT_CEILING_DIRECTORIES=str(root), GIT_TERMINAL_PROMPT="0")
        stage = "build"
        folder = root / "probe"
        folder.mkdir(mode=0o700)
        binary = folder / "badges"
        go_env = dict(env, GOENV="off", GOWORK="off", GOTOOLCHAIN="local", GOPROXY="off", GOSUMDB="off",
                      GOTELEMETRY="off", GOVCS="*:off", GOFLAGS="-mod=vendor", CGO_ENABLED="0", GOCACHE=str(root / "gc"),
                      GOPATH=str(root / "gp"))
        if scenario == "reset":
            go_env["GOMODCACHE"] = str(root / "gm")
        project = Path(__file__).resolve().parents[1]
        subprocess.run([str(go), "build", "-o", str(binary), "./cmd/herdr-workspace-badges"], cwd=project,
                       env=go_env, stdin=subprocess.DEVNULL, capture_output=True, timeout=120, check=True)
        bench.require(executable(binary) == binary, "go-output")
        stage = "server-preflight"
        config = root / "c/herdr"
        config.mkdir(mode=0o700)
        (config / "config.toml").write_text(doctor_config(bench.CONFIG) if scenario == "doctor" else bench.CONFIG,
                                             encoding="ascii")
        version = bench.preflight(herdr, env, root)
        if scenario == "doctor":
            checked = subprocess.run([str(herdr), "config", "check"], cwd=root, env=env,
                                     stdin=subprocess.DEVNULL, capture_output=True, timeout=6, check=False)
            require(checked.returncode == 0, "doctor-native-config-baseline")
        stage = "server-ready"
        session = bench.Session(herdr, root, env, "G", version)
        session.ready()
        pid = session.process.pid
        bench.require(os.getpgid(pid) == os.getsid(pid) == pid != os.getpgrp(), "server-group")
        if scenario == "clear-cycle":
            import check_clear_cycle

            secondary = bench.Session(herdr, root, env, "B", version)
            secondary.ready()
            stage = "clear-cycle"
            check_clear_cycle.exercise(session, secondary, binary)
        elif scenario == "reset":
            import check_reset

            secondary = bench.Session(herdr, root, env, "B", version)
            secondary.ready()
            stage = "reset"
            check_reset.exercise(session, secondary, binary, deadline, pty=pty)
        else:
            fixture = None
            if scenario in ("refresh", "clear", "clear-cli", "doctor"):
                stage = f"{scenario}-fixture"
                fixture = prepare_refresh(session)
            stage = "link"
            register(session, binary, scenario)
            stage = "exercise"
            if fixture is not None:
                {"refresh": exercise_refresh, "clear": exercise_clear,
                 "clear-cli": exercise_clear_cli, "doctor": exercise_doctor}[scenario](session, binary, fixture)
            else:
                {"smoke": exercise, "startup": exercise_startup, "linked": exercise_linked,
                 "burst": exercise_burst}[scenario](session, binary)
    except (bench.CheckError, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError) as exc:
        print(f"FAIL {stage}:{reason(exc)}", flush=True)
        failed = True
    finally:
        if root is not None:
            try:
                require(initial is not None and root.resolve(strict=True) == root
                        and bench.identity(root.lstat()) == initial, "cleanup-unverified")
                pair = scenario in ("clear-cycle", "reset")
                if pair:
                    stop_pair(*(s for s in (session, secondary) if s is not None))
                if scenario == "reset":
                    require(not getattr(session, "retain_profile", False), "cleanup-unconfirmed")
                cleanup(root, initial, None if pair else session)
                print("PASS cleanup", flush=True)
            except (bench.CheckError, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError) as exc:
                detail = "private profile retained if present" if scenario == "reset" else f"inspect private profile at {root}"
                print(f"FAIL cleanup:{reason(exc)}; {detail}", flush=True)
                failed = True
    if not failed:
        failed = bench.interrupted is not None
        if failed:
            print("FAIL interrupted", flush=True)
        elif scenario == "smoke":
            print("SKIP startup: link does not run startup; SKIP linked Worktree", flush=True)
    return int(failed)


def stop_pair(*sessions):
    failed = False
    for s in sessions:
        try:
            stop(s)
        except (bench.CheckError, OSError, ValueError, TypeError, KeyError, subprocess.SubprocessError):
            failed = True
            # A failed startup may not have a usable socket. Signal only our direct child.
            try:
                if s.process.poll() is None:
                    s.process.kill()
                    s.process.wait(timeout=3)
                wait_group(s.process.pid, seconds=6)
            except (bench.CheckError, OSError, subprocess.SubprocessError):
                pass  # Keep the entire profile; still attempt the other server.
    require(not failed, "cleanup-pair")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    parser.add_argument("go", type=Path, help="absolute path to local Go compiler")
    parser.add_argument("--scenario", choices=("smoke", "startup", "linked", "burst", "refresh", "clear", "clear-cli", "clear-cycle", "doctor", "reset", "setup"), default="smoke")
    parser.add_argument("--pty", action="store_true", help="private automated TTY for --scenario reset or setup")
    args = parser.parse_args()
    if args.pty and args.scenario not in ("reset", "setup"):
        parser.error("--pty requires --scenario reset or setup")
    if args.scenario == "setup" and not args.pty:
        parser.error("--scenario setup requires --pty")
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    return run(args.herdr, args.go, args.scenario, pty=args.pty)


if __name__ == "__main__":
    raise SystemExit(main())
