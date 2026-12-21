"""Probe token conflicts on one private Herdr 0.9.5 server, without a TUI."""

import argparse
import signal
import subprocess
import time
from pathlib import Path

import check_lifecycle as life
from check_lifecycle import bench, hooks

A, B = "test:conflicts-a", "test:conflicts-b"


class Probe:
    def __init__(self, session):
        self.session = session
        self.deadline = time.monotonic() + 90
        self.expected = {}
        self.parents = {}
        self.writes = 0

    def rpc(self, method, params=None):
        bench.check_interrupt()
        bench.require(time.monotonic() < self.deadline, "metadata probe time limit")
        return self.session.rpc(method, params)

    def read(self, phase):
        data = bench.snapshot_payload(self.rpc("session.snapshot"), self.session.version)
        hooks.snapshot_ids(data)
        bench.require({row["pane_id"]: row["workspace_id"] for row in data["panes"]} == self.parents,
                      f"{phase}: unexpected fixture pane parent")
        seen = {(kind, row[f"{kind}_id"]): row.get("tokens", {})
                for kind, field in (("workspace", "workspaces"), ("pane", "panes")) for row in data[field]}
        bench.require(seen.keys() == self.expected.keys(), f"{phase}: unexpected fixture objects")
        for obj, expected in self.expected.items():
            bench.require(seen[obj] == expected, f"{phase}: {obj[0]} full-map mismatch (possible partial write)")
        return seen

    def patch(self, phase, obj, source, tokens, *, code=None, seq=None, stale=False):
        kind, ident = obj
        method = hooks.METADATA[kind]
        params = {f"{kind}_id": ident, "source": source, "tokens": tokens}
        if seq is not None:
            params["seq"] = seq
        self.writes += 1
        try:
            actual = "ok" if self.rpc(method, params) == {"type": "ok"} else "unexpected"
        except bench.CheckError as exc:
            # Never echo an arbitrary server error. Match only the pinned code.
            actual = code if code and str(exc) == f"{method}: RPC error ({code})" else "unexpected"
        if not code and not stale:
            expected = self.expected[obj]
            for key, value in tokens.items():
                if value is None:
                    expected.pop(key, None)
                else:
                    expected[key] = value
        expected_reply = code or "ok"
        reply_matches = actual == expected_reply
        detail = phase if reply_matches else f"{phase}: expected {expected_reply}, got {actual} reply"
        self.read(detail)
        bench.require(reply_matches, detail)

    def cautious(self, obj, key, baseline, confirmed):
        fresh = self.read("cautious precheck")[obj]
        if key in baseline or key not in confirmed or fresh.get(key) != confirmed[key]:
            return False
        self.patch("cautious known key", obj, A, {key: None})
        return True


def conflicts(p, target, control, sacrifice):
    p.patch("control seed", control, B, {"control": "untouched"})
    p.patch("foreign seed", target, B, {"foreign": "same"})
    baseline = p.read("baseline")[target].copy()
    p.patch("distinct keys", target, A, {"own": "mine", "shared": "same", "changed": "mine"})
    confirmed = {k: v for k, v in p.read("confirmed own write")[target].items() if k not in baseline}
    p.patch("same key different value", target, B, {"changed": "theirs"})
    p.patch("same key same value", target, B, {"shared": "same"})
    # The driver knows B wrote shared; the API map cannot distinguish it from A's write.
    del confirmed["shared"]
    for key in ("foreign", "changed", "shared"):
        writes = p.writes
        bench.require(not p.cautious(target, key, baseline, confirmed) and p.writes == writes,
                      "cautious refusal issued a write")
        p.read("cautious refusal")
    bench.require(p.cautious(target, "own", baseline, confirmed), "known synthetic key not cleared")
    p.patch("null by different source", target, A, {"shared": None})
    print(f"PASS {target[0]} merge, cross-source overwrite/null and cautious cleanup/refusals", flush=True)
    print(f"OBS {target[0]} equal token value does not expose authorship", flush=True)

    p.patch("sacrifice seed", sacrifice, A, {"race": "before", "keep": "untouched"}, seq=1)
    p.read("sacrifice precheck")
    p.patch("sacrifice intervening writer", sacrifice, B, {"race": "intervened"}, seq=1)
    p.patch("sacrifice deliberate stale-read null", sacrifice, A, {"race": None}, seq=2)
    p.patch("sacrifice old sequence", sacrifice, A, {"race": "stale"}, seq=1, stale=True)
    print(f"OBS {target[0]} deliberate loss on sacrificial key; source sequence is not CAS", flush=True)


def limits(p, obj):
    first = {f"limit{i:02}": "one" for i in range(16)}
    second = {f"limit{i:02}": "two" for i in range(16, 32)}
    p.patch("request 17", obj, A, first | {"overflow": "no"}, code="invalid_metadata_token")
    p.patch("request 16", obj, A, first)
    p.patch("resource 32", obj, B, second)
    p.patch("resource 33", obj, A, {"overflow": "no"}, code="metadata_token_limit")
    p.patch("mixed overflow", obj, A, {"limit00": "mixed", "overflow": "no"}, code="metadata_token_limit")
    p.patch("update at capacity", obj, A, {"limit00": "updated"})
    p.patch("free a slot", obj, B, {"limit31": None})
    p.patch("re-add after freeing", obj, B, {"limit31": "re-added"})
    print(f"PASS {obj[0]} 16/17 request and 32/33 resource keys; invalid_metadata_token/metadata_token_limit unchanged; update and re-add", flush=True)


def experiment(generations, binary, _python, env):
    p = Probe(generations.start(binary, env))
    pairs = []
    for label in ("Target", "Control", "Sacrifice", "Capacity"):
        reply = p.rpc("workspace.create", {"cwd": str(p.session.root), "label": label, "focus": True})
        space = bench.result_payload(reply, "workspace_created", "workspace")["workspace_id"]
        pane = bench.result_payload(reply, "workspace_created", "root_pane")
        bench.require(pane["workspace_id"] == space, "fixture pane in wrong workspace")
        pair = (("workspace", space), ("pane", pane["pane_id"]))
        bench.require(not any(obj in p.expected for obj in pair), "duplicate fixture object")
        p.expected.update((obj, {}) for obj in pair)
        p.parents[pane["pane_id"]] = space
        pairs.append(pair)
    p.read("empty baseline")
    for target, control, sacrifice, capacity in zip(*pairs, strict=True):
        conflicts(p, target, control, sacrifice)
        limits(p, capacity)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("herdr", type=Path, help="absolute path to installed Herdr (tested baseline: 0.9.5)")
    args = parser.parse_args()
    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, bench.interrupt)
    try:
        life.run(args.herdr, scenario=experiment)
    except bench.CheckError as exc:
        print(f"FAIL {str(exc).split(': RPC error (', 1)[0]}", flush=True)
        return 1
    except (OSError, ValueError, TypeError, KeyError, subprocess.TimeoutExpired) as exc:
        print(f"FAIL metadata probe I/O or API response ({type(exc).__name__})", flush=True)
        return 1
    print("PASS metadata probe and private cleanup; SKIP product Clear and UI", flush=True)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
