"""Measure asyncRewake in a private tmux pane on the fake Messages API."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import json
import os
from pathlib import Path
import re
import shlex
import shutil
import signal
import subprocess
import sys
import time

from loopback import Fence
from observe import objects
from provider import DONE, MODEL, block_text, tool
from run import content
from runner import environment, fixture, preflight, scratch, seed, write_token

EVENTS = ("StopFailure", "SessionStart", "SubagentStart")
STATES = ("idle", "question", "permission", "timeout")
STDERR = "fixture:rewake-from-stderr"
STDOUT = "fixture:rewake-from-stdout"
QUESTION = "Fixture: pick alpha or beta"
PERMISSION = "fixture-permission-command"
SCRIPT = Path(__file__).resolve()
REMINDER = re.compile(
    r'^Stop hook blocking error from command "(?:StopFailure:authentication_failed|'
    r'SessionStart:startup|SubagentStart:general-purpose)": fixture:rewake-from-(?:stderr|stdout)$',
    re.MULTILINE,
)


def append(path, row):
    with path.open("a") as stream:
        stream.write(json.dumps(row) + "\n")


def hook(config, log):
    # Read hook metadata and the scratch credential only.
    payload = json.load(sys.stdin)

    def mark(state):
        append(log, {"state": state, "event": payload["hook_event_name"],
                     "at": time.monotonic(), "error": payload.get("error")})

    def terminated(*_):
        mark("terminated")
        raise SystemExit(1)

    signal.signal(signal.SIGTERM, terminated)
    mark("started")
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        credentials = json.loads((config / ".credentials.json").read_text())
        if credentials["claudeAiOauth"]["accessToken"] == "synthetic-token-b":
            mark("exit-2")
            print(STDOUT, flush=True)
            print(STDERR, file=sys.stderr, flush=True)
            raise SystemExit(2)
        time.sleep(0.05)
    mark("guard-expired")
    raise SystemExit(1)


def fenced_pane(spec_path):
    spec = json.loads(spec_path.read_text())
    fence = Fence(spec["port"])
    try:
        process = fence.spawn(spec["argv"], cwd=spec["work"], env=spec["env"])
        if spec.get("pid_file"):
            Path(spec["pid_file"]).write_text(str(process.pid))

        def terminate(*_):
            if process.poll() is None:
                with contextlib.suppress(ProcessLookupError):
                    os.killpg(process.pid, signal.SIGKILL)

        signal.signal(signal.SIGHUP, terminate)
        signal.signal(signal.SIGTERM, terminate)
        return process.wait()
    finally:
        if fence.listener is not None:
            fence.close()


def wait_for(probe, timeout=9):
    deadline = time.monotonic() + timeout
    while time.monotonic() < deadline:
        if value := probe():
            return value
        time.sleep(0.075)
    return None


class Pane:
    def __init__(self, root, spec, env):
        self.env = {**env, "TERM": "xterm-256color"}
        config = root / "tmux.conf"
        config.write_text("set -g remain-on-exit on\n")
        self.tmux = ["tmux", "-S", str(root / "tmux.sock"), "-f", str(config)]
        self.call("new-session", "-d", "-x", "120", "-y", "40", "-s", "fixture",
                  sys.executable, "-B", str(SCRIPT), "pane", str(spec))

    def call(self, *argv):
        result = subprocess.run([*self.tmux, *argv], env=self.env, capture_output=True,
                                text=True, timeout=5)
        if result.returncode:
            raise RuntimeError(f"private tmux command failed: {argv[0]}")
        return result.stdout

    def screen(self, colors=False):
        args = ["-e"] if colors else []
        return self.call("capture-pane", "-p", *args, "-t", "fixture:0.0")

    def keys(self, *keys):
        self.call("send-keys", "-t", "fixture:0.0", *keys)

    def prompt(self, text):
        self.keys("-l", "--", text)
        self.keys("Enter")

    def close(self):
        self.call("kill-server")


def answer(server, request, token):
    messages = request.get("messages", [])
    blocks = [block for message in messages for block in content(message)]
    texts = [block["text"] for block in blocks if block.get("type") == "text"]
    commands = ("fixture:auth-cut", "fixture:spawn", "fixture:worker",
                "fixture:question", "fixture:permission")
    current = next((text for text in reversed(texts) if text in commands), "")
    remembered = [line for text in texts for line in REMINDER.findall(text)]
    expected_tool = {"fixture:spawn": "interactive_agent", "fixture:question": "question",
                     "fixture:permission": "permission"}.get(current)
    results = [block for block in blocks if expected_tool and block.get("type") == "tool_result"
               and block.get("tool_use_id") == f"toolu_fixture_{expected_tool}"]
    system_notification = any("[SYSTEM NOTIFICATION - NOT USER INPUT]" in text
                              and "<summary>Stop hook feedback</summary>" in text for text in texts)
    with server.lock:
        rejecting = current == "fixture:auth-cut" and token == "a" and server.swapped is None
        status = 401 if rejecting else 200
        server.rows.append({"at": server.elapsed(), "prompt": current, "token": token,
                            "status": status, "reminder": remembered,
                            "system_notification": system_notification,
                            "tool_result": bool(results),
                            "tool_result_error": any(block.get("is_error") for block in results)})
    if status == 401:
        return 401, []
    # A fresh modal request can be grouped with an earlier Agent tool result.
    if remembered or results:
        return 200, [block_text(DONE)]
    if current == "fixture:spawn":
        return 200, [tool("Agent", "interactive_agent", description="Fixture subagent",
                          prompt="fixture:worker", subagent_type="general-purpose",
                          run_in_background=False)]
    if current == "fixture:question":
        options = [{"label": label, "description": f"Fixture option {label}"}
                   for label in ("alpha", "beta")]
        return 200, [tool("AskUserQuestion", "question", questions=[
            {"question": QUESTION, "header": "Fixture", "options": options,
             "multiSelect": False}])]
    if current == "fixture:permission":
        command = f"printf '%s\\n' {PERMISSION} > permission-marker"
        return 200, [tool("Bash", "permission", command=command,
                          description="Print a synthetic fixture marker")]
    return 200, [block_text(DONE)]


def get_events(path):
    return list(objects(path))


def at_prompt(screen):
    rows = screen.splitlines()
    borders = [i for i, row in enumerate(rows) if row.startswith("────────────────")]
    return (len(borders) >= 2 and borders[-1] == borders[-2] + 2
            and rows[borders[-2] + 1].startswith("❯")
            and "esc to interrupt" not in screen and "esc to cancel" not in screen)


def modal_open(state, screen):
    if state == "question":
        return QUESTION in screen and "esc to cancel" in screen
    return PERMISSION in screen and "Do you want to proceed?" in screen


def save_capture(path, screen, root):
    # Paths come from the scratch workspace. Keep ANSI color and pane geometry.
    saved = screen.replace(str(root), "/tmp/claude-fixture")
    if "synthetic-token-" in saved or "/home/dev/" in saved:
        raise RuntimeError("interactive capture contains an unexpected path or token")
    path.write_text(saved)


def run(cli, event, state, captures):
    with scratch() as directory, fixture(answer) as (server, dead_port), contextlib.ExitStack() as stack:
        root = Path(directory)
        home, config, work = seed(root)
        env = environment(home, config, server.server_port, dead_port)
        env.update(TERM="xterm-256color", DISABLE_AUTOUPDATER="1")
        seed_file = home / ".claude.json"
        seed_data = json.loads(seed_file.read_text())
        seed_file.unlink()
        seed_data["projects"] = {str(work): {"hasTrustDialogAccepted": True,
                                             "hasCompletedProjectOnboarding": True}}
        (config / ".claude.json").write_text(json.dumps(seed_data))
        log = root / "hook.jsonl"
        debug = root / "cli.debug"
        command = shlex.join([sys.executable, "-B", str(SCRIPT), "hook", str(config), str(log)])
        hook_timeout = 2 if state == "timeout" else 20
        selector = {"StopFailure": "authentication_failed", "SessionStart": "startup",
                    "SubagentStart": "general-purpose"}[event]
        (config / "settings.json").write_text(json.dumps({
            "permissions": {"ask": ["Bash"]},
            "hooks": {event: [{"matcher": selector, "hooks": [
                {"type": "command", "command": command, "asyncRewake": True,
                 "timeout": hook_timeout}]}]},
        }))
        argv = [cli, "--model", MODEL, "--permission-mode", "default",
                "--allowedTools", "Agent", "AskUserQuestion", "--setting-sources", "user",
                "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}',
                "--debug-file", str(debug)]
        spec = root / "pane.json"
        spec.write_text(json.dumps({"port": server.server_port, "env": env,
                                    "work": str(work), "argv": argv}))
        pane = Pane(root, spec, environment(home, config, server.server_port, dead_port))
        stack.callback(pane.close)
        result = {"event": event, "state": state}
        if not wait_for(lambda: at_prompt(pane.screen())):
            raise RuntimeError("the private CLI did not reach its initial composer")
        if event != "SessionStart":
            pane.prompt("fixture:auth-cut" if event == "StopFailure" else "fixture:spawn")
        if not wait_for(lambda: get_events(log)):
            raise RuntimeError(f"{event} did not start the fixture hook")
        if state in ("permission", "question"):
            if not wait_for(lambda: at_prompt(pane.screen())):
                raise RuntimeError("the trigger turn did not return to the composer")
            pane.prompt("fixture:" + state)
            if not wait_for(lambda: modal_open(state, pane.screen())):
                raise RuntimeError(f"the synthetic {state} dialog did not open")
            if captures and event == "SessionStart":
                save_capture(captures / f"{state}-open.2.1.354.ansi", pane.screen(colors=True), root)
        elif not wait_for(lambda: at_prompt(pane.screen())):
            raise RuntimeError("the trigger turn did not return to the composer")
        if state == "timeout":
            # Wait past the configured deadline before replacing the file.
            time.sleep(hook_timeout + 1)
        with server.lock:
            write_token(config, "b")
            at_swap = server.swapped = server.elapsed()

        def wake_rows():
            with server.lock:
                return [row for row in server.rows if row["at"] >= at_swap and row["reminder"]]

        if state != "timeout":
            exited = wait_for(lambda: any(row["state"] == "exit-2" for row in get_events(log)))
            if not exited:
                raise RuntimeError("the hook did not observe the replacement")
        if state in ("permission", "question"):
            result["dialog_open_at_hook_exit"] = modal_open(state, pane.screen())
        result["while_waiting"] = wait_for(wake_rows, timeout=2) or []
        screen = pane.screen()
        result["screen_markers"] = [marker for marker in (STDERR, STDOUT) if marker in screen]
        if state in ("permission", "question"):
            result["dialog_still_open"] = modal_open(state, screen)
            if result["dialog_still_open"]:
                # Dismiss the synthetic dialog. The fixture grants no permission.
                result["dismissal"] = server.elapsed()
                pane.keys("Escape")
            if not result["while_waiting"]:
                result["after_dismissal"] = wait_for(wake_rows, timeout=3) or []
        debug_lines = debug.read_text().splitlines() if debug.exists() else []
        result["debug_hook_timeout"] = any(
            "hook" in line.lower() and ("timed out" in line.lower() or "timeout exceeded" in line.lower())
            for line in debug_lines
        )
        result.update(swap=at_swap, requests=server.rows,
                      hook_events=[{**row, "at": round(row["at"] - server.start, 3)}
                                   for row in get_events(log)])
        if state == "permission":
            result["permission_tool_ran"] = (work / "permission-marker").exists()
        return result


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--event", choices=EVENTS)
    parser.add_argument("--state", choices=STATES)
    parser.add_argument("--captures", type=Path)
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    if args.captures:
        args.captures.mkdir(parents=True, exist_ok=True)
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    cases = [(event, state) for event in ((args.event,) if args.event else EVENTS)
             for state in ((args.state,) if args.state else STATES)]
    def case_result(case):
        try:
            return run(cli, *case, args.captures)
        except RuntimeError as error:
            return {"event": case[0], "state": case[1], "case_error": str(error)}

    failed = False
    with ThreadPoolExecutor(max_workers=2) as pool:
        for result in pool.map(case_result, cases):
            print(json.dumps(result, sort_keys=True), flush=True)
            failed |= "case_error" in result
    if failed:
        raise SystemExit(1)


if __name__ == "__main__":
    if sys.argv[1:2] == ["pane"]:
        raise SystemExit(fenced_pane(Path(sys.argv[2])))
    elif sys.argv[1:2] == ["hook"]:
        hook(Path(sys.argv[2]), Path(sys.argv[3]))
    else:
        main()
