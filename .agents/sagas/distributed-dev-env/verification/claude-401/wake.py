#!/usr/bin/env python3
"""Verify launch-scoped asyncRewake on the pinned CLI with a loopback provider."""

import argparse
import contextlib
import json
from pathlib import Path
import shlex
import shutil
import sys
import time
import uuid

from interactive import MODEL, Pane, answer, at_prompt, get_events, wait_for
from run import content
from runner import environment, fixture, preflight, scratch, seed, write_token

NOTICE = "fixture:rewake-from-stderr"
SCRIPT = Path(__file__).resolve()


def hook(ready, events, label):
    payload = json.load(sys.stdin)
    with events.open("a") as stream:
        stream.write(json.dumps({"label": label, "event": payload.get("hook_event_name"),
                                 "session": payload.get("session_id"),
                                 "source": payload.get("source"),
                                 "error": payload.get("error")}) + "\n")
    if label == "user":
        return 0
    deadline = time.monotonic() + 30
    while time.monotonic() < deadline:
        if ready.exists():
            print(NOTICE, file=sys.stderr, flush=True)
            return 2
        time.sleep(0.05)
    return 1


def gate(cli):
    requests = []

    def observe(server, request, token):
        text = [block.get("text", "") for message in request.get("messages", [])
                for block in content(message) if block.get("type") == "text"]
        status, blocks = answer(server, request, token)
        if request.get("tools"):
            requests.append((token, status, any(NOTICE in item for item in text)))
        return status, blocks

    with scratch() as directory, fixture(observe) as (server, dead_port):
        root = Path(directory)
        home, config, work = seed(root)
        env = environment(home, config, server.server_port, dead_port)
        env.update(TERM="xterm-256color", DISABLE_AUTOUPDATER="1")
        onboarding = home / ".claude.json"
        settings = json.loads(onboarding.read_text())
        settings["projects"] = {str(work): {"hasTrustDialogAccepted": True,
                                            "hasCompletedProjectOnboarding": True}}
        for location in (onboarding, config / ".claude.json"):
            location.write_text(json.dumps(settings))

        events, ready = root / "hooks.jsonl", root / "login-ready"

        def command(label):
            return {"type": "command", "command": shlex.join([
                sys.executable, "-B", str(SCRIPT), "hook", str(ready), str(events), label,
            ])}

        user_settings = config / "settings.json"
        original = json.dumps({"hooks": {"StopFailure": [
            {"matcher": "authentication_failed", "hooks": [command("user")]},
        ]}})
        user_settings.write_text(original)
        launch_settings = root / "launch-settings.json"
        wake = {**command("launch"), "asyncRewake": True, "timeout": 30}
        launch_settings.write_text(json.dumps({"hooks": {
            "StopFailure": [{"matcher": "authentication_failed", "hooks": [wake]}],
            "SessionStart": [{"matcher": "resume", "hooks": [wake]}],
        }}))
        argv = [cli, "--model", MODEL, "--permission-mode", "default",
                "--settings", str(launch_settings), "--strict-mcp-config",
                "--mcp-config", '{"mcpServers":{}}']

        @contextlib.contextmanager
        def start(extra):
            spec = root / "pane.json"
            spec.write_text(json.dumps({"port": server.server_port, "env": env,
                                        "work": str(work), "argv": [*argv, *extra]}))
            pane = Pane(root, spec, env)
            try:
                yield pane
            finally:
                pane.close()

        def seen(label, event, session):
            return any(row["label"] == label and row["event"] == event and row["session"] == session
                       for row in get_events(events))

        session = str(uuid.uuid4())
        with start(["--session-id", session, "fixture:auth-cut"]) as first:
            assert wait_for(lambda: seen("launch", "StopFailure", session), 15), "no launch StopFailure callback"
            assert wait_for(lambda: seen("user", "StopFailure", session)), "no user StopFailure callback"
            assert ("a", 401, False) in requests, "no rejected main request"
            assert wait_for(lambda: at_prompt(first.screen())), "failure did not return to the composer"
            assert len(list((config / "projects").glob(f"*/{session}.jsonl"))) == 1, "missing failed transcript"

        with start(["--resume", session]):
            assert wait_for(lambda: seen("launch", "SessionStart", session), 15), "no same-ID resume callback"
            assert any(row["source"] == "resume" for row in get_events(events)), "CLI did not report a resume"
            assert all(not wake for _, _, wake in requests), "wake preceded the new login"
            write_token(config, "b")
            ready.touch()
            assert wait_for(lambda: ("b", 200, True) in requests), "no accepted wake after the new login"
            time.sleep(1)
            assert [row for row in requests if row[2]] == [("b", 200, True)], "expected exactly one wake"
            assert user_settings.read_text() == original, "user settings changed"
        print("main 401, real same-ID restart, one accepted wake on the new login, user hook and settings preserved")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    args = parser.parse_args()
    if not args.claude:
        parser.error("the pinned Claude Code CLI must be installed")
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    gate(cli)


if __name__ == "__main__":
    if sys.argv[1:2] == ["hook"]:
        raise SystemExit(hook(Path(sys.argv[2]), Path(sys.argv[3]), sys.argv[4]))
    main()
