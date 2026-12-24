"""Loopback Messages API fixture. Keep only allowlisted synthetic evidence."""

import json
import socket
import struct
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from urllib.parse import urlsplit

TOKENS = {"Bearer synthetic-token-a": "a", "Bearer synthetic-token-b": "b"}
DONE = "fixture:done"
MAIN = "fixture:main"
MODEL = "claude-sonnet-5-6"


def block_text(text):
    return {"type": "text", "text": text}


def tool(name, ident, **arguments):
    return {"type": "tool_use", "id": "toolu_fixture_" + ident, "name": name,
            "input": arguments}


class Provider(ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self, script, *, keep_streams=False):
        super().__init__(("127.0.0.1", 0), Handler)
        self.script = script
        self.keep_streams = keep_streams
        self.start = time.monotonic()
        self.cut = None
        self.swapped = None
        self.rows = []
        self.lock = threading.Lock()

    def shutdown_request(self, connection):
        # A reset response uses SO_LINGER=0. Close without sending FIN first.
        self.close_request(connection)

    def elapsed(self):
        return round(time.monotonic() - self.start, 3)


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"

    def log_message(self, *_):
        pass

    def do_GET(self):
        self.reply(404, {"type": "error", "error": {"type": "not_found_error",
                                                   "message": "fixture route absent"}})

    def do_POST(self):
        try:
            if urlsplit(self.path).path != "/v1/messages":
                self.do_GET()
                return
            size = int(self.headers.get("Content-Length", 0))
            if not 0 < size <= 4 * 1024 * 1024:
                self.reply(400, {})
                return
            request = json.loads(self.rfile.read(size))
            token = TOKENS.get(self.headers.get("Authorization"), "missing-or-other")
            status, blocks = self.server.script(self.server, request, token)
            if status == "reset":
                self.connection.setsockopt(socket.SOL_SOCKET, socket.SO_LINGER,
                                           struct.pack("ii", 1, 0))
                self.close_connection = True
            elif status == 401:
                self.reply(401, {
                    "type": "error",
                    "error": {"type": "authentication_error", "message": "OAuth token revoked"},
                    "request_id": "req_fixture_auth",
                })
            elif status == 200:
                self.stream(blocks)
            else:
                self.reply(status, {})
        except (BrokenPipeError, ConnectionResetError):
            self.close_connection = True

    def reply(self, status, body):
        payload = json.dumps(body).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(payload)))
        self.send_header("request-id", "req_fixture_auth")
        self.send_header("Connection", "close")
        self.close_connection = True
        self.end_headers()
        self.wfile.write(payload)

    def stream(self, blocks):
        usage = {"input_tokens": 10, "output_tokens": 1}
        message = {"id": "msg_fixture", "type": "message", "role": "assistant",
                   "model": MODEL, "content": [], "stop_reason": None,
                   "stop_sequence": None, "usage": usage}
        events = [{"type": "message_start", "message": message}]
        for index, block in enumerate(blocks):
            if block["type"] == "tool_use":
                first = {**block, "input": {}}
                delta = {"type": "input_json_delta", "partial_json": json.dumps(block["input"])}
            else:
                first = block_text("")
                delta = {"type": "text_delta", "text": block["text"]}
            events.extend([
                {"type": "content_block_start", "index": index, "content_block": first},
                {"type": "content_block_delta", "index": index, "delta": delta},
                {"type": "content_block_stop", "index": index},
            ])
        reason = "tool_use" if any(block["type"] == "tool_use" for block in blocks) else "end_turn"
        events.extend([
            {"type": "message_delta", "delta": {"stop_reason": reason, "stop_sequence": None},
             "usage": usage},
            {"type": "message_stop"},
        ])
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        frames = [f"event: {item['type']}\ndata: {json.dumps(item)}\n\n".encode()
                  for item in events]
        if self.server.keep_streams:
            self.send_header("Content-Length", str(sum(map(len, frames))))
        else:
            self.send_header("Connection", "close")
            self.close_connection = True
        self.end_headers()
        for frame in frames:
            self.wfile.write(frame)
        self.wfile.flush()
