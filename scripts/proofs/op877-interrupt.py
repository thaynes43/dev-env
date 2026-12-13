#!/usr/bin/env python3
"""One bounded, identity-checked interruption for the later OP877 proof."""

import argparse
import json
import os
import re
import signal
import stat
import sys
import time
import uuid
from pathlib import Path

AGENTD = "/usr/local/bin/agentd"
TINI = "/usr/local/bin/tini"
PYTHON = "/usr/bin/python3"
WRITER_ARGV = (PYTHON, "-I", "-", "--writer")
SECOND = 1_000_000_000
INTERRUPT_SECONDS = 20
GRACE_SECONDS = 30
WRITER_SECONDS = 120
PROC_LIMIT = 4096


class Refused(Exception):
    """A bounded refusal safe to print."""


def require(condition, reason):
    if not condition:
        raise Refused(reason)


def unique_object(pairs):
    result = {}
    for key, value in pairs:
        require(key not in result, "duplicate JSON member")
        result[key] = value
    return result


def reject_constant(_token):
    raise Refused("non-JSON numeric constant")


def decode(raw):
    return json.loads(raw, object_pairs_hook=unique_object, parse_constant=reject_constant)


def canonical_uuid(value):
    return isinstance(value, str) and bool(re.fullmatch(
        r"[0-9a-f]{8}(?:-[0-9a-f]{4}){3}-[0-9a-f]{12}", value
    )) and uuid.UUID(value).int != 0


def read(path, limit, private=False):
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    with os.fdopen(fd, "rb") as stream:
        info = os.fstat(fd)
        require(stat.S_ISREG(info.st_mode), "expected a regular file")
        if private:
            require(info.st_uid == os.geteuid() and info.st_mode & 0o077 == 0
                    and info.st_nlink == 1, "expected a private file")
        raw = stream.read(limit + 1)
        require(len(raw) <= limit, "file exceeds proof bound")
        return raw


def private_directory(path):
    info = path.lstat()
    require(path.is_absolute() and path.resolve(strict=True) == path
            and stat.S_ISDIR(info.st_mode) and info.st_uid == os.geteuid()
            and info.st_mode & 0o077 == 0, "expected a private directory")


class Proof:
    def __init__(self, env, proc=Path("/proc"), clock=time.monotonic_ns, pause=time.sleep,
                 pidfd_open=os.pidfd_open, send=signal.pidfd_send_signal, close=os.close):
        self.proc, self.clock, self.pause = proc, clock, pause
        self.pidfd_open, self.send, self.close = pidfd_open, send, close
        self.home = Path(env["HOME"])
        runtime = Path(env["XDG_RUNTIME_DIR"])
        require(self.home == Path("/home/dev") and runtime == Path(f"/dev/shm/run-{os.geteuid()}"),
                "unexpected proof HOME or runtime directory")
        private_directory(runtime)
        self.directory = runtime / "op877-interrupt"
        self.marker = self.directory / "grace.json"
        doc = decode(env["AGENTD_SESSION"])
        self.session = env["AGENTD_CODEX_REMOTE_STOP_SESSION_UID"]
        self.pod = env["DEV_ENV_POD_UID"]
        require(canonical_uuid(self.session) and canonical_uuid(self.pod)
                and env.get("AGENTD_SESSION_FILE", "") == ""
                and doc.get("sessionUID") == self.session and doc.get("codexStopRecovery") is True
                and doc.get("agent") == "codex" and doc.get("mode") == "remote"
                and not doc.get("workspace") and not doc.get("privateHistoryRetained")
                and not env.get("AGENTD_CODEX_COORDINATOR_HOST")
                and not env.get("AGENTD_CODEX_COORDINATOR_SESSION_UID")
                and env.get("DEV_ENV_WORKBENCH") != "1",
                "not an ordinary named recovery fixture")

    def process(self, pid, thread=None):
        path = self.proc / str(pid)
        if thread is not None:
            path = path / "task" / str(thread)
        raw = read(path / "stat", 4096)
        leader, separator, tail = raw.rpartition(b") ")
        fields = tail.split()
        require(separator and len(fields) >= 20 and leader.split(maxsplit=1)[0] == str(thread or pid).encode()
                and fields[19].isdigit(), "invalid process identity")
        return fields[19].decode(), int(fields[1]), fields[0].decode()

    def argv(self, pid):
        raw = read(self.proc / str(pid) / "cmdline", 8192)
        if not raw:
            return ()
        require(raw.endswith(b"\0"), "incomplete process command")
        return tuple(os.fsdecode(part) for part in raw[:-1].split(b"\0"))

    def same_executable(self, pid, binary):
        return os.path.samestat((self.proc / str(pid) / "exe").stat(), os.stat(binary))

    def require_namespace(self):
        require(self.argv(1) in {(TINI, "--", AGENTD), (TINI, "--", AGENTD, "run")}
                and self.same_executable(1, TINI), "dedicated tini namespace required")

    def writer(self):
        deadline = self.clock() + WRITER_SECONDS * SECOND
        self.require_namespace()
        self.directory.mkdir(mode=0o700)
        private_directory(self.directory)
        pid = os.getpid()
        start, _, _ = self.process(pid)
        received = False

        def term(_sig, _frame):
            nonlocal received
            if received:
                return
            received = True
            data = {"pid": pid, "start": start, "sessionUID": self.session,
                    "podUID": self.pod, "termNS": self.clock()}
            temporary = self.directory / "grace.new"
            fd = os.open(temporary, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
            with os.fdopen(fd, "w") as stream:
                json.dump(data, stream)
            temporary.rename(self.marker)
            print("writer-grace", flush=True)

        signal.signal(signal.SIGTERM, term)
        print("writer-ready", flush=True)
        while (remaining := deadline - self.clock()) > 0:
            self.pause(remaining / SECOND)

    def grace_marker(self):
        private_directory(self.directory)
        data = decode(read(self.marker, 1024, private=True))
        require(set(data) == {"pid", "start", "sessionUID", "podUID", "termNS"}
                and type(data["pid"]) is int and data["pid"] > 1
                and type(data["termNS"]) is int
                and data["sessionUID"] == self.session and data["podUID"] == self.pod,
                "writer marker does not match this pod")
        pid = data["pid"]
        start, _, state = self.process(pid)
        require(start == data["start"] and state == "S" and self.argv(pid) == WRITER_ARGV
                and self.same_executable(pid, PYTHON), "proof writer is not the same sleeping process")
        self.grace_age(data, self.clock())
        return data

    @staticmethod
    def grace_age(marker, now):
        age = now - marker["termNS"]
        require(0 <= age < GRACE_SECONDS * SECOND, "writer grace expired or invalid")
        return age

    def supervisor(self):
        self.require_namespace()
        directory = self.home / ".agentd"
        private_directory(directory)
        fence = decode(read(directory / "codex-remote-stop.json", 4096, private=True))
        require(fence == {"version": 1, "sessionUID": self.session, "podUID": self.pod}
                and type(fence["version"]) is int, "HOME stop fence mismatch")
        daemon = decode(read(directory / "boot.json", 1 << 20, private=True))["daemon"]
        pid = daemon["pid"]
        require(type(pid) is int and pid > 1 and pid != os.getpid()
                and daemon["sessionUID"] == self.session and daemon["podUID"] == self.pod,
                "boot supervisor binding mismatch")
        start, parent, state = self.process(pid)
        require(start == daemon["start"] and parent == 1 and state == "T"
                and self.same_executable(pid, AGENTD), "boot supervisor is not frozen")
        count = 0
        with os.scandir(self.proc / str(pid) / "task") as threads:
            for thread in threads:
                count += 1
                require(count <= 1024 and thread.name.isdecimal()
                        and self.process(pid, int(thread.name))[2] in {"T", "Z", "X"},
                        "boot supervisor has an unfrozen thread")
        require(count > 0 and self.process(pid) == (start, parent, state),
                "boot supervisor identity changed")
        return pid, start

    def rescue_candidate(self, expected, exclude):
        result = None
        count = 0
        with os.scandir(self.proc) as entries:
            for entry in entries:
                if not entry.name.isdecimal():
                    continue
                count += 1
                require(count <= PROC_LIMIT, "process inventory exceeds proof bound")
                pid = int(entry.name)
                if pid in exclude:
                    continue
                try:
                    if self.argv(pid) != expected:
                        continue
                except (FileNotFoundError, ProcessLookupError):
                    # No identity ever matched this entry.
                    continue
                start, _, state = self.process(pid)
                require(result is None and state not in {"Z", "X", "T", "t"}
                        and self.same_executable(pid, AGENTD), "ambiguous rescue process identity")
                result = pid, start
        return result

    def interrupt(self, operation, started):
        require(canonical_uuid(operation), "invalid operation UUID")
        deadline = started + INTERRUPT_SECONDS * SECOND
        expected = (AGENTD, "ctl", "rescue", "--stop-agent", "--codex-stop-operation", operation,
                    "--expected-session-uid", self.session, "--expected-pod-uid", self.pod)
        marker = self.grace_marker()
        supervisor = self.supervisor()
        exclude = {1, os.getpid(), marker["pid"], supervisor[0]}
        while True:
            require(self.clock() < deadline, "interrupt deadline exceeded")
            candidate = self.rescue_candidate(expected, exclude)
            if candidate is not None:
                break
            require(self.grace_marker() == marker, "writer grace marker changed")
            remaining = min(deadline - self.clock(), GRACE_SECONDS * SECOND - self.grace_age(marker, self.clock()))
            require(remaining > 0, "interrupt deadline exceeded")
            self.pause(min(0.1, remaining / SECOND))
        pid, _ = candidate
        fd = self.pidfd_open(pid)
        try:
            require(self.supervisor() == supervisor and self.rescue_candidate(expected, exclude) == candidate,
                    "bound rescue or supervisor identity changed")
            require(self.grace_marker() == marker, "writer grace marker changed")
            now = self.clock()
            require(now < deadline, "interrupt deadline exceeded")
            elapsed = self.grace_age(marker, now)
            self.send(fd, signal.SIGKILL)
        finally:
            self.close(fd)
        return {"result": "interrupted", "operationID": operation, "podUID": self.pod,
                "graceElapsedNS": elapsed, "interruptElapsedNS": now - started}


def expired(_sig, _frame):
    raise Refused("proof helper deadline exceeded")


class ProofParser(argparse.ArgumentParser):
    def error(self, _message):
        self.exit(2, "invalid proof helper arguments\n")


def main():
    parser = ProofParser(description=__doc__, allow_abbrev=False)
    mode = parser.add_mutually_exclusive_group(required=True)
    mode.add_argument("--writer", action="store_true")
    mode.add_argument("--interrupt", action="store_true")
    parser.add_argument("--operation", metavar="OPERATION_UUID")
    args = parser.parse_args()
    if args.interrupt != (args.operation is not None):
        parser.error("--operation is required with --interrupt only")
    started = time.monotonic_ns()
    signal.signal(signal.SIGALRM, expired)
    signal.setitimer(signal.ITIMER_REAL, INTERRUPT_SECONDS if args.interrupt else WRITER_SECONDS)
    try:
        proof = Proof(os.environ)
        if args.interrupt:
            print(json.dumps(proof.interrupt(args.operation, started)), flush=True)
        else:
            proof.writer()
    except Refused as err:
        print(str(err), file=sys.stderr)
        return 2
    except (OSError, ValueError, LookupError, TypeError, AttributeError, RecursionError):
        print("proof could not verify local identity or state", file=sys.stderr)
        return 2
    finally:
        signal.setitimer(signal.ITIMER_REAL, 0)
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
