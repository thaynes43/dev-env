#!/usr/bin/env python3
"""Exercise the hold helper and CLI boundary with synthetic logins only."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import json
import os
from pathlib import Path
import shlex
import shutil
import sys
import time

from hold import Hold, command
from interactive import Pane, append, at_prompt, wait_for
from observe import CredentialWatch, objects
from provider import MAIN, MODEL, tool
from run import content, tool_result_text
from runner import environment, fixture, preflight, scratch

SCRIPT = Path(__file__).resolve()
LAUNCH = "fixture-hold-launch"
STATUS = "Waiting for the Claude login to change"
DRAFT = "fixture:unsent draft"
CASES = ("parallel", "user-hook", "timeout", "crash", "interrupt")


def instrument(mode, log, *argv):
    payload = json.load(sys.stdin)
    if mode == "parallel-read":
        work = Path(log)
        worker = Path(payload["tool_input"]["file_path"]).stem
        if worker not in ("main", "parallel"):
            raise RuntimeError("unexpected synthetic read")
        with (work / f"calls-{worker}").open("a") as output:
            output.write("fixture:read\n")
        if not wait_for(lambda: (work / "release").exists(), timeout=12):
            raise RuntimeError("parallel reads did not both reach their hook")
        return
    append(Path(log), {"event": payload["hook_event_name"], "at": time.monotonic(),
                       "pid": os.getpid()})
    if mode == "crash":
        # The helper's panic status must be handled by the surviving shell.
        os._exit(2)
    if argv:
        os.execv(argv[0], argv)


def host_uptime_ns():
    return time.clock_gettime_ns(time.CLOCK_BOOTTIME)


def left_running(pid):
    try:
        stat = Path(f"/proc/{pid}/stat").read_text()
    except FileNotFoundError:
        return False
    return stat.rsplit(")", 1)[1].split()[0] != "Z"


class HookCase(Hold):
    def __init__(self, mode, agentd):
        super().__init__("main", 3 if mode in ("parallel", "user-hook") else 20)
        self.name = self.mode = mode
        self.agentd = agentd
        self.extra_tool_result = False
        self.interrupt_requests = []

    def _bash(self, worker):
        if self.mode == "parallel":
            return [tool("Read", "bash_" + name, file_path=str(self.work / f"{name}.txt"))
                    for name in ("main", "parallel")]
        return super()._bash(worker)

    def arguments(self, cli):
        args = super().arguments(cli)
        if self.mode == "parallel":
            args.insert(args.index("--"), "Read")
        return args

    def control(self, server):
        if self.mode == "parallel" and not wait_for(
                lambda: all((self.work / f"calls-{name}").exists()
                            for name in ("main", "parallel")), timeout=10):
            raise RuntimeError("the read-only tools did not start concurrently")
        super().control(server)

    def script(self, server, request, token):
        if self.mode == "interrupt":
            blocks = [block for message in request.get("messages", []) for block in content(message)]
            texts = [block.get("text", "") for block in blocks if block["type"] == "text"]
            self.interrupt_requests.append({
                "at": server.elapsed(),
                "turn_state": any(
                    key == "toolu_fixture_bash_main" for block in blocks
                    for key in (block.get("id"), block.get("tool_use_id"))),
                "owner_prompt": MAIN in texts,
                "draft": any(DRAFT in item for item in texts),
                "title_prompt": "title" in json.dumps(request.get("system", "")).lower()
                or any("title" in item.lower() for item in texts),
                "model_matches_turn": request.get("model") == MODEL,
            })
        if self.mode == "parallel":
            self.extra_tool_result |= any(
                block.get("tool_use_id") == "toolu_fixture_bash_parallel"
                and "fixture:marker-parallel" in tool_result_text(block)
                for message in request.get("messages", []) for block in content(message)
            )
        return super().script(server, request, token)

    def _status(self, server, token):
        if self.mode in ("timeout", "crash"):
            return 200 if token == "a" else 401
        return super()._status(server, token)

    def configure(self, root):
        runtime = root / "runtime"
        runtime.mkdir()
        self.flag = runtime / "claude-hold.json"
        self.flag.touch(mode=0o600)
        self.flag.write_text(json.dumps({
            "version": 1, "launch": LAUNCH, "generation": 1,
            "boot": Path("/proc/sys/kernel/random/boot_id").read_text().strip(),
            "endBootNs": host_uptime_ns() + 35_000_000_000,
        }))
        self.log, self.trace = root / "holds.jsonl", root / "helper.jsonl"
        self.user = root / "user-hook.jsonl"
        settings = root / "launch-settings.json"
        invoke = shlex.join([sys.executable, "-B", str(SCRIPT), "_hook", self.mode,
                             str(self.trace), self.agentd, "claude-hold-hook", "--runtime-dir",
                             str(runtime), "--launch", LAUNCH])
        shell = f'if [ -f {shlex.quote(str(self.flag))} ]; then {invoke} --parent "$$" >/dev/null 2>&1 || :; fi; exit 0'
        hooks = command("PostToolBatch", shell, 2 if self.mode == "timeout" else 240)
        hooks["hooks"]["PostToolBatch"][0]["hooks"][0]["statusMessage"] = STATUS
        settings.write_text(json.dumps(hooks))
        if self.mode == "user-hook":
            config = self.config / "settings.json"
            user = json.loads(config.read_text())
            invoke = shlex.join([sys.executable, "-B", str(SCRIPT), "_hook", "user",
                                 str(self.user)])
            user["hooks"].update(command("PostToolBatch", invoke, 10)["hooks"])
            config.write_text(json.dumps(user))
        if self.mode == "parallel":
            for name in ("main", "parallel"):
                (self.work / f"{name}.txt").write_text(f"fixture:marker-{name}\n")
            invoke = shlex.join([sys.executable, "-B", str(SCRIPT), "_hook", "parallel-read",
                                 str(self.work)])
            config = self.config / "settings.json"
            user = json.loads(config.read_text())
            read_hooks = command("PreToolUse", invoke, 15)["hooks"]
            read_hooks["PreToolUse"][0]["matcher"] = "Read"
            user["hooks"].update(read_hooks)
            config.write_text(json.dumps(user))
        return settings

    def evidence(self, root, server):
        traces = list(objects(self.trace))
        hook = traces[0] if traces else None
        result = next((row for row in server.rows if row.get("bash_marker")), None)
        facts = {
            "started_hooks": [row["event"] for row in traces],
            "tool_result_after_hook_seconds": (
                round(server.start + result["at"] - hook["at"], 3) if hook and result else None),
        }
        if self.mode == "parallel":
            facts.update(parallel_tool_runs=(self.work / "calls-parallel").read_text().count("\n"),
                         parallel_tool_result=self.extra_tool_result)
        if self.mode == "user-hook":
            facts["user_hooks"] = [row["event"] for row in objects(self.user)]
        if self.mode == "timeout" and hook:
            facts["helper_exited"] = bool(wait_for(lambda: not left_running(hook["pid"]), timeout=3))
            facts["hold_still_open_at_completion"] = self.flag.exists()
        return facts

    def check(self, result):
        assert result["exit"] == 0 and result["done"] and not result["refusals"], result
        assert result["started_hooks"] == ["PostToolBatch"], result
        main = result["participants"]["main"]
        token = "a" if self.mode in ("timeout", "crash") else "b"
        assert main["runs"] == 1 and main["requests"] == [(token, 200, True)], result
        elapsed = result["tool_result_after_hook_seconds"]
        if self.mode == "timeout":
            assert 1.8 <= elapsed < 5 and result["helper_exited"], result
            assert result["hold_still_open_at_completion"], result
        elif self.mode == "crash":
            assert 0 <= elapsed < 2, result
        else:
            assert elapsed >= 2.5, result
        if self.mode == "parallel":
            assert result["parallel_tool_runs"] == 1 and result["parallel_tool_result"], result
        if self.mode == "user-hook":
            assert result["user_hooks"] == ["PostToolBatch"], result


def interactive_fixture(root, case, server, dead_port, cli, stack):
    home, case.work = case.setup(root)
    config = case.config
    seed_file = home / ".claude.json"
    seed = json.loads(seed_file.read_text())
    seed_file.unlink()
    seed["projects"] = {str(case.work): {"hasTrustDialogAccepted": True,
                                        "hasCompletedProjectOnboarding": True}}
    (config / ".claude.json").write_text(json.dumps(seed))
    settings = case.configure(root)
    env = environment(home, config, server.server_port, dead_port)
    env.update(TERM="xterm-256color", DISABLE_AUTOUPDATER="1")
    argv = [cli, "--model", MODEL, "--allowedTools", "Bash", "Agent", "--permission-mode",
            "dontAsk", "--setting-sources", "user", "--strict-mcp-config", "--mcp-config",
            '{"mcpServers":{}}', "--settings", str(settings)]
    spec = root / "pane.json"
    spec.write_text(json.dumps({"port": server.server_port, "env": env,
                                "work": str(case.work), "argv": argv}))
    pane = Pane(root, spec, env)
    stack.callback(pane.close)
    case.watch = CredentialWatch(config)
    stack.callback(case.watch.close)
    if not wait_for(lambda: at_prompt(pane.screen())):
        raise RuntimeError("the private CLI did not reach the composer")
    return pane


def interrupt(cli, case):
    with scratch() as directory, fixture(case.script) as (server, dead_port), contextlib.ExitStack() as stack:
        pane = interactive_fixture(Path(directory), case, server, dead_port, cli, stack)
        pane.prompt(MAIN)
        with ThreadPoolExecutor(max_workers=1) as pool:
            control = pool.submit(case.control, server)
            try:
                if not wait_for(lambda: list(objects(case.trace)) and STATUS in pane.screen()):
                    raise RuntimeError("the tool batch did not enter its hold")
                pane.keys("-l", "--", DRAFT)
                draft_before = bool(wait_for(lambda: DRAFT in pane.screen()))
                escape_at = server.elapsed()
                pane.keys("Escape")
                cancelled = bool(wait_for(lambda: "Interrupted" in pane.screen()
                                          and "esc to interrupt" not in pane.screen(), timeout=4))
                draft_after = DRAFT in pane.screen()
                still_open = case.flag.exists()
            finally:
                case.stopping.set()
                control.result()
        case._swap(server)
        time.sleep(1.5)
        screen = pane.screen()
        with server.lock:
            requests_after_cut = [
                {"after_escape_s": round(row["at"] - escape_at, 3),
                 "before_release": row["at"] < server.swapped,
                 "token": row["token"], "status": row["status"],
                 "tool_result": row.get("bash_marker", False)}
                for row in server.rows if row["at"] >= server.cut
            ]
        result = {"case": "interrupt", "draft_before": draft_before,
                  "draft_after": draft_after and DRAFT in screen,
                  "cancelled_before_release": cancelled and still_open,
                  "cancelled_after_release": "Interrupted" in screen and "esc to interrupt" not in screen,
                  "requests_after_cut": requests_after_cut,
                  "wire_after_cut": [{key: value for key, value in row.items() if key != "at"}
                                     for row in case.interrupt_requests if row["at"] >= server.cut],
                  "tool_runs": (case.work / "calls-main").read_text().count("\n")}
    print(json.dumps(result, sort_keys=True), flush=True)
    assert result["draft_before"] and result["draft_after"] and result["tool_runs"] == 1, result
    assert result["cancelled_before_release"] and result["cancelled_after_release"], result
    # The TUI can request a title even for an interrupted turn. Count its
    # requests separately and reject any continuation or draft submission.
    assert all(not (row["turn_state"] or row["owner_prompt"] or row["draft"])
               for row in result["wire_after_cut"]), result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--agentd", type=Path, required=True)
    parser.add_argument("--case", choices=CASES)
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    agentd = str(args.agentd.resolve(strict=True))
    for mode in (args.case,) if args.case else CASES:
        case = HookCase(mode, agentd)
        if mode == "interrupt":
            interrupt(cli, case)
        else:
            result = case.run(cli)
            print(json.dumps(result, sort_keys=True), flush=True)
            case.check(result)


if __name__ == "__main__":
    if sys.argv[1:2] == ["_hook"]:
        instrument(*sys.argv[2:])
    else:
        main()
