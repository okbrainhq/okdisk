"""Scratch OKDisk Browse and ranged-read HTTP fixture, with no mount dependency.

Start Fixture.serve_forever in a background thread; use Fixture.server_address
for the ephemeral loopback endpoint and Fixture.calls to inspect requests.
"""
import hashlib
import http.server
import json
import re
from urllib.parse import parse_qs, unquote, urlsplit

DIR = "a" * 32
ROOT = "repo & docs"
PREFIX = "/v1/dirs/" + DIR
HELLO = b"hello from OKDisk\n"
DATA = bytes(range(256)) * 512
NAME = "rand # % café.bin"


class Fixture(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), Handler)
        self.calls = []
        self.file_mode = "normal"
        self.browse_mode = "normal"
        self.extra = False


class Handler(http.server.BaseHTTPRequestHandler):
    def log_message(self, *_):
        pass

    def respond(self, status, data, **headers):
        self.send_response(status)
        self.send_header("Content-Length", str(len(data)))
        for name, value in headers.items():
            self.send_header(name.replace("_", "-"), value)
        self.end_headers()
        try:
            self.wfile.write(data)
        except (BrokenPipeError, ConnectionResetError):
            pass  # expected: client aborts a 200 that ignored Range

    def do_GET(self):
        service = self.server
        req = urlsplit(self.path)
        if req.path == PREFIX + "/browse":
            p, = parse_qs(req.query, keep_blank_values=True)["path"]
            service.calls.append(("browse", p))
            if service.browse_mode == "malformed":
                return self.respond(200, b'{"entries":[')
            if service.browse_mode == "unavailable":
                return self.respond(503, b"unavailable")
            rows = {
                ROOT: [("hello.txt", HELLO), (NAME, DATA), ("child", None), ("empty", b"")],
                ROOT + "/child": [("deep.txt", b"deep")],
            }
            if service.extra:
                rows[ROOT].append(("extra", b""))
            if p not in rows:
                return self.respond(404, b"no directory")
            entries = []
            for name, data in rows[p]:
                e = {"name": name, "path": p + "/" + name, "kind": "folder" if data is None else "file"}
                if data is not None:
                    e.update(size=len(data))
                    if service.browse_mode != "missing-digest":
                        e["sha256"] = hashlib.sha256(data).hexdigest()
                entries.append(e)
            return self.respond(200, json.dumps({"dir": DIR, "path": p, "entries": entries}).encode())
        if req.path.startswith(PREFIX + "/files/"):
            p = unquote(req.path[len(PREFIX + "/files/"):], errors="strict")
            span = self.headers.get("Range")
            service.calls.append(("file", p, span))
            if service.file_mode == "missing":
                return self.respond(404, b"gone")
            if service.file_mode == "unavailable":
                return self.respond(503, b"unavailable")
            if p == ROOT + "/hello.txt":
                return self.respond(200, HELLO, X_Content_SHA256=hashlib.sha256(HELLO).hexdigest())
            assert p == ROOT + "/" + NAME
            assert re.fullmatch(r"bytes=[0-9]+-[0-9]+", span)
            lo, hi = map(int, span.removeprefix("bytes=").split("-"))
            if service.file_mode == "ignore":
                # Leave the body unavailable so a ranged client can exercise
                # rejecting an ignored Range at headers.
                self.send_response(200)
                self.send_header("Content-Length", str(len(DATA)))
                self.end_headers()
                return
            body = DATA[lo : hi + 1]
            if service.file_mode == "short":
                body = body[:-1]
            value = f"bytes {lo + (service.file_mode == 'wrong-range')}-{hi}/{len(DATA)}"
            digest = hashlib.sha256(DATA).hexdigest()
            if service.file_mode == "different-version":
                digest = "0" * 64
            elif service.file_mode == "slice-digest":
                digest = hashlib.sha256(body).hexdigest()
            headers = {"Content_Range": value}
            if service.file_mode != "missing-digest":
                headers["X_Content_SHA256"] = digest
            return self.respond(206, body, **headers)
        self.respond(404, b"bad route")
