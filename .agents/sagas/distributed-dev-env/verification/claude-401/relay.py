"""A fixture-only CONNECT relay. It has exactly one literal upstream."""

import contextlib
import select
import socket
import socketserver
import ssl
import subprocess
import threading


def fixture_tls(root):
    cert, key = root / "fixture.crt", root / "fixture.key"
    subprocess.run(["openssl", "req", "-x509", "-newkey", "rsa:2048", "-nodes", "-days", "1",
                    "-keyout", str(key), "-out", str(cert), "-subj", "/CN=127.0.0.1",
                    "-addext", "subjectAltName=IP:127.0.0.1"],
                   env={"PATH": "/usr/bin:/bin", "LANG": "C.UTF-8"},
                   stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL,
                   stderr=subprocess.DEVNULL, check=True, timeout=10)
    tls = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    tls.load_cert_chain(cert, key)
    return cert, tls


class Relay(socketserver.ThreadingTCPServer):
    daemon_threads = True

    def __init__(self, upstream, elapsed):
        super().__init__(("127.0.0.1", 0), Tunnel)
        self.upstream = upstream
        self.elapsed = elapsed
        self.authority = f"127.0.0.1:{upstream[1]}".encode()
        self.open_tunnels = set()
        self.down = False
        self.rows = []
        self.lock = threading.Lock()

    def record(self, event, count=1):
        self.rows.append({"at": self.elapsed(), "event": event, "count": count})

    def cut(self):
        with self.lock:
            self.down = True
            self.record("closed-at-cut", len(self.open_tunnels))
            for stream in self.open_tunnels:
                with contextlib.suppress(OSError):
                    stream.shutdown(socket.SHUT_RDWR)

    def restore(self):
        with self.lock:
            self.down = False

    def __enter__(self):
        self.thread = threading.Thread(target=self.serve_forever,
                                       kwargs={"poll_interval": 0.025})
        self.thread.start()
        return self

    def __exit__(self, *_):
        self.cut()
        self.shutdown()
        self.thread.join()
        self.server_close()


class Tunnel(socketserver.StreamRequestHandler):
    def handle(self):
        self.connection.settimeout(3)
        try:
            self.connect()
        except OSError:
            # A client may close during header read or during cutover.
            return

    def connect(self):
        request = self.rfile.readline(1024).split()
        for _ in range(64):
            line = self.rfile.readline(8192)
            if line == b"\r\n":
                break
            if not line.endswith(b"\r\n"):
                return
        else:
            return
        if request[:2] != [b"CONNECT", self.server.authority]:
            self.connection.sendall(b"HTTP/1.1 404 Not Found\r\nContent-Length: 0\r\n"
                                    b"Connection: close\r\n\r\n")
            return
        with self.server.lock:
            if self.server.down:
                self.server.record("refused")
                self.connection.sendall(b"HTTP/1.1 503 Service Unavailable\r\n"
                                        b"Content-Length: 0\r\nConnection: close\r\n\r\n")
                return
            self.server.open_tunnels.add(self.connection)
            self.server.record("accepted")
        try:
            with socket.create_connection(self.server.upstream, timeout=3) as upstream:
                self.connection.sendall(b"HTTP/1.1 200 Connection Established\r\n\r\n")
                self.forward(upstream)
        finally:
            with self.server.lock:
                self.server.open_tunnels.discard(self.connection)

    def forward(self, upstream):
        streams = {self.connection: upstream, upstream: self.connection}
        while readable := select.select(list(streams), [], [], 15)[0]:
            for source in readable:
                data = source.recv(65536)
                if not data:
                    return
                streams[source].sendall(data)
