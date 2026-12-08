"""Loopback fixture and ONC RPC tests; --native additionally uses the macOS VFS."""
import contextlib
import hashlib
import http.server
import json
import os
from pathlib import Path
import re
import selectors
import socket
import struct
import subprocess
import sys
import tempfile
import threading
import time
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
                # Make the ignored body unavailable: the bridge must reject at headers
                # rather than wait for chunks outside the requested range.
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


def u32(*numbers):
    return struct.pack(f"!{len(numbers)}I", *numbers)


def u64(n):
    return struct.pack("!Q", n)


def opaque(data):
    if isinstance(data, str):
        data = data.encode()
    return u32(len(data)) + data + bytes(-len(data) % 4)


class Xdr:
    def __init__(self, data):
        self.data = data
        self.at = 0

    def take(self, n):
        data = self.data[self.at : self.at + n]
        self.at += n
        assert len(data) == n
        return data

    def u32(self):
        return struct.unpack("!I", self.take(4))[0]

    def u64(self):
        return struct.unpack("!Q", self.take(8))[0]

    def opaque(self):
        n = self.u32()
        value = self.take(n)
        assert self.take(-n % 4) == bytes(-n % 4)
        return value

    def done(self):
        assert self.at == len(self.data)


class Client:
    def __init__(self, sock, uid=None):
        self.sock = sock
        self.stream = sock.makefile("rb")
        self.xid = 0
        self.uid = os.geteuid() if uid is None else uid

    def call(self, prog, op, payload=b"", *, auth=True, fragment=False, accepted=0):
        self.xid += 1
        cred = u32(0) + opaque("smoke") + u32(self.uid, os.getegid(), 0)
        req = u32(self.xid, 0, 2, prog, 3, op) + (u32(1) + opaque(cred) if auth else u32(0, 0))
        req += u32(0, 0) + payload
        if fragment:
            self.sock.sendall(u32(9) + req[:9])
            req = req[9:]
        self.sock.sendall(u32(0x80000000 | len(req)) + req)
        marker, = struct.unpack("!I", self.stream.read(4))
        assert marker & 0x80000000
        rep = Xdr(self.stream.read(marker & 0x7FFFFFFF))
        assert [rep.u32(), rep.u32()] == [self.xid, 1]
        if accepted is None:
            assert [rep.u32(), rep.u32(), rep.u32()] == [1, 1, 1]
            rep.done()
        else:
            assert [rep.u32(), rep.u32(), rep.u32(), rep.u32()] == [0, 0, 0, accepted]
        return rep

    def nfs(self, op, fh, args=b"", status=0):
        rep = self.call(100003, op, opaque(fh) + args)
        actual = rep.u32()
        assert actual == status, (op, "expected NFS status", status, "got", actual)
        return rep


@contextlib.contextmanager
def client(port, uid=None):
    with socket.create_connection(("127.0.0.1", port), timeout=15) as sock:
        c = Client(sock, uid)
        with c.stream:
            yield c


def lookup(c, parent, name):
    rep = c.nfs(3, parent, opaque(name))
    fh = rep.opaque()
    assert len(fh) == 24
    assert rep.u32() == 1
    rep.take(84)
    assert rep.u32() == 0
    rep.done()
    return fh


def file_attrs(rep):
    assert rep.u32() == 1  # NF3REG
    rep.take(16)  # mode, nlink, uid, gid
    size = rep.u64()
    rep.take(40)  # used, rdev, fsid, fileid, atime
    mtime = (rep.u32(), rep.u32())
    assert mtime[1] < 1_000_000_000
    rep.take(8)  # ctime
    return size, mtime


def getattr_file(c, fh):
    rep = c.nfs(1, fh)
    attrs = file_attrs(rep)
    rep.done()
    return attrs


def read(c, fh, off, count, *, data=b"", eof=False, status=0):
    rep = c.nfs(6, fh, u64(off) + u32(count), status)
    assert rep.u32() == (not status)
    attrs = None
    if not status:
        attrs = file_attrs(rep)
        assert rep.u32() == len(data)
        assert rep.u32() == eof
        assert rep.opaque() == data
    rep.done()
    return attrs


def readdir(c, fh, limit, *, cookie=0, verf=0, status=0):
    rep = c.nfs(16, fh, u64(cookie) + u64(verf) + u32(limit), status)
    assert rep.u32() == 0
    if status:
        rep.done()
        return
    ver = rep.u64()
    names = []
    while rep.u32():
        rep.u64()  # fileid
        names.append(rep.opaque().decode())
        cookie = rep.u64()
    done = rep.u32()
    rep.done()
    return names, cookie, ver, done


def ready_line(stream, what):
    with selectors.DefaultSelector() as selector:
        selector.register(stream, selectors.EVENT_READ)
        if not selector.select(timeout=15):
            raise RuntimeError(f"timed out waiting for {what} readiness")
        line = stream.readline()
        assert line, f"{what} exited without readiness"
        return line


@contextlib.contextmanager
def probe_listener(upstream_port, dir_id, root_path, *, binary="build/okdisk-mount-probe"):
    with subprocess.Popen([binary, str(upstream_port), dir_id, root_path],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as probe:
        try:
            port, export = ready_line(probe.stdout, "mount probe").split()
            yield int(port), export
        finally:
            probe.stdin.close()
            try:
                probe.wait(timeout=12)
            except subprocess.TimeoutExpired:
                probe.kill()
                probe.wait(timeout=5)
                raise
        assert probe.returncode == 0, probe.returncode


def mount_root(c, export):
    rep = c.call(100005, 1, opaque(export))
    assert rep.u32() == 0
    root = rep.opaque()
    assert len(root) == 24
    assert [rep.u32(), rep.u32()] == [1, 1]
    rep.done()
    return root


def protocol(f):
    with probe_listener(f.server_port, DIR, ROOT) as (port, export):
        with client(port) as c:
            c.call(100003, 0, auth=False, fragment=True).done()
            c.call(100005, 1, opaque(export), auth=False, accepted=None)
            with client(port, os.geteuid() + 1) as wrong:
                wrong.call(100005, 1, opaque(export), accepted=None)
            rep = c.call(100005, 5)
            assert rep.u32() == 0
            rep.done()
            rep = c.call(100005, 1, opaque("/invalid"))
            assert rep.u32() == 13
            rep.done()
            assert f.calls == []
            root = mount_root(c, export)
            assert f.calls == [("browse", ROOT)]
            forged = root[:-1] + bytes([root[-1] ^ 1])
            c.nfs(1, forged, status=70).done()
            attr = c.nfs(1, root)
            assert [attr.u32() for _ in range(5)] == [2, 0o700, 2, os.geteuid(), os.getegid()]
            attr.take(64)
            attr.done()
            if os.geteuid() != 0:
                with client(port, 0) as bootstrap:
                    attr = bootstrap.nfs(1, root)
                    attr.take(84)
                    attr.done()
                    bootstrap.call(100003, 16, opaque(root) + u64(0) * 2 + u32(1024), accepted=None)
            assert f.calls == [("browse", ROOT)]
            first, cookie, ver, eof = readdir(c, root, 52)
            assert first == ["."] and not eof
            names, _, _, eof = readdir(c, root, 1024, cookie=cookie, verf=ver)
            assert names == ["..", "child", "empty", "hello.txt", NAME] and eof
            assert f.calls == [("browse", ROOT)] * 3
            f.extra = True
            readdir(c, root, 1024, cookie=cookie, verf=ver, status=10003)
            f.extra = False
            assert readdir(c, root, 32, status=10005) is None
            c.nfs(3, root, opaque("not present"), 2).take(4)
            child = lookup(c, root, "child")
            before = len(f.calls)
            assert readdir(c, child, 1024)[0] == [".", "..", "deep.txt"]
            assert f.calls[before:] == [("browse", ROOT), ("browse", ROOT + "/child")]
            hello = lookup(c, root, "hello.txt")
            assert hello == lookup(c, root, "hello.txt")
            data = lookup(c, root, NAME)
            empty = lookup(c, root, "empty")
            assert not any(call[0] == "file" for call in f.calls)
            read(c, hello, 0, 65536, data=HELLO, eof=True)
            assert f.calls[-2:] == [("browse", ROOT), ("file", ROOT + "/hello.txt", f"bytes=0-{len(HELLO)-1}")]
            before = len(f.calls)
            read(c, empty, 0, 10, eof=True)
            read(c, data, len(DATA), 10, eof=True)
            assert f.calls[before:] == [("browse", ROOT)] * 2
            read(c, data, len(DATA) - 5, 1024, data=DATA[-5:], eof=True)
            assert f.calls[-1] == ("file", ROOT + "/" + NAME, f"bytes={len(DATA)-5}-{len(DATA)-1}")
            for _ in range(2):
                start = len(f.calls)
                read(c, data, 65537, 133, data=DATA[65537:65670])
                assert f.calls[start:] == [("browse", ROOT), ("file", ROOT + "/" + NAME, "bytes=65537-65669")]
            for mode, status in [("missing", 2), ("unavailable", 5), ("ignore", 5), ("short", 5),
                                 ("wrong-range", 5), ("different-version", 5), ("slice-digest", 5),
                                 ("missing-digest", 5)]:
                f.file_mode = mode
                read(c, data, 65537, 133, status=status)
            f.file_mode = "normal"
            f.browse_mode = "missing-digest"
            start = len(f.calls)
            read(c, data, 65537, 133, status=5)
            assert f.calls[start:] == [("browse", ROOT)]
            f.browse_mode = "normal"
            read(c, data, 65537, 133, data=DATA[65537:65670])
            for mode in ("malformed", "unavailable"):
                f.browse_mode = mode
                start = len(f.calls)
                read(c, data, 0, 5, status=5)
                assert f.calls[start:] == [("browse", ROOT)]
            f.browse_mode = "normal"
            before = len(f.calls)
            for op in (2, 7, 8, 9, 12, 13, 14, 16, 21):
                c.call(100003, op, opaque(root), accepted=4).done()  # short XDR
            for op in (10, 11, 15):
                rep = c.nfs(op, root, status=10004)
                assert rep.take(12 if op == 15 else 8) == bytes(12 if op == 15 else 8)
                rep.done()
            assert len(f.calls) == before
            print("PASS protocol: lazy metadata, exact ranges, legacy small reads, errors and isolation")



def mounted(path):
    output = subprocess.check_output(["/sbin/mount"], text=True, timeout=10)
    return any(" on " + str(path) + " (" in line for line in output.splitlines())


def cli_args(f, path):
    return ["build/okdisk-mount", "--host", "127.0.0.1", "--port", str(f.server_port),
            "--dir", DIR, "--path", ROOT, "--mountpoint", str(path)]


def validation(f):
    with tempfile.TemporaryDirectory(prefix="okdisk-invalid-") as d:
        path = Path(d)
        (path / "not-empty").touch()
        for args in (cli_args(f, path), cli_args(f, path)[:-1] + [str(path / "missing")],
                     cli_args(f, path)[:2] + ["localhost"] + cli_args(f, path)[3:]):
            p = subprocess.run(args, capture_output=True, timeout=10)
            assert p.returncode != 0 and p.stdout == b"" and p.stderr
    print("PASS CLI: invalid arguments and mountpoints fail with stderr and no readiness")


def native(f):
    path = Path(tempfile.mkdtemp(prefix="okdisk-mount-smoke-")).resolve()
    p = None
    try:
        p = subprocess.Popen(cli_args(f, path), stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        with selectors.DefaultSelector() as selector:
            selector.register(p.stdout, selectors.EVENT_READ)
            if not selector.select(timeout=35):
                raise RuntimeError("timed out waiting for mount readiness")
            line = p.stdout.readline()
        if line != b"READY\n":
            status = p.wait(timeout=10)
            assert status != 0 and not line, (status, line)
            diagnostic = p.stderr.read().decode(errors="replace").strip()
            print(f"Native mount failed in {path}, exit {status}:\n{diagnostic}", file=sys.stderr)
            print(f"Observed loopback HTTP requests before failure: {f.calls!r}", file=sys.stderr)
            return 1
        assert mounted(path), "READY without an actual mount"
        names = subprocess.check_output(["/bin/ls", "-1", str(path)], timeout=20, text=True).splitlines()
        assert {"hello.txt", "empty", "child"}.issubset(names), names
        assert not any(call[0] == "file" for call in f.calls), f.calls
        assert subprocess.check_output(["/bin/cat", str(path / "hello.txt")], timeout=20) == HELLO
        assert subprocess.check_output(["/bin/cat", str(path / NAME)], timeout=24) == DATA
        failure = subprocess.run(["/usr/bin/touch", str(path / "blocked")], capture_output=True, timeout=15)
        assert failure.returncode != 0
        p.terminate()
        out, err = p.communicate(timeout=25)
        assert p.returncode == 0 and out == b"" and not mounted(path), (p.returncode, out, err)
        assert not list(path.iterdir()), "local directory not empty after unmount"
        print("PASS native: READY, ls, small and multi-block cat, read-only, SIGTERM unmount")
        return 0
    finally:
        if p:
            if p.poll() is None:
                p.terminate()
                try:
                    _, err = p.communicate(timeout=30)
                except subprocess.TimeoutExpired:
                    p.kill()
                    _, err = p.communicate(timeout=5)
                if err:
                    print(err.decode(errors="replace").rstrip(), file=sys.stderr)
            p.stdout.close()
            p.stderr.close()
        # If privacy policy denied the explicit unmount, macOS may detach the
        # now-unresponsive soft mount. Never rmdir a path that is still mounted.
        deadline = time.monotonic() + 25
        while mounted(path) and time.monotonic() < deadline:
            time.sleep(0.5)
        if not mounted(path):
            path.rmdir()
        else:
            print(f"Mount still present at {path}; not removing it", file=sys.stderr)


if __name__ == "__main__":
    with Fixture() as f:
        thread = threading.Thread(target=f.serve_forever, daemon=True)
        thread.start()
        try:
            if sys.argv[1:] == ["--native"]:
                sys.exit(native(f))
            assert not sys.argv[1:]
            validation(f)
            protocol(f)
        finally:
            f.shutdown()
            thread.join()
