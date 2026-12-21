"""Manual native Herdr popup probe, with synthetic markers and no pin state."""

import argparse
import json
import os
import signal
import subprocess
import sys
import termios
import tty
from pathlib import Path

import check_lifecycle as life
from check_lifecycle import bench, hooks
from preview_badges import attach

PLUGIN = life.PLUGIN
KEY = "popup_probe"
CONFIG = life.CONFIG + f'''
[[keys.command]]
key = "prefix+f12"
type = "plugin_action"
command = "{PLUGIN}.choose"
description = "Open synthetic badge popup"
'''


def manifest(python, folder):
    def command(mode, seconds):
        bootstrap = ("import signal,sys; signal.signal(signal.SIGALRM,signal.SIG_DFL); "
                     f"signal.alarm({seconds}); signal.pthread_sigmask(signal.SIG_UNBLOCK,{{signal.SIGALRM}}); "
                     "import runpy; sys.path.insert(0,sys.argv[1]); "
                     "runpy.run_path(sys.argv[1]+'/check_popup.py',run_name='hook')")
        return json.dumps([str(python), "-I", "-S", "-B", "-c", bootstrap, str(folder), mode], ensure_ascii=False)

    return (f'id = "{PLUGIN}"\nname = "Popup probe"\nversion = "0.1.0"\n'
            'min_herdr_version = "0.9.5"\nplatforms = ["macos"]\n'
            f'\n[[actions]]\nid = "choose"\ntitle = "Open synthetic badge popup"\ncommand = {command("action", 12)}\n'
            '\n[[panes]]\nid = "picker"\ntitle = "Synthetic badge picker"\nplacement = "popup"\n'
            f'command = {command("popup", 90)}\n')


def view(session):
    data = bench.snapshot(session)
    hooks.snapshot_ids(data)
    tabs = {t["tab_id"]: [t["workspace_id"], t["number"]] for t in data["tabs"]}
    terminals = [p["terminal_id"] for p in data["panes"]]
    bench.require(len(tabs) == len(data["tabs"]) and all(isinstance(t, str) and t for t in terminals)
                  and len(set(terminals)) == len(terminals)
                  and all(tabs.get(p["tab_id"], [None])[0] == p["workspace_id"] for p in data["panes"]),
                  "invalid or ambiguous tab/pane membership")
    return {
        "focus": [data.get("focused_workspace_id"), data.get("focused_pane_id")],
        "workspaces": {w["workspace_id"]: w.get("tokens", {}) for w in data["workspaces"]},
        "panes": {p["pane_id"]: p.get("tokens", {}) for p in data["panes"]},
        "tabs": tabs,
        "membership": {p["pane_id"]: [p["workspace_id"], p["tab_id"], p["terminal_id"]]
                       for p in data["panes"]},
    }


def validate_target(session, trial):
    try:
        context = json.loads(os.environ["HERDR_PLUGIN_CONTEXT_JSON"])
    except (KeyError, ValueError):
        raise bench.CheckError("missing or invalid popup context") from None
    bench.require(isinstance(context, dict), "invalid popup context")
    current = view(session)
    bench.require([context.get("workspace_id"), context.get("focused_pane_id")] == trial["focus"]
                  and current["focus"] == trial["focus"]
                  and life.fingerprint(current) == trial["before"], "popup target or fixture changed")
    return current["focus"][0]


def save(path, value):
    with path.open("x", encoding="ascii") as handle:
        json.dump(value, handle)


def load(folder, name):
    path = folder / name
    life.owned(folder.parent, path)
    return hooks.read_json(path)


def choose():
    fd = sys.stdin.fileno()
    settings = termios.tcgetattr(fd)
    try:
        tty.setcbreak(fd)
        print("Synthetic badge picker: 1 = Blue square, 2 = Green square. Esc cancels.", flush=True)
        choice = os.read(fd, 1)
        if choice == b"\x1b":
            return "escaped"
        if choice not in (b"1", b"2"):
            return "invalid"
        print("Confirm with y; cancel with n or Esc.", flush=True)
        return {b"y": {b"1": "blue", b"2": "green"}[choice], b"n": "cancelled", b"\x1b": "escaped"}.get(
            os.read(fd, 1), "invalid")
    finally:
        termios.tcsetattr(fd, termios.TCSANOW, settings)


def popup_params():
    return {"plugin_id": PLUGIN, "entrypoint": "picker", "placement": "popup",
            "env": {life.NONCE: os.environ[life.NONCE]}}


def require_busy(session):
    try:
        session.rpc("plugin.pane.open", popup_params())
    except bench.RpcError as exc:
        if exc.method != "plugin.pane.open" or exc.code != "ui_busy" or not exc.popup_already_open:
            raise
    else:
        raise bench.CheckError("duplicate popup was not rejected")


def worker(folder, mode):
    popup = mode == "popup"
    bench.require(popup or mode == "action", "unexpected popup worker mode")
    session, grant = life.admitted(folder, popup=popup)
    bench.require(grant["startup"] == "popup" and os.environ.get("HERDR_PLUGIN_ID") == PLUGIN,
                  "unexpected plugin identity or admission")
    trial = load(folder, "trial.json")
    phase = trial["phase"]
    bench.require(phase in ("cancel", "confirm", "busy"), "unknown popup phase")
    if not popup:
        bench.require(os.environ.get("HERDR_PLUGIN_ACTION_ID") == "choose", "unexpected action identity")
        validate_target(session, trial)
        save(folder / f"{phase}.requested", True)  # Cleanup obligation begins before the open RPC.
        result = session.rpc("plugin.pane.open", popup_params())
        bench.require(result["type"] == "ok", "native popup open not acknowledged")
        return
    bench.require(os.environ.get("HERDR_PLUGIN_ENTRYPOINT_ID") == "picker" and load(folder, f"{phase}.requested") is True,
                  "unexpected popup entrypoint")
    save(folder / f"{phase}.group", os.getpid())
    target = validate_target(session, trial)
    save(folder / f"{phase}.ready", True)
    if phase == "busy":
        require_busy(session)
        validate_target(session, trial)
        save(folder / "busy.rejected", os.getpid())
        print("Duplicate rejected: ui_busy. Press Esc in this first popup.", flush=True)
    marker = choose()
    if marker not in ("blue", "green") or phase != "confirm":
        save(folder / f"{phase}.result", marker)
        return
    # The driver checks the selected value independently, not just this receipt.
    validate_target(session, trial)
    result = session.rpc("workspace.report_metadata", {"workspace_id": target, "source": PLUGIN, "tokens": {KEY: marker}})
    bench.require(result["type"] == "ok", "synthetic write not acknowledged")
    save(folder / f"{phase}.result", marker)


def wait_popup(folder, phase, session):
    if not os.path.lexists(folder / f"{phase}.requested"):
        return
    bench.require(load(folder, f"{phase}.requested") is True and os.path.lexists(folder / f"{phase}.group"),
                  "popup process ownership unconfirmed; private profile retained")
    pid = load(folder, f"{phase}.group")
    bench.require(type(pid) is int and pid > 1 and pid not in (os.getpgrp(), session.process.pid),
                  "unexpected popup process group; private profile retained")
    hooks.wait_group(pid, seconds=4)


def check_trial(session, folder, phase, before, previous_logs):
    wait_popup(folder, phase, session)
    bench.require(os.path.lexists(folder / f"{phase}.ready") and load(folder, f"{phase}.ready") is True,
                  "native popup was not confirmed ready")
    logs = life.log_entries(session)
    fresh = [entry for key, entry in logs.items() if key not in previous_logs]
    bench.require(previous_logs <= logs.keys() and len(fresh) == 1 and fresh[0].get("action_id") == "choose"
                  and not fresh[0].get("event") and fresh[0].get("status") == "succeeded"
                  and fresh[0].get("exit_code") == 0, "expected one successful UI action")
    expected = before
    result = load(folder, f"{phase}.result")
    if phase in ("cancel", "busy"):
        bench.require(result == "escaped", "expected Esc cancellation before write")
        if phase == "busy":
            bench.require(load(folder, "busy.rejected") == load(folder, "busy.group"),
                          "busy receipt not tied to the first popup process")
    else:
        bench.require(result == "green", "expected confirmed green selection")
        wid = before["focus"][0]
        expected = {**before, "workspaces": {**before["workspaces"], wid: {**before["workspaces"][wid], KEY: "green"}}}
    bench.require(view(session) == expected, "unexpected focus, topology or token readback")
    return set(logs)


def experiment(generations, binary, python, env, *, busy=False):
    session = generations.start(binary, env)
    folder = session.root / "lifecycle"
    life.register(session, python, build_manifest=manifest, extra_script="check_popup.py")
    life.seed_fixture(session, life.fixture_unmarked(session))
    before = view(session)
    bench.require(all(before["focus"]) and all(KEY not in tokens for tokens in before["workspaces"].values()),
                  "invalid initial popup fixture")
    generations.approve(session, "popup", before)
    logs = set(life.log_entries(session))
    for phase in (("busy",) if busy else ("cancel", "confirm")):
        trial = folder / "trial.json"
        if os.path.lexists(trial):
            life.owned(session.root, trial)
            trial.unlink()
        save(trial, {"phase": phase, "focus": before["focus"], "before": life.fingerprint(before)})
        operation = {"busy": "wait for 'Duplicate rejected: ui_busy', then press Esc",
                     "cancel": "after the prompt press Esc", "confirm": "press 2, then y (no Enter)"}[phase]
        print(f"Ctrl+B then F12; {operation}; detach with Ctrl+B then q.", flush=True)
        pending = folder / "client.pending"
        save(pending, True)
        attach(session, seconds=75)
        life.owned(session.root, pending)
        pending.unlink()
        logs = check_trial(session, folder, phase, before, logs)
        print(f"PASS {phase}: action, independent readback and popup process exit", flush=True)
    print("SKIP automated visual verdict: report native modal, Esc, return of focus and no tiled pane", flush=True)


def verify_cleanup(session):
    folder = session.root / "lifecycle"
    for phase in ("cancel", "confirm", "busy"):
        wait_popup(folder, phase, session)
    bench.require(not os.path.lexists(folder / "client.pending"),
                  "TUI cleanup unconfirmed; private profile retained")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    parser.add_argument("--busy", action="store_true", help="reject a duplicate native popup, then Esc")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        life.run(args.herdr, scenario=lambda *a: experiment(*a, busy=args.busy),
                 config_text=CONFIG, verify_cleanup=verify_cleanup)
    except bench.CheckError as exc:
        print(f"FAIL {exc}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL popup I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS popup API checks and cleanup; visual verdict is manual", flush=True)
    return 0


if __name__ == "hook":
    try:
        worker(Path(__file__).parent, sys.argv[2])
    except Exception:  # noqa: BLE001 — no raw context or terminal input in hook logs.
        raise SystemExit(1) from None
elif __name__ == "__main__":
    raise SystemExit(main())
