"""Long transport gaps in the pinned CLI, with no HTTP authentication error."""

import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import json
from pathlib import Path
import re
import shlex
import shutil
import socket
import subprocess
import sys
import threading
import time

from loopback import Fence
from observe import CredentialWatch
from provider import DONE, MAIN, Provider, tool
from relay import Relay, fixture_tls
from run import Scenario
from runner import PROBE, capture, cli_args, environment, preflight, scratch

GAPS = (30, 100, 140)
TARGETS = ("main", "foreground", "background")
FAULTS = ("reset", "refused", "proxy")


class SwitchableProvider(Provider):
    # Keep a bound, non-listening socket on the fence port during the outage.
    allow_reuse_port = True

    def __init__(self, script, tls=None):
        super().__init__(script, keep_streams=tls is not None)
        if tls is not None:
            self.socket = tls.wrap_socket(self.socket, server_side=True)
        self.standby = socket.socket()
        try:
            self.standby.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEPORT, 1)
            self.standby.bind(self.server_address)
            self.start_serving()
        except BaseException:
            self.standby.close()
            self.server_close()
            raise

    def start_serving(self):
        self.thread = threading.Thread(target=self.serve_forever,
                                       kwargs={"poll_interval": 0.025})
        self.thread.start()

    def refuse(self):
        self.shutdown()
        self.thread.join()
        self.socket.close()
        with socket.socket() as probe:
            probe.settimeout(1)
            try:
                probe.connect(self.server_address)
            except ConnectionRefusedError:
                return
        raise RuntimeError("the fenced port did not refuse connections")

    def restore(self):
        self.socket = self.standby
        self.server_activate()
        self.start_serving()

    def __exit__(self, *_):
        if self.thread.is_alive():
            self.shutdown()
            self.thread.join()
        self.standby.close()
        self.server_close()


class Transport(Scenario):
    def __init__(self, target, fault, gap):
        super().__init__(f"{target}-{fault}-{gap}", target="main" if target == "main" else "subagent",
                         count=3 if target == "background" else 1,
                         background=target == "background", fault=fault)
        self.role = target
        self.outage = gap
        self.participants = ("main",) if target == "main" else self.workers
        self.stopping = threading.Event()

    def _bash(self, worker):
        marker = f"fixture:marker-{worker}"
        # Hold the tool result until the fault is active. For a refusal,
        # attempt 1 fails at connect time.
        ready = shlex.quote(str(self.work / f"calls-{worker}"))
        gate = shlex.quote(str(self.work / "release"))
        command = (
            f"printf '%s\\n' {marker} >> {ready}; "
            f"while [ ! -f {gate} ]; do sleep 0.05; done; printf '%s\\n' {marker}"
        )
        return [tool("Bash", "bash_" + worker, command=command,
                     description="Record a synthetic fixture marker")]

    def _maybe_cut(self, *_):
        # The control thread gates the tools before the first failed request.
        pass

    def _status(self, server, token):
        # An accepted request may still carry A after a pure transport gap.
        # Record that fact without introducing a 401 into the experiment.
        if self.fault == "reset" and server.cut is not None and server.swapped is None:
            return "reset"
        return 200

    def control(self, server):
        deadline = time.monotonic() + 12
        while not all((self.work / f"calls-{worker}").exists() for worker in self.participants):
            if time.monotonic() >= deadline:
                raise RuntimeError("a fixture tool did not reach the cut")
            if self.stopping.wait(0.025):
                return
        if self.fault == "refused":
            server.refuse()
        if self.fault == "proxy":
            self.relay.cut()
        with server.lock:
            server.cut = server.elapsed()
        (self.work / "release").touch()
        if not self.stopping.wait(self.outage):
            self._swap(server)
            if self.fault == "refused":
                server.restore()
            if self.fault == "proxy":
                self.relay.restore()

    def network(self, stack, root, home):
        dead = stack.enter_context(socket.socket())
        dead.bind(("127.0.0.1", 0))
        dead_port = dead.getsockname()[1]
        if self.fault != "proxy":
            server = stack.enter_context(SwitchableProvider(self.script))
            env = environment(home, self.config, server.server_port, dead_port)
            return server, env, server.server_port

        cert, tls = fixture_tls(root)
        server = stack.enter_context(SwitchableProvider(self.script, tls=tls))
        self.relay = stack.enter_context(Relay(server.server_address, server.elapsed))
        port = self.relay.server_address[1]
        env = environment(home, self.config, port, dead_port)
        env.update(ANTHROPIC_BASE_URL=f"https://127.0.0.1:{server.server_port}",
                   HTTPS_PROXY=f"http://127.0.0.1:{port}", NO_PROXY="",
                   NODE_EXTRA_CA_CERTS=str(cert))
        probe = Fence(port)
        try:
            code, _, _ = capture(probe, [sys.executable, "-c", PROBE, str(port),
                                         str(server.server_port)], env, self.work)
        finally:
            if probe.listener is not None:
                probe.close()
        if code:
            raise RuntimeError("the CONNECT-only fence probe failed")
        return server, env, port

    def run(self, cli):

        with scratch() as directory, contextlib.ExitStack() as stack:
            root = Path(directory)
            home, self.work = self.setup(root)
            debug = root / "cli.debug"
            self.watch = CredentialWatch(self.config)
            stack.callback(self.watch.close)
            server, env, port = self.network(stack, root, home)
            fence = Fence(port)
            argv = cli_args(cli, MAIN)
            argv[1:1] = ["--debug-file", str(debug)]
            with ThreadPoolExecutor(max_workers=1) as pool:
                control = pool.submit(self.control, server)
                try:
                    code, out, err = capture(fence, argv, env, self.work, timeout=self.outage + 65)
                    result = {"exit": code, "done": DONE in out,
                              "auth_error": "OAuth token revoked" in (out + err)}
                except subprocess.TimeoutExpired:
                    result = {"timeout": True}
                finally:
                    self.stopping.set()
                    try:
                        control.result()
                    finally:
                        if fence.listener is not None:
                            fence.close()
            result.update(case=self.name, cut=server.cut, swap=server.swapped,
                          end=server.elapsed(), rows=server.rows,
                          sidechains=sorted(self.transcript_ids()),
                          bash_runs={worker: len(path.read_text().splitlines())
                                     for worker in self.participants
                                     if (path := self.work / f"calls-{worker}").exists()},
                          retries=selected_debug(debug))
            if self.fault == "proxy":
                result["tunnels"] = self.relay.rows[:]
            return result


def selected_debug(path):
    rows = []
    if path.exists():
        for line in path.read_text().splitlines():
            attempt = re.search(r"\battempt\s+(\d+)\s*(?:/|of)\s*(\d+)", line, re.I)
            if not attempt:
                continue
            errors = [item for item in ("ECONNREFUSED", "ECONNRESET", "Unable to connect",
                                        "Connection error", "socket connection was closed")
                      if item.lower() in line.lower()]
            timestamp = re.match(r"^\d{4}-\d{2}-\d{2}T[\d:.]+Z", line)
            if errors and timestamp:
                rows.append({"time": timestamp[0], "attempt": int(attempt[1]),
                             "limit": int(attempt[2]), "errors": errors})
    return rows


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--claude", default=shutil.which("claude"))
    parser.add_argument("--long", action="store_true", help="run the long-gap grid")
    parser.add_argument("--gap", type=float)
    parser.add_argument("--target", choices=TARGETS)
    parser.add_argument("--fault", choices=FAULTS)
    args = parser.parse_args()
    if not args.claude:
        parser.error("Claude Code 2.1.354 must be installed")
    if args.long == (args.gap is not None) or (args.gap is not None and not 0 <= args.gap <= 180):
        parser.error("choose --long or one --gap between 0 and 180")
    cli = str(Path(args.claude).resolve())
    preflight(cli)
    cases = [Transport(target, fault, gap)
             for gap in (GAPS if args.long else (args.gap,))
             for target in ((args.target,) if args.target else TARGETS)
             for fault in ((args.fault,) if args.fault else FAULTS[:2])]
    with ThreadPoolExecutor(max_workers=2) as pool:
        for result in pool.map(lambda case: case.run(cli), cases):
            print(json.dumps(result, sort_keys=True), flush=True)


if __name__ == "__main__":
    main()
