#!/usr/bin/env python3
"""Launch the pinned CLI with scratch credentials and verify the network fence."""

import contextlib
import json
import os
from pathlib import Path
import signal
import socket
import subprocess
import sys
import tempfile
import threading
import time

from loopback import Fence
from provider import DONE, MAIN, MODEL, Provider, block_text

VERSION = "2.1.354"


def write_token(config, label):
    pending = config / ".credentials.new"
    pending.touch(mode=0o600, exist_ok=False)
    pending.write_text(json.dumps({"claudeAiOauth": {
        "accessToken": f"synthetic-token-{label}",
        "expiresAt": int(time.time() * 1000) + 3_600_000,
        "scopes": ["user:profile", "user:inference"],
        "subscriptionType": "max",
    }}))
    pending.replace(config / ".credentials.json")


def scratch():
    return tempfile.TemporaryDirectory(prefix="claude-401-", dir="/tmp")


def seed(root):
    home = root / "home"
    config = home / ".claude"
    work = root / "work"
    config.mkdir(parents=True)
    work.mkdir()
    (home / ".claude.json").write_text(json.dumps({
        "hasCompletedOnboarding": True,
        "oauthAccount": {
            "accountUuid": "00000000-0000-4000-8000-000000000001",
            "organizationUuid": "00000000-0000-4000-8000-000000000002",
        },
    }))
    write_token(config, "a")
    return home, config, work


def environment(home, config, port, dead_port):
    dead_proxy = f"http://127.0.0.1:{dead_port}"
    return {
        "PATH": "/usr/local/bin:/usr/bin:/bin",
        "LANG": "C.UTF-8",
        "HOME": str(home),
        "CLAUDE_CONFIG_DIR": str(config),
        "ANTHROPIC_BASE_URL": f"http://127.0.0.1:{port}",
        "HTTPS_PROXY": dead_proxy,
        "HTTP_PROXY": dead_proxy,
        "ALL_PROXY": dead_proxy,
        "NO_PROXY": "127.0.0.1",
        "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
    }


def start(fence, argv, env, work, stdin):
    # The fence and env both survive exec and every CLI subprocess.
    command = ["/usr/bin/env", "-i", *(f"{key}={value}" for key, value in env.items()), *argv]
    return fence.spawn(command, cwd=work, env={}, stdin=stdin,
                       stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True)


def capture(fence, argv, env, work, timeout=15):
    process = start(fence, argv, env, work, subprocess.DEVNULL)
    try:
        stdout, stderr = process.communicate(timeout=timeout)
    except subprocess.TimeoutExpired:
        os.killpg(process.pid, signal.SIGKILL)
        process.communicate()
        raise
    return process.returncode, stdout, stderr


@contextlib.contextmanager
def fixture(script):
    with Provider(script) as server, socket.socket() as dead_proxy:
        dead_proxy.bind(("127.0.0.1", 0))  # Reserve without listening.
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.05})
        thread.start()
        try:
            yield server, dead_proxy.getsockname()[1]
        finally:
            server.shutdown()
            thread.join()


# The nonloopback control uses TEST-NET. EPERM is required before starting Claude.
PROBE = """
import errno
import socket
import sys

port, dead_port = map(int, sys.argv[1:])
for address in (("192.0.2.1", dead_port), ("127.0.0.1", dead_port)):
    try:
        socket.create_connection(address, timeout=0.3).close()
    except OSError as error:
        assert error.errno in (errno.EACCES, errno.EPERM), (address, error.errno)
    else:
        raise AssertionError("network fence allowed a forbidden connect")
for family, kind in ((socket.AF_INET, socket.SOCK_DGRAM),
                     (socket.AF_UNIX, socket.SOCK_STREAM)):
    try:
        socket.socket(family, kind).close()
    except OSError as error:
        assert error.errno == errno.EPERM, error.errno
    else:
        raise AssertionError("network fence allowed a forbidden socket")
try:
    socket.socketpair(socket.AF_UNIX, socket.SOCK_DGRAM)
except OSError as error:
    assert error.errno == errno.EPERM, error.errno
else:
    raise AssertionError("network fence allowed a reconnectable Unix socketpair")
with socket.create_connection(("127.0.0.1", port), timeout=0.3) as client:
    assert client.getsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, 16) == b"lo\\x00"
    try:
        client.setsockopt(socket.SOL_SOCKET, socket.SO_BINDTODEVICE, b"")
    except OSError as error:
        assert error.errno == errno.EPERM, error.errno
    else:
        raise AssertionError("network fence allowed a device change")
    client.sendall(b"GET /probe HTTP/1.1\\r\\nHost: 127.0.0.1\\r\\n\\r\\n")
    with client.makefile("rb") as response:
        assert response.read().startswith(b"HTTP/1.1 404 ")
print("loopback TCP allowed; wrong port, unbind, UDP and Unix datagrams denied")
"""


def cli_args(cli, prompt):
    return [cli, "-p", "--output-format", "stream-json", "--verbose", "--model", MODEL,
            "--setting-sources", "user", "--strict-mcp-config", "--mcp-config",
            '{"mcpServers":{}}', "--permission-mode", "dontAsk", "--allowedTools", "Agent", "Bash", "SendMessage",
            "--", prompt]


def proof_script(server, request, token):
    with server.lock:
        expected = "a" if server.swapped is None else "b"
        accepted = token == expected
        server.rows.append({"at": server.elapsed(), "token": token, "thread": "main",
                            "messages": len(request.get("messages", [])),
                            "status": 200 if accepted else 401,
                            "pinned_model": request.get("model") == MODEL})
        if accepted:
            return 200, [block_text(DONE)]
        return 401, []


def preflight(cli):
    with scratch() as directory, fixture(proof_script) as (server, dead_port):
        home, config, work = seed(Path(directory))
        port = server.server_port
        env = environment(home, config, port, dead_port)
        fence = Fence(port)
        try:
            code, stdout, stderr = capture(fence, [sys.executable, "-c", PROBE,
                                                  str(port), str(dead_port)], env, work)
            if code:
                raise RuntimeError(f"loopback proof failed ({code}): {stderr.strip()}")
            print(json.dumps({"fence": stdout.strip()}), flush=True)
        finally:
            if fence.listener is not None:
                fence.close()
        for argv in ([cli, "--version"], cli_args(cli, MAIN)):
            fence = Fence(port)
            try:
                code, stdout, stderr = capture(fence, argv, env, work)
            finally:
                if fence.listener is not None:
                    fence.close()
            if argv[-1] == "--version":
                if code or stdout.split()[:1] != [VERSION]:
                    raise RuntimeError(f"expected Claude Code {VERSION}: {stdout.strip()}")
                print(json.dumps({"version": VERSION}), flush=True)
        print(json.dumps({"file-control": server.rows, "exit": code}), flush=True)
        if not any(row["token"] == "a" and row["status"] == 200 for row in server.rows):
            # Only classify known strings. Never publish raw process output.
            categories = [label for label in ("Not logged in", "Invalid API key",
                                                "authentication_error", "Unable to connect")
                          if label.lower() in (stdout + stderr).lower()]
            raise RuntimeError(f"no accepted file token; CLI categories: {categories}")
        if not any(row["pinned_model"] for row in server.rows):
            raise RuntimeError("the fixture did not receive the pinned model ID")
        if code or DONE not in stdout:
            raise RuntimeError("file token reached the fixture; the streamed control failed")
