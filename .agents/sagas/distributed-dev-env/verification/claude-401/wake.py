#!/usr/bin/env python3
"""Verify launch-scoped asyncRewake on the pinned CLI with a loopback provider."""

import argparse
import contextlib
from datetime import datetime, timezone
import fcntl
import json
import os
from pathlib import Path
import shlex
import shutil
import sys
import threading
import time
import uuid

from interactive import MODEL, Pane, answer, at_prompt, get_events, modal_open, wait_for
from provider import DONE, block_text
from run import content
from runner import environment, fixture, preflight, scratch, seed, write_token

NOTICE = "fixture:rewake-from-stderr"
AGENTD_NOTICE = "The Claude login was renewed. Check your last step"
DRAFT = "fixture owner draft"
SLOW = "fixture:slow-wake-check"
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


def stamp():
    return datetime.now(timezone.utc).isoformat()


def process_identity(pid):
    fields = Path(f"/proc/{pid}/stat").read_text().rsplit(")", 1)[1].split()
    return {"pid": pid, "start": "" if fields[0] == "Z" else fields[19]}


def replace_private_json(path, value):
    temporary = path.with_suffix(".tmp")
    with temporary.open("w") as stream:
        os.fchmod(stream.fileno(), 0o600)
        json.dump(value, stream)
    temporary.replace(path)


def publish_applied_write(root, generation):
    # The fixture replaces the projection receipt and wake verdict with synthetic state.
    lock = root / "claude-wake.lock"
    lock.touch(mode=0o600, exist_ok=True)
    with lock.open("r+") as state:
        fcntl.flock(state, fcntl.LOCK_EX)
        applied = stamp()
        replace_private_json(root / "claude-access-generation.json", {
            "generation": generation, "fingerprint": "fixture",
        })
        replace_private_json(root / "claude-wake-login.json", {
            "version": 1, "generation": generation, "writtenAt": applied,
            "confirmedAt": applied, "ready": True, "rejected": False,
        })


def run_case(cli, case, agentd=None):
    requests, wake_metadata = [], []
    running, release = threading.Event(), threading.Event()
    notice = AGENTD_NOTICE if agentd else NOTICE

    def observe(server, request, token):
        text = [block.get("text", "") for message in request.get("messages", [])
                for block in content(message) if block.get("type") == "text"]
        wake = any(notice in item for item in text)
        main = bool(request.get("tools"))
        if main and not wake and SLOW in text and not release.is_set():
            running.set()
            release.wait(8)
            status, blocks = 200, [block_text(DONE)]
        else:
            status, blocks = answer(server, request, token)
        if main:
            requests.append((token, status, wake))
            if wake:
                wake_metadata.append(any("[SYSTEM NOTIFICATION - NOT USER INPUT]" in item for item in text))
            assert DRAFT not in text, "the unsent draft reached the provider"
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
        session = str(uuid.uuid4())
        claims = root / f"claude-wake-claims-{session}.json"
        runtime_launch = root / "claude-wake-launch.json"

        def command(label):
            return shlex.join([sys.executable, "-B", str(SCRIPT), "hook",
                               str(ready), str(events), label])

        user_settings = config / "settings.json"
        original = json.dumps({
            "disableAllHooks": case == "disabled",
            "permissions": {"ask": ["Bash"]},
            "hooks": {"StopFailure": [{"matcher": "authentication_failed",
                                       "hooks": [{"type": "command", "command": command("user")}]}]},
        })
        user_settings.write_text(original)
        if agentd:
            publish_applied_write(root, 1)
            replace_private_json(claims, {"version": 1, "conversation": session, "failures": {}})

        @contextlib.contextmanager
        def start(extra, *, resumed=False, unrelated=False):
            pane_root = root / ("unrelated" if unrelated else ("resume" if resumed else "first"))
            pane_root.mkdir()
            launch_id = str(uuid.uuid4())
            argv = [cli, "--model", MODEL, "--permission-mode", "default",
                    "--strict-mcp-config", "--mcp-config", '{"mcpServers":{}}']
            pid_path = pane_root / "cli.pid"
            launch = None
            if not unrelated:
                launch_settings = pane_root / "launch-settings.json"
                wake_command = command("launch")
                if agentd:
                    invoke = shlex.join([agentd, "claude-wake-hook", "--state-dir",
                                         str(root), "--launch", launch_id]) + ' --parent "$$"'
                    wake_command = (f'status=0; {invoke} || status=$?; case "$status" in '
                                    '42) exit 2 ;; *) exit 1 ;; esac')
                    launch = {"version": 1, "id": launch_id, "conversation": session,
                              "configDir": str(config), "dir": str(work), "startedAt": stamp(),
                              "runner": process_identity(os.getpid()), "cli": {"pid": 0, "start": ""},
                              "resume": resumed, "fileLogin": True}
                    replace_private_json(runtime_launch, launch)
                # Allow one transcript retry before testing the CLI timeout.
                timeout = 8 if case == "cli-ended" else (86700 if agentd else 30)
                wake = {"type": "command", "command": wake_command, "asyncRewake": True,
                        "timeout": timeout}
                launch_settings.write_text(json.dumps({"hooks": {
                    "StopFailure": [{"matcher": "authentication_failed", "hooks": [wake]}],
                    "SessionStart": [{"matcher": "resume", "hooks": [wake]}],
                }}))
                argv.extend(["--settings", str(launch_settings)])
            spec = pane_root / "pane.json"
            spec.write_text(json.dumps({"port": server.server_port, "env": env, "work": str(work),
                                        "argv": [*argv, *extra], "pid_file": str(pid_path)}))
            pane = Pane(pane_root, spec, env)
            try:
                if launch:
                    assert wait_for(pid_path.exists), "fixture CLI did not start"
                    launch["cli"] = process_identity(int(pid_path.read_text()))
                    with (root / "claude-wake.lock").open("r+") as state:
                        fcntl.flock(state, fcntl.LOCK_EX)
                        replace_private_json(runtime_launch, launch)
                yield pane, launch_id
            finally:
                pane.close()

        def seen(label, event, conversation):
            return any(row["label"] == label and row["event"] == event and row["session"] == conversation
                       for row in get_events(events))

        def watching(launch_id, event):
            if not agentd:
                return seen("launch", event, session)
            if not claims.exists():
                return False
            return any(row.get("watching") == launch_id
                       for row in json.loads(claims.read_text())["failures"].values())

        def rejected(pane, launch_id):
            assert wait_for(lambda: ("a", 401, False) in requests and at_prompt(pane.screen()), 15), "no main 401"
            if case != "disabled":
                assert wait_for(lambda: seen("user", "StopFailure", session)), "no user StopFailure callback"
                assert wait_for(lambda: watching(launch_id, "StopFailure")), "no launch StopFailure callback"
            assert len(list((config / "projects").glob(f"*/{session}.jsonl"))) == 1, "missing failed transcript"

        def renew():
            assert not any(row[2] for row in requests), "wake preceded the new login"
            write_token(config, "b")
            if agentd:
                publish_applied_write(root, 2)
            else:
                ready.touch()

        def expect_one_wake():
            assert wait_for(lambda: ("b", 200, True) in requests), "no accepted wake after the new login"
            time.sleep(0.8)
            assert [row for row in requests if row[2]] == [("b", 200, True)], "expected exactly one wake"
            assert wake_metadata == [True], "the CLI did not mark the wake as a system notification"

        first_args = ["--session-id", session, "fixture:auth-cut"]
        if case == "resume":
            with start(first_args) as (pane, launch_id):
                rejected(pane, launch_id)
            with start(["--resume", session], resumed=True) as (_, launch_id):
                assert wait_for(lambda: watching(launch_id, "SessionStart"), 15), "no same-ID resume callback"
                renew()
                expect_one_wake()
        else:
            with start(first_args) as (pane, launch_id), contextlib.ExitStack() as stack:
                rejected(pane, launch_id)
                if case == "second-cli":
                    other_id = str(uuid.uuid4())
                    other, _ = stack.enter_context(start(["--session-id", other_id, "fixture:auth-cut"], unrelated=True))
                    assert wait_for(lambda: seen("user", "StopFailure", other_id) and at_prompt(other.screen())), "second CLI did not reach its composer"
                # These operations simulate the owner in the private fixture.
                # The wake itself runs while the fixture sends no pane input.
                if case == "draft":
                    pane.keys("-l", "--", DRAFT)
                    assert wait_for(lambda: DRAFT in pane.screen()), "fixture draft is missing"
                elif case in ("question", "permission"):
                    pane.prompt("fixture:" + case)
                    assert wait_for(lambda: modal_open(case, pane.screen())), "fixture dialog did not open"
                elif case == "busy":
                    pane.prompt(SLOW)
                    assert running.wait(5), "fixture turn did not start"
                if case == "long":
                    started = time.monotonic()
                    deadline = started + 601
                    while (remaining := deadline - time.monotonic()) > 0:
                        time.sleep(min(remaining, 30))
                    print(f"held the wake for {time.monotonic() - started:.1f} seconds", flush=True)
                if case == "cli-ended":
                    watcher = next(row["watcher"] for row in json.loads(claims.read_text())["failures"].values())
                    def cli_ended_hook():
                        try:
                            return process_identity(watcher["pid"]) != watcher
                        except FileNotFoundError:
                            return True
                    assert wait_for(cli_ended_hook, 10), "the CLI did not end its timed-out hook"
                renew()
                if case == "disabled":
                    time.sleep(1.5)
                    assert not events.exists(), "disabled user hook ran"
                    assert not agentd or not json.loads(claims.read_text())["failures"], "disabled agentd hook ran"
                    assert not any(row[2] for row in requests), "disabled hooks woke the CLI"
                elif case == "cli-ended":
                    time.sleep(1.5)
                    assert not any(row[2] for row in requests), "a timed-out hook woke the CLI"
                else:
                    if case in ("question", "permission"):
                        time.sleep(1)
                        assert modal_open(case, pane.screen()), "the wake closed the dialog"
                        assert not any(row[2] for row in requests), "the wake started through an open dialog"
                        pane.keys("Escape")  # The fixture owner dismisses the dialog.
                    elif case == "busy":
                        time.sleep(1)
                        assert not any(row[2] for row in requests), "the wake interrupted the active turn"
                        release.set()
                    expect_one_wake()
                    if case == "draft":
                        assert DRAFT in pane.screen(), "the wake changed the draft"
                    elif case == "permission":
                        assert not (work / "permission-marker").exists(), "the wake authorized a tool"
        assert user_settings.read_text() == original, "user settings changed"
        print(f"{case}: passed ({'agentd command' if agentd else 'CLI hook fixture'})", flush=True)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--agentd", type=Path, help="test this agentd binary against synthetic wake state")
    parser.add_argument("--acceptance", action="store_true", help="also run composer and isolation cases")
    parser.add_argument("--long-wait", action="store_true", help="hold the agentd hook past 600 seconds")
    args = parser.parse_args()
    if not args.claude:
        parser.error("the pinned Claude Code CLI must be installed")
    cli = str(Path(args.claude).resolve())
    agentd = str(args.agentd.resolve(strict=True)) if args.agentd else None
    preflight(cli)
    if args.long_wait:
        if not agentd:
            parser.error("--long-wait needs --agentd")
        run_case(cli, "long", agentd)
        return
    run_case(cli, "resume", agentd)
    if args.acceptance:
        for case in ("idle", "disabled", "second-cli"):
            run_case(cli, case, agentd)
        if agentd:
            run_case(cli, "cli-ended", agentd)
        for case in ("draft", "question", "permission", "busy"):
            run_case(cli, case)


if __name__ == "__main__":
    if sys.argv[1:2] == ["hook"]:
        raise SystemExit(hook(Path(sys.argv[2]), Path(sys.argv[3]), sys.argv[4]))
    main()
