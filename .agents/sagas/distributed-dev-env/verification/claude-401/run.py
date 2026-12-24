#!/usr/bin/env python3
"""Run Claude Code 2.1.354 against a synthetic loopback provider."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import threading
import time

from loopback import Fence
from observe import CredentialWatch, objects, summarize_transcripts
from provider import DONE, MAIN, block_text, tool
from runner import (
    VERSION, capture, cli_args, environment, fixture, preflight, scratch, seed,
    start, write_token,
)

RESUME = "fixture:resume"
WORKERS = ("one", "two", "three")


def content(message):
    value = message.get("content", [])
    return [block_text(value)] if isinstance(value, str) else value


def tool_result_text(block):
    body = block.get("content", "")
    if isinstance(body, str):
        return body
    return "\n".join(item.get("text", "") for item in body if isinstance(item, dict))


def wire_shape(messages):
    shapes = []
    known = {"text", "tool_result", "tool_use", "thinking"}
    for message in messages:
        shapes.append({
            "role": message.get("role") if message.get("role") in ("user", "assistant") else "other",
            "blocks": [block["type"] if block["type"] in known else "other"
                       for block in content(message)],
            "has_resume_marker": any(RESUME in str(block.get("text", ""))
                                     for block in content(message)),
        })
    return shapes


def result_summary(block, known_ids):
    text = tool_result_text(block)
    return {
        "keys": sorted(block),
        "content_type": type(block["content"]).__name__,
        "has_resume_hint": "resume" in text.lower(),
        "workers_named_by_id": [worker for worker, ident in known_ids.items() if ident in text],
        "is_error": block.get("is_error"),
        "has_fixture_error": "OAuth token revoked" in text,
        "has_api_termination": "Agent terminated early due to an API error" in text,
        "has_launch_notice": "launched" in text.lower(),
        "has_agent_async_notice": "async" in text.lower(),
        "agent_fields": sorted(set(re.findall(
            r"(?:^|\s|<)(agentId|agent-id|task-id|status|description|output-file|tool-use-id)"
            r"[:>]", text, flags=re.MULTILINE))),
    }


def notification_summary(text, known_ids):
    return {
        "fields": sorted(set(re.findall(
            r"<(task-id|agent-id|tool-use-id|output-file|status|summary|result)>", text))),
        "workers_named_by_id": [worker for worker, ident in known_ids.items() if ident in text],
        "has_failed_status": "<status>failed</status>" in text,
        "has_completed_status": "<status>completed</status>" in text,
        "has_fixture_error": "OAuth token revoked" in text,
        "has_fixture_done": DONE in text,
    }


class Scenario:
    def __init__(self, name, target="main", gap=None, fault="401", count=1, background=False,
                 settings=None, resume=False, parent_fails=False, timeout=15):
        self.name = name
        self.target = target
        self.gap = gap
        self.fault = fault
        self.count = count
        self.background = background
        self.settings = settings or {}
        self.resume = resume
        self.parent_fails = parent_fails
        self.timeout = timeout
        self.workers = WORKERS[:count]
        self.waiting = set()
        self.cut_ready = threading.Event()
        self.swap_timer = None
        self.failed_snapshot = None
        self.tool_names = set()

    def _swap(self, server):
        with server.lock:
            self._write_replacement(server)

    def _write_replacement(self, server):
        write_token(self.config, "b")
        server.swapped = server.elapsed()

    def _maybe_cut(self, server, worker):
        self.waiting.add(worker)
        expected = 1 if self.target == "main" else self.count
        if len(self.waiting) == expected and server.cut is None:
            server.cut = server.elapsed()
            if self.gap is not None and self.gap > 0:
                self.swap_timer = threading.Timer(self.gap, self._swap, (server,))
                self.swap_timer.start()
            self.cut_ready.set()

    def _bash(self, worker):
        marker = f"fixture:marker-{worker}"
        command = f"printf '%s\\n' {marker} >> calls-{worker}; printf '%s\\n' {marker}"
        return [tool("Bash", "bash_" + worker, command=command,
                     description="Record a synthetic fixture marker")]

    def _spawn_agents(self):
        return [tool("Agent", "agent_" + worker, description=f"Fixture worker {worker}",
                     subagent_type="general-purpose", prompt=f"fixture:worker-{worker}",
                     run_in_background=self.background) for worker in self.workers]

    def _send_messages(self, ids):
        return [tool("SendMessage", "send_" + worker, to=ident,
                     message=f"{RESUME}-{worker}", summary="Resume fixture worker")
                for worker, ident in ids.items()]

    def _status(self, server, token):
        if self.fault == "reset" and server.cut is not None and server.swapped is None:
            return "reset"
        expected = "b" if server.cut is not None else "a"
        return 200 if token == expected else 401

    def script(self, server, request, token):
        messages = request.get("messages", [])
        blocks = [block for message in messages for block in content(message)]
        texts = [str(block.get("text", "")) for block in blocks if block["type"] == "text"]
        first_marker = next((x for x in texts if MAIN in x or "fixture:worker-" in x), "")
        worker = next((name for name in self.workers if f"fixture:worker-{name}" in first_marker),
                      "main")
        payload = json.dumps(messages)
        resumed = RESUME in payload
        marker = any(block.get("tool_use_id") == f"toolu_fixture_bash_{worker}"
                     and f"fixture:marker-{worker}" in tool_result_text(block)
                     for block in blocks if block["type"] == "tool_result")
        observed_tools = {entry["name"]: entry for entry in request.get("tools", [])}
        parent_results = [block for block in blocks if block["type"] == "tool_result"
                          and block.get("tool_use_id", "").startswith("toolu_fixture_agent_")]
        notifications = [text for text in texts if "<task-notification>" in text]

        # Three workers must all finish Bash before we return the first 401.
        if worker != "main" and marker and not resumed and server.cut is None:
            with server.lock:
                self._maybe_cut(server, worker)
            if not self.cut_ready.wait(timeout=5):
                return 500, []

        with server.lock:
            self.tool_names.update(set(observed_tools) & {"Agent", "Bash", "SendMessage"})
            if self.target == "main" and worker == "main" and marker and server.cut is None:
                self._maybe_cut(server, worker)
            at = server.elapsed()
            status = self._status(server, token)
            request_row = {"at": at, "token": token, "thread": worker, "messages": len(messages),
                           "status": status, "file_accesses": self.watch.accesses()}
            if marker:
                request_row["bash_marker"] = True
                if self.resume and worker != "main":
                    request_row["wire_shape"] = wire_shape(messages)
            if resumed:
                request_row["resume_marker"] = True
                if worker != "main":
                    request_row["original_worker_prompt"] = f"fixture:worker-{worker}" in first_marker
                    request_row["prior_bash_call"] = any(
                        block["type"] == "tool_use"
                        and block.get("id") == f"toolu_fixture_bash_{worker}" for block in blocks)
            visible_ids = {}
            if parent_results or notifications:
                known_ids = self.transcript_ids()
                if parent_results:
                    request_row["parent_results"] = [result_summary(item, known_ids)
                                                     for item in parent_results]
                if notifications:
                    request_row["notifications"] = [notification_summary(text, known_ids)
                                                    for text in notifications]
                context = "\n".join([*map(tool_result_text, parent_results), *notifications])
                visible_ids = {name: ident for name, ident in known_ids.items()
                               if ident in context}
            server.rows.append(request_row)
            if status != 200:
                if self.gap == 0 and server.swapped is None:
                    self._write_replacement(server)
                return status, []

            if worker != "main":
                return 200, [block_text(DONE)] if marker else self._bash(worker)
            if first_marker == "":
                return 200, [block_text(DONE)]
            if self.target == "main":
                return 200, [block_text(DONE)] if marker else self._bash(worker)
            if resumed:
                if "toolu_fixture_send_" in payload:
                    joined = json.dumps(parent_results)
                    request_row["prior_agent_results"] = "toolu_fixture_agent_" in joined
                    request_row["send_results"] = {
                        "keys": sorted({k for item in blocks if item["type"] == "tool_result"
                                        and item.get("tool_use_id", "").startswith(
                                            "toolu_fixture_send_") for k in item}),
                        "tool_errors": sum(bool(item.get("is_error")) for item in blocks
                                           if item["type"] == "tool_result"
                                           and item.get("tool_use_id", "").startswith(
                                               "toolu_fixture_send_")),
                    }
                    return 200, [block_text(DONE)]
                ids = visible_ids if self.background else self.transcript_ids()
                request_row["resume_ids"] = {"from_parent": sorted(visible_ids),
                                             "from_journal_only": sorted(set(ids) - visible_ids.keys())}
                return 200, self._send_messages(ids) or [block_text(DONE)]
            if parent_results:
                return 200, [block_text(DONE)]
            return 200, self._spawn_agents()

    def transcript_ids(self):
        ids = {}
        for path in self.config.glob("projects/*/*/subagents/agent-*.jsonl"):
            for row in objects(path):
                message = row.get("message")
                if not isinstance(message, dict) or message.get("role") != "user":
                    continue
                prompt = json.dumps(message)
                for worker in self.workers:
                    if f"fixture:worker-{worker}" in prompt:
                        ids.setdefault(worker, path.stem.removeprefix("agent-"))
                break
        return ids

    def setup(self, root):
        home, self.config, work = seed(root)
        self.hooks = root / "hooks.jsonl"
        command = shlex.join([sys.executable, str(Path(__file__).with_name("observe.py")),
                              str(self.hooks)])
        hook = [{"hooks": [{"type": "command", "command": command}]}]
        (self.config / "settings.json").write_text(json.dumps({
            "hooks": {event: hook for event in ("SubagentStop", "StopFailure")},
        }))
        return home, work

    def _conversation(self, server, fence, argv, env, work):
        process = start(fence, argv, env, work, subprocess.PIPE)
        responses = []
        changed = threading.Condition()

        def read_output():
            for line in process.stdout:
                try:
                    result = json.loads(line)
                except json.JSONDecodeError:
                    continue
                if result.get("type") == "result":
                    with changed:
                        responses.append({"subtype": result.get("subtype"),
                                          "is_error": result.get("is_error"),
                                          "is_done": DONE in str(result.get("result", "")),
                                          "has_fixture_error": "OAuth token revoked" in
                                          str(result.get("result", ""))})
                        changed.notify_all()

        reader = threading.Thread(target=read_output)
        reader.start()

        def prompt(text):
            process.stdin.write(json.dumps({"type": "user", "message": {
                "role": "user", "content": text}}) + "\n")
            process.stdin.flush()

        try:
            prompt(MAIN)
            deadline = time.monotonic() + self.timeout
            while time.monotonic() < deadline:
                failed = summarize_transcripts(self.config)
                failures = sum("assistant with API error" in case["jsonl"] for case in failed)
                if failures >= self.count:
                    if self.failed_snapshot is None:
                        self.failed_snapshot = failed
                    if self.parent_fails:
                        if any(turn["is_error"] for turn in responses):
                            break
                    else:
                        if server.swapped is None:
                            self._swap(server)
                        if self._parent_saw_failure(server, responses):
                            break
                if process.poll() is not None:
                    break
                with changed:
                    changed.wait(timeout=0.025)
            if self.failed_snapshot and server.swapped is None:
                self._swap(server)
            if self.resume and self.failed_snapshot and process.poll() is None:
                prompt(f"{MAIN} {RESUME}")
                deadline = time.monotonic() + self.timeout
                while time.monotonic() < deadline:
                    with server.lock:
                        completed = {
                            worker for row in server.rows if row["status"] == 200
                            for notice in row.get("notifications", [])
                            if notice["has_completed_status"] and notice["has_fixture_done"]
                            for worker in notice["workers_named_by_id"]
                        }
                    if completed.issuperset(self.workers) and len(responses) >= 2:
                        break
                    if process.poll() is not None:
                        break
                    with changed:
                        changed.wait(timeout=0.025)
        finally:
            process.stdin.close()
            try:
                process.wait(timeout=3)
            except subprocess.TimeoutExpired:
                os.killpg(process.pid, signal.SIGKILL)
                process.wait()
            reader.join()
            process.stdout.close()
            process.stderr.close()
        return responses

    def _parent_saw_failure(self, server, responses):
        with server.lock:
            accepted = [row for row in server.rows if row["thread"] == "main"
                        and row["status"] == 200]
        if not self.background:
            return responses and any(result["has_fixture_error"] for row in accepted
                                     for result in row.get("parent_results", []))
        notified = {worker for row in accepted
                    for notice in row.get("notifications", []) if notice["has_failed_status"]
                    for worker in notice["workers_named_by_id"]}
        return len(responses) > 1 and notified.issuperset(self.workers)

    def run(self, cli):
        with scratch() as directory, fixture(self.script) as (server, dead_port):
            home, work = self.setup(Path(directory))
            self.watch = CredentialWatch(self.config)
            fence = Fence(server.server_port)
            env = environment(home, self.config, server.server_port, dead_port)
            env.update(self.settings)
            argv = cli_args(cli, MAIN)
            result = {}
            try:
                if self.resume:
                    sessions = argv[:-2] + ["--input-format", "stream-json"]
                    result["turns"] = self._conversation(server, fence, sessions, env, work)
                else:
                    code, stdout, stderr = capture(fence, argv, env, work, timeout=self.timeout)
                    result.update(exit=code, done=DONE in stdout,
                                  fixture_error="OAuth token revoked" in (stdout + stderr))
            except subprocess.TimeoutExpired:
                result["timeout"] = True
            finally:
                if self.swap_timer:
                    self.swap_timer.cancel()
                    self.swap_timer.join()
                if fence.listener is not None:
                    fence.close()
                result["file_accesses_after_last_request"] = self.watch.accesses()
                self.watch.close()
            result.update(case=self.name, cut=server.cut, swap=server.swapped, end=server.elapsed(),
                          rows=server.rows, tools=sorted(self.tool_names),
                          bash_runs={worker: len(path.read_text().splitlines())
                                     for worker in ("main", *self.workers)
                                     if (path := work / f"calls-{worker}").exists()},
                          hooks=list(objects(self.hooks)))
            if self.target != "main":
                result.update(failed_transcripts=self.failed_snapshot,
                              end_transcripts=summarize_transcripts(self.config))
            return result


def publish(result, results):
    results.append(result)
    print(json.dumps(result, sort_keys=True), flush=True)


def run_cases(cli, cases, results):
    with ThreadPoolExecutor(max_workers=2) as pool:
        for result in pool.map(lambda case: case.run(cli), cases):
            publish(result, results)


def recovered(result, target):
    thread = "main" if target == "main" else WORKERS[0]
    return any(row["thread"] == thread and row["at"] >= result["cut"]
               and row["status"] == 200 and row["token"] == "b"
               for row in result["rows"])


def edge(cli, target):
    low, high = 0.2, 2.3
    tests = []

    def trial(gap, kind):
        result = Scenario(f"{target}-{kind}", target=target, gap=gap).run(cli)
        if result["cut"] is None:
            raise RuntimeError(f"{target} never reached the 401 cut")
        result.update(requested_gap=gap, recovered=recovered(result, target))
        tests.append(result)
        return result["recovered"]

    if not trial(low, "bracket") or trial(high, "bracket"):
        raise RuntimeError(f"{target} did not bracket the 401 recovery edge")
    for _ in range(4):
        gap = round((low + high) / 2, 3)
        if trial(gap, "bisect"):
            low = gap
        else:
            high = gap
    # Jitter makes the edge a band. Repeat the same point three times.
    gap = round((low + high) / 2, 3)
    for _ in range(3):
        trial(gap, "edge")
    return tests


def standard_suite(cli):
    started = time.monotonic()
    results = []
    run_cases(cli, [
        Scenario("main-default"), Scenario("foreground-default", target="subagent"),
        Scenario("background-default", target="subagent", background=True),
        Scenario("wait-ms-60000", gap=2.3, settings={"CLAUDE_CODE_OAUTH_401_WAIT_MS": "60000"}),
        Scenario("wait-ms-60000-subagent", target="subagent", gap=2.3,
                 settings={"CLAUDE_CODE_OAUTH_401_WAIT_MS": "60000"}),
        Scenario("max-retries-0", settings={"CLAUDE_CODE_MAX_RETRIES": "0"}),
        Scenario("max-retries-0-swap", gap=0.4, settings={"CLAUDE_CODE_MAX_RETRIES": "0"}),
        Scenario("max-retries-4", gap=2.3, settings={"CLAUDE_CODE_MAX_RETRIES": "4"}),
        Scenario("watchdog-1", gap=2.3, settings={"CLAUDE_CODE_RETRY_WATCHDOG": "1"}),
        Scenario("reset-swap", fault="reset", gap=0.8),
        Scenario("resume-one", target="subagent", resume=True),
        Scenario("resume-three", target="subagent", count=3, background=True, resume=True),
        Scenario("parent-fails", target="subagent", background=True, resume=True,
                 parent_fails=True),
    ], results)
    with ThreadPoolExecutor(max_workers=2) as pool:
        for tests in pool.map(lambda target: edge(cli, target), ("main", "subagent")):
            for result in tests:
                publish(result, results)
    print(json.dumps({"suite_seconds": round(time.monotonic() - started, 3),
                      "cases": len(results)}), flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--probe", action="store_true", help="run only the pinned file-token control")
    parser.add_argument("--long-reset", action="store_true",
                        help="measure only the full, unmodified transport retry horizon")
    parser.add_argument("--case", choices=("main", "subagent", "background", "resume", "three",
                                           "parent-fails", "reset"))
    parser.add_argument("--gap", type=float, help="seconds between first rejection and swap")
    args = parser.parse_args()
    if not args.claude:
        parser.error(f"Claude Code {VERSION} must be installed")
    if args.long_reset and args.case:
        parser.error("--long-reset runs on its own")
    if args.gap is not None and (not args.case or not 0 <= args.gap <= 180):
        parser.error("--gap needs --case and must be between 0 and 180 seconds")
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    if args.probe:
        return
    if args.long_reset:
        publish(Scenario("reset-default", fault="reset", timeout=250).run(cli), [])
    elif args.case:
        name = args.case
        scenario = Scenario(name, target="main" if name in ("main", "reset") else "subagent",
                            gap=args.gap, fault="reset" if name == "reset" else "401",
                            count=3 if name == "three" else 1,
                            background=name in ("background", "three", "parent-fails"),
                            resume=name in ("resume", "three", "parent-fails"),
                            parent_fails=name == "parent-fails")
        publish(scenario.run(cli), [])
    else:
        standard_suite(cli)


if __name__ == "__main__":
    main()
