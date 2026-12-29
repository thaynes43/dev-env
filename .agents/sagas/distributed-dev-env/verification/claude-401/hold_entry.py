#!/usr/bin/env python3
"""Send new prompts and start subagents while the provider refuses the old login."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import json
from pathlib import Path
import shutil
import time

from hold_cases import HookCase, STATUS, interactive_fixture
from interactive import wait_for
from observe import objects
from provider import DONE, block_text, tool
from run import content
from runner import fixture, preflight, scratch

OWNER = "fixture: keep the owner's exact prompt"
SECOND = "fixture: a second prompt during the hold"
WORKER = "fixture: keep the subagent's exact prompt"
GAP = 15
CASES = ("prompt", "two-prompts", "subagent", "interrupt",
         "prompt-control", "subagent-control")


def in_composer(screen):
    # The composer is the last block between two borders. Earlier rows are history.
    rows = screen.splitlines()
    borders = [i for i, row in enumerate(rows) if row.startswith("────────────────")]
    return len(borders) >= 2 and OWNER in " ".join(rows[borders[-2] + 1:borders[-1]])


class Entry(HookCase):
    """A login change that starts just before the request under test."""

    def __init__(self, name, agentd):
        super().__init__(name, agentd)
        self.kind = name.removesuffix("-control")
        self.guarded = not name.endswith("-control")
        self.event = "SubagentStart" if self.kind == "subagent" else "UserPromptSubmit"

    def configure(self, root):
        path = super().configure(root)
        settings = json.loads(path.read_text())
        # A guarded launch has all three events. A control has only the first one.
        hold = settings["hooks"]["PostToolBatch"]
        if self.guarded:
            settings["hooks"].update(UserPromptSubmit=hold, SubagentStart=hold)
        path.write_text(json.dumps(settings))
        self.hold = self.flag.read_text()
        if self.kind == "subagent":
            self.flag.unlink()
        return path

    def write_hold(self):
        ready = self.flag.with_suffix(".new")
        ready.write_text(self.hold)
        ready.chmod(0o600)
        ready.replace(self.flag)

    def script(self, server, request, token):
        texts, results = [], set()
        for message in request.get("messages", []):
            for block in content(message):
                if block.get("type") == "text":
                    texts.append(block.get("text"))
                results.add(block.get("tool_use_id"))
        # Requests for a title carry the prompt too, but none of the turn's tools.
        turn = bool(request.get("tools"))
        worker = WORKER in texts
        with server.lock:
            old_works = server.cut is None
            status = 200 if token == ("a" if old_works else "b") else 401
            server.rows.append({
                "at": server.elapsed(), "token": token, "status": status, "turn": turn,
                "owner": texts.count(OWNER), "second": texts.count(SECOND), "worker": worker})
            if (status == 200 and self.kind == "subagent" and turn and OWNER in texts and not worker
                    and "toolu_fixture_entry_worker" not in results):
                # The hold and the end of the old login come after the parent's answer
                # and before the subagent's request.
                self.write_hold()
                server.cut = server.elapsed()
                return 200, [tool("Agent", "entry_worker", description="Start a fixture subagent",
                                  subagent_type="general-purpose", prompt=WORKER,
                                  run_in_background=True)]
        return (401, []) if status == 401 else (200, [block_text(DONE)])


def run(cli, agentd, name):
    case = Entry(name, agentd)
    with scratch() as directory, fixture(case.script) as (server, dead_port), contextlib.ExitStack() as stack:
        pane = interactive_fixture(Path(directory), case, server, dead_port, cli, stack)

        def wire(**want):
            with server.lock:
                return [row for row in server.rows if row["turn"]
                        and all(bool(row[key]) == value for key, value in want.items())]

        if case.kind != "subagent":
            with server.lock:
                server.cut = server.elapsed()
        pane.prompt(OWNER)
        target = {"worker": True} if case.kind == "subagent" else {"owner": True}
        result = {"case": name}
        if case.guarded:
            if not wait_for(lambda: list(objects(case.trace)), timeout=8):
                raise RuntimeError("the hold did not start")
            result["status_shown"] = bool(wait_for(lambda: STATUS in pane.screen(), timeout=3))
        else:
            wait_for(lambda: wire(status=False) or [r for r in wire(**target) if r["status"] == 401],
                     timeout=8)
        if case.kind == "two-prompts":
            pane.prompt(SECOND)
        if case.kind == "interrupt":
            pane.keys("Escape")
            result["ended_before_release"] = bool(wait_for(
                lambda: STATUS not in pane.screen() and "esc to interrupt" not in pane.screen(), timeout=4))
        time.sleep(max(0, server.cut + GAP - server.elapsed()))
        case._swap(server)
        if case.kind == "interrupt" or not case.guarded:
            time.sleep(2)
        else:
            wanted = {"second": True} if case.kind == "two-prompts" else target
            wait_for(lambda: wire(**wanted), timeout=8)
            time.sleep(1)
        rows = wire(**target)
        after = [row for row in rows if row["at"] >= server.cut]
        result.update(
            refusals=sum(row["status"] == 401 for row in wire()),
            other_refusals=sum(row["status"] == 401 and not row["turn"] for row in server.rows),
            requests=[(row["token"], row["status"], row["at"] >= server.swapped) for row in after],
            owner_copies=max((row["owner"] for row in server.rows if row["turn"]), default=0),
            second_copies=max((row["second"] for row in server.rows if row["turn"]), default=0),
            hooks=[row["event"] for row in objects(case.trace)],
            prompt_in_composer=in_composer(pane.screen()))
    return case, result


def check(case, result):
    if not case.guarded:
        assert result["refusals"] and result["requests"][0][:2] == ("a", 401), result
        return
    assert case.event in result["hooks"] and result["refusals"] == 0, result
    assert result["other_refusals"] == 0, result
    if case.kind == "interrupt":
        assert result["ended_before_release"] and not result["requests"], result
        assert result["prompt_in_composer"], result
        return
    assert result["status_shown"] and result["requests"][0] == ("b", 200, True), result
    assert result["owner_copies"] == 1, result
    if case.kind == "two-prompts":
        assert result["second_copies"] == 1, result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--agentd", type=Path, required=True)
    parser.add_argument("--case", choices=CASES)
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    cli = str(Path(args.claude).resolve())
    agentd = str(args.agentd.resolve(strict=True))
    preflight(cli)

    def verify(name):
        case, result = run(cli, agentd, name)
        print(json.dumps(result, sort_keys=True), flush=True)
        check(case, result)

    with ThreadPoolExecutor(max_workers=2) as pool:
        list(pool.map(verify, (args.case,) if args.case else CASES))


if __name__ == "__main__":
    main()
