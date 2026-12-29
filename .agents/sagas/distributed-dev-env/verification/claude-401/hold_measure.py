#!/usr/bin/env python3
"""Measure two other hook boundaries and the absent-file shell cost."""

import argparse
import contextlib
import json
from pathlib import Path
import shlex
import shutil
from statistics import median, quantiles
import subprocess
import time

from hold_cases import HookCase, LAUNCH, interactive_fixture
from interactive import wait_for
from observe import objects
from provider import DONE, block_text, tool
from run import content
from runner import fixture, preflight, scratch

OWNER = "fixture: keep the owner's exact prompt"
WORKER = "fixture: keep the subagent's exact prompt"
ENTRY_EVENTS = ("UserPromptSubmit", "SubagentStart")


class EntryProbe(HookCase):
    def configure(self, root):
        path = super().configure(root)
        settings = json.loads(path.read_text())
        settings["hooks"][self.mode] = settings["hooks"].pop("PostToolBatch")
        path.write_text(json.dumps(settings))
        return path

    def script(self, server, request, token):
        blocks = [block for message in request.get("messages", []) for block in content(message)]
        texts = [block.get("text") for block in blocks if block.get("type") == "text"]
        target = OWNER if self.mode == "UserPromptSubmit" else WORKER
        has_agent_result = any(block.get("tool_use_id") == "toolu_fixture_entry_worker"
                               for block in blocks)
        with server.lock:
            expected = "a" if server.swapped is None else "b"
            status = 200 if token == expected else 401
            if target in texts:
                server.rows.append({"at": server.elapsed(), "token": token, "status": status})
        if status == 401:
            return status, []
        if self.mode == "SubagentStart" and OWNER in texts and WORKER not in texts and not has_agent_result:
            return 200, [tool("Agent", "entry_worker", description="Measure fixture subagent entry",
                              subagent_type="general-purpose", prompt=WORKER, run_in_background=False)]
        return 200, [block_text(DONE)]


def measure_entry(cli, agentd, event):
    case = EntryProbe(event, agentd)
    with scratch() as directory, fixture(case.script) as (server, dead_port), contextlib.ExitStack() as stack:
        pane = interactive_fixture(Path(directory), case, server, dead_port, cli, stack)
        pane.prompt(OWNER)
        hooks = wait_for(lambda: list(objects(case.trace)), timeout=5) or []
        hook = hooks[0] if hooks else None
        if hook:
            time.sleep(max(0, hook["at"] + 3 - time.monotonic()))
        case._swap(server)

        def wire():
            with server.lock:
                return server.rows[:]

        requests = wait_for(wire, timeout=5) or []
        first = requests[0] if requests else None
        return {
            "event": event, "hook_started": bool(hook), "exact_prompt_seen": bool(first),
            "first_request_token": first["token"] if first else None,
            "first_request_status": first["status"] if first else None,
            "delayed_until_release": bool(first and first["at"] >= server.swapped),
            "hold_seconds": (round(server.start + first["at"] - hook["at"], 3)
                             if first and hook else None),
        }


def measure_shell(agentd):
    samples = 50
    with scratch() as directory:
        path = str(Path(directory) / "claude-hold.json")
        invoke = shlex.join([agentd, "claude-hold-hook", "--runtime-dir", directory, "--launch", LAUNCH])
        shell_test = f'if [ -f {shlex.quote(path)} ]; then {invoke} --parent "$$" >/dev/null 2>&1 || :; fi; exit 0'
        for shell in ("/bin/sh", "/bin/bash"):
            results = {"plain_exit": [], "absent_hold": []}
            for _ in range(samples):
                for kind, script in (("plain_exit", "exit 0"), ("absent_hold", shell_test)):
                    before = time.perf_counter_ns()
                    subprocess.run([shell, "-c", script], cwd=directory, env={},
                                   check=True, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                   timeout=2)
                    results[kind].append((time.perf_counter_ns() - before) / 1e6)
            yield {"shell": shell, "samples_each": samples, "milliseconds": {
                kind: {"median": round(median(values), 3), "p95": round(quantiles(values, n=20)[18], 3)}
                for kind, values in results.items()
            }}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--agentd", type=Path, required=True)
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    cli = str(Path(args.claude).resolve())
    agentd = str(args.agentd.resolve(strict=True))
    preflight(cli)
    for event in ENTRY_EVENTS:
        print(json.dumps(measure_entry(cli, agentd, event), sort_keys=True), flush=True)
    for result in measure_shell(agentd):
        print(json.dumps(result, sort_keys=True), flush=True)


if __name__ == "__main__":
    main()
