#!/usr/bin/env python3
"""Verify PostToolBatch holds with the pinned CLI and a loopback provider."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
from pathlib import Path
import shlex
import shutil
import sys
import time

from loopback import Fence
from observe import CredentialWatch, objects
from provider import DONE, MAIN
from runner import capture, cli_args, environment, fixture, preflight, scratch
from transport import Transport


def command(event, command_line, timeout):
    return {"hooks": {event: [{"hooks": [{
        "type": "command", "command": command_line, "timeout": timeout,
    }]}]}}


def wait_hook(flag, log):
    payload = json.load(sys.stdin)
    started = time.monotonic()
    held = flag.exists()
    while flag.exists():
        time.sleep(0.05)
    with log.open("a") as output:
        output.write(json.dumps({"agent": payload.get("agent_id"),
                                 "event": payload["hook_event_name"], "held": held,
                                 "seconds": round(time.monotonic() - started, 3)}) + "\n")


class Hold(Transport):
    def __init__(self, target, gap, *, enabled=True, tool_failure=False):
        super().__init__(target, "401", gap)
        self.name = f"{target}-{gap}s-" + (
            "control" if not enabled else "failed-tool" if tool_failure else "hold")
        self.enabled = enabled
        self.tool_failure = tool_failure

    def _bash(self, worker):
        calls = super()._bash(worker)
        if self.tool_failure:
            calls[0]["input"]["command"] += "; exit 3"
        return calls

    def _swap(self, server):
        super()._swap(server)
        self.flag.unlink()

    def _status(self, server, token):
        expected = "b" if server.cut is not None else "a"
        return 200 if token == expected else 401

    def configure(self, root):
        self.flag = root / "hold"
        self.log = root / "holds.jsonl"
        self.flag.touch()
        settings = root / "launch-settings.json"
        invoke = shlex.join([sys.executable, "-B", str(Path(__file__).resolve()), "_wait",
                             str(self.flag), str(self.log)])
        hooks = command("PostToolBatch", invoke, 240) if self.enabled else {}
        settings.write_text(json.dumps(hooks))
        return settings

    def evidence(self, root, server):
        return {}

    def arguments(self, cli):
        return cli_args(cli, MAIN)

    def run(self, cli):
        with scratch() as directory, fixture(self.script) as (server, dead_port):
            root = Path(directory)
            home, self.work = self.setup(root)
            settings = self.configure(root)
            port = server.server_port
            env = environment(home, self.config, port, dead_port)
            fence = Fence(port)
            argv = self.arguments(cli)
            argv[1:1] = ["--settings", str(settings)]
            self.watch = CredentialWatch(self.config)
            with ThreadPoolExecutor(max_workers=1) as pool:
                control = pool.submit(self.control, server)
                try:
                    code, out, err = capture(fence, argv, env, self.work, self.outage + 30)
                finally:
                    self.stopping.set()
                    try:
                        control.result()
                    finally:
                        if fence.listener is not None:
                            fence.close()
                        self.watch.close()

            ids = {ident: worker for worker, ident in self.transcript_ids().items()}
            holds = [{**row, "agent": ids.get(row["agent"], "unknown") if row["agent"] else "main"}
                     for row in objects(self.log)]
            participants = {}
            for worker in self.participants:
                rows = [row for row in server.rows
                        if row["thread"] == worker and row["at"] >= server.cut]
                requests = [(row["token"], row["status"], row.get("bash_marker", False))
                            for row in rows]
                participants[worker] = {
                    "runs": (self.work / f"calls-{worker}").read_text().count("\n"),
                    "requests": requests,
                    "hold_seconds": [row["seconds"] for row in holds if row["held"]
                                     and row["event"] == "PostToolBatch" and row["agent"] == worker],
                }
            return {
                "case": self.name, "exit": code, "done": DONE in out,
                "refusals": sum(row["status"] == 401 for row in server.rows),
                "fixture_error": "OAuth token revoked" in (out + err),
                "participants": participants,
                **self.evidence(root, server),
            }

    def check(self, result):
        assert result["exit"] == (0 if self.enabled else 1), result
        if self.enabled:
            assert result["done"] and not result["refusals"], result
        else:
            assert result["fixture_error"] and result["refusals"], result
        for row in result["participants"].values():
            assert row["runs"] == 1, result
            expected = ("b", 200) if self.enabled else ("a", 401)
            assert row["requests"] and row["requests"][0] == (*expected, True), result
            if self.enabled:
                assert any(self.outage - 2 < elapsed < self.outage + 2
                           for elapsed in row["hold_seconds"]), result
            else:
                assert not row["hold_seconds"] and all(status == 401
                                                       for _, status, _ in row["requests"]), result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    cases = [Hold(target, gap) for gap in (15, 100) for target in ("main", "background")]
    cases += [Hold(target, 15, tool_failure=True) for target in ("main", "background")]
    cases += [Hold(target, 15, enabled=False) for target in ("main", "background")]

    def verify(case):
        result = case.run(cli)
        print(json.dumps(result, sort_keys=True), flush=True)
        case.check(result)

    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(verify, cases))


if __name__ == "__main__":
    if sys.argv[1:2] == ["_wait"]:
        wait_hook(Path(sys.argv[2]), Path(sys.argv[3]))
    else:
        main()
