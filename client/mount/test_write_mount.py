"""Writable NFSv3 wire probes (no mount_nfs or kernel VFS).

Default: loopback HTTP contract fixture, including failure injection.
--real: actual okdiskd and C core on two scratch replicas, including restart.
"""
import contextlib
import errno
import hashlib
import http.server
import json
import os
from pathlib import Path
import signal
import subprocess
import sys
import tempfile
import threading
import time
from urllib.parse import parse_qs, quote, unquote, urlsplit

from test_mount import (DIR, PREFIX, Handler, client, getattr_file, lookup, mount_root, opaque,
                        probe_listener, read, ready_line, u32, u64)
from test_real_mount import daemon, enable_listener, json_request, request, stop

ROOT = 'scope & "quotes"'
WORK = 'working % # café'
TARGET = 'save # "me".bin'
SAVED = b"published bytes\0\xff"
NOENT, IO, EXIST, NOTDIR, ISDIR, INVAL, FBIG, NOSPC, NOTEMPTY, STALE = 2, 5, 17, 20, 21, 22, 27, 28, 66, 70
NOTSUPP = 10004


def attrs(*, mode=None, size=None, uid=None):
    return (u32(0) if mode is None else u32(1, mode)) + (u32(0) if uid is None else u32(1, uid)) + u32(0) + (
        u32(0) if size is None else u32(1) + u64(size)) + u32(0, 0)


def fattr(rep):
    kind, mode, _, uid, gid = [rep.u32() for _ in range(5)]
    size = rep.u64()
    rep.u64()  # used
    rep.take(16)  # specdata, fsid
    fileid = rep.u64()
    rep.take(8)  # atime
    mtime = (rep.u32(), rep.u32())
    ctime = (rep.u32(), rep.u32())
    assert uid == os.geteuid() and gid == os.getegid()
    assert mtime[1] < 1_000_000_000 and ctime[1] < 1_000_000_000
    return kind, mode, size, fileid, mtime, ctime


def post(rep):
    present = rep.u32()
    assert present in (0, 1)
    return fattr(rep) if present else None


def wcc(rep):
    present = rep.u32()
    assert present in (0, 1)
    before = (rep.u64(), tuple(rep.u32() for _ in range(2)), tuple(rep.u32() for _ in range(2))) if present else None
    return before, post(rep)


def new(c, root, name, *, how=0, verifier=b"verifier", size=None, directory=False, status=0):
    args = opaque(name)
    if not directory:
        args += u32(how)
    args += verifier if how == 2 else attrs(mode=0o755 if directory else 0o644, size=size)
    rep = c.nfs(9 if directory else 8, root, args, status)
    fh, obj = None, None
    if not status:
        assert rep.u32() == 1
        fh = rep.opaque()
        assert len(fh) == 24
        obj = post(rep)
        assert obj[:2] == ((2, 0o700) if directory else (1, 0o600))
        if size is not None or directory:
            assert obj[2] == (size or 0)
    before, after = wcc(rep)
    if not status:
        assert before and after
    rep.done()
    return fh


def write(c, file, offset, data, *, stable=0, count=None, status=0, committed=None):
    rep = c.nfs(7, file, u64(offset) + u32(len(data), stable) + opaque(data), status)
    before, after = wcc(rep)
    verifier = None
    if not status:
        assert rep.u32() == (len(data) if count is None else count)
        if committed is None:
            committed = 2 if stable or not data else 0
        actual = rep.u32()
        assert actual == committed, (offset, len(data), stable, actual, committed)
        verifier = rep.take(8)
        if actual == 0:
            assert after is None  # no stale upstream post-op attrs
        else:
            assert before and after
    rep.done()
    return verifier


def setattr(c, file, *, size=None, mode=None, uid=None, guard=None, status=0):
    rep = c.nfs(2, file, attrs(mode=mode, size=size, uid=uid) + (u32(0) if guard is None else u32(1, *guard)), status)
    before, after = wcc(rep)
    if not status:
        assert before and after and (size is None or after[2] == size)
    rep.done()


def commit(c, file, *, off=0, count=0, status=0):
    rep = c.nfs(21, file, u64(off) + u32(count), status)
    wcc(rep)
    verifier = rep.take(8) if not status else None
    rep.done()
    return verifier


def remove(c, dirfh, name, *, directory=False, status=0):
    rep = c.nfs(13 if directory else 12, dirfh, opaque(name), status)
    before, after = wcc(rep)
    if not status:
        assert before and after and before[1] != after[4]
    rep.done()


def move(c, old_parent, old, new_parent, name, *, status=0):
    rep = c.nfs(14, old_parent, opaque(old) + opaque(new_parent) + opaque(name), status)
    a, b = wcc(rep), wcc(rep)
    if not status:
        assert all(a) and all(b)
    rep.done()


def absent(c, dirfh, name):
    rep = c.nfs(3, dirfh, opaque(name), NOENT)
    assert post(rep) is None
    rep.done()


def exercise_writes(c, root, nfs_port, outside_read):
    rep = c.nfs(19, root)
    assert post(rep)[:2] == (2, 0o700)  # root metadata is available during mount preflight
    assert [rep.u32() for _ in range(7)] == [65536, 65536, 4096, 65536, 65536, 4096, 65536]
    assert rep.u64() == 1 << 40
    assert [rep.u32() for _ in range(3)] == [0, 1, 8]
    rep.done()
    rep = c.nfs(4, root, u32(63))
    assert post(rep)[:2] == (2, 0o700) and rep.u32() == 0x1f
    rep.done()
    for uid in {os.geteuid() + 1, 0} - {os.geteuid()}:
        with client(nfs_port, uid) as wrong:
            wrong.call(100003, 8, opaque(root) + opaque("blocked") + u32(0) + attrs(), accepted=None)
    new(c, root, "..", status=INVAL)
    new(c, root, "a/b", status=INVAL)
    new(c, root, "x" * 256, status=63)
    absent(c, root, "blocked")
    forge = root[:-1] + bytes([root[-1] ^ 1])
    new(c, forge, "escape", status=STALE)

    work = new(c, root, WORK, directory=True)
    new(c, root, WORK, directory=True, status=EXIST)
    name = "data ? %23.bin"
    file = new(c, work, name, how=2)
    assert file == new(c, work, name, how=2)
    # A new TCP connection and a different XID still match the exclusive verifier.
    with client(nfs_port) as retry:
        retry.call(100003, 0, auth=False).done()
        assert new(retry, work, name, how=2) == file
    new(c, work, name, how=2, verifier=b"changed!", status=EXIST)
    new(c, work, name, how=1, status=EXIST)
    setattr(c, file, mode=0o4666, status=NOTSUPP)
    setattr(c, file, uid=os.geteuid() + 1, status=1)
    setattr(c, file, size=7, guard=(0, 0), status=10002)
    initial = bytes(range(256)) * 256
    original_xid = c.xid
    token = write(c, file, 0, initial + b"not written", count=65536)
    assert token == write(c, file, len(initial), b"tail", stable=1)
    assert token == write(c, file, 1, b"\xff\0N", stable=2)
    assert token == write(c, file, len(initial) + 10, b"end")
    assert token == write(c, file, len(initial) + 100, b"")  # no extension
    current_xid, c.xid = c.xid, original_xid
    assert token == write(c, file, 0, initial + b"not written", count=65536)
    c.xid = current_xid  # replay cannot overwrite the later disjoint/overlapping writes
    expected = initial[:1] + b"\xff\0N" + initial[4:] + b"tail" + bytes(6) + b"end"
    assert token == commit(c, file, off=10, count=500)
    assert token == commit(c, file)
    # A fresh EXCLUSIVE replay still identifies the same live create after
    # writes; it must return the same handle without discarding those writes.
    assert new(c, work, name, how=2) == file
    assert outside_read(WORK + "/" + name) == expected
    read(c, file, 0, 29, data=expected[:29])
    read(c, file, 65531, 100, data=expected[65531:], eof=True)
    write(c, file, (1 << 64) - 3, b"too big", status=FBIG)
    malformed = u64(0) + u32(1, 2) + opaque(b"length mismatch")
    c.call(100003, 7, opaque(file) + malformed, accepted=4).done()
    assert new(c, work, name) == file  # UNCHECKED not a replacement PUT
    assert outside_read(WORK + "/" + name) == expected
    setattr(c, file, size=19)
    assert outside_read(WORK + "/" + name) == expected[:19]
    setattr(c, file, size=32)
    assert outside_read(WORK + "/" + name) == expected[:19] + bytes(13)
    assert new(c, work, name, size=0) == file  # CREATE with size truncates
    read(c, file, 0, 1024, eof=True)
    assert new(c, work, "resized", how=1, size=381)
    assert outside_read(WORK + "/resized") == bytes(381)
    remove(c, work, "resized")
    remove(c, root, WORK, status=ISDIR)
    remove(c, work, name, directory=True, status=NOTDIR)
    remove(c, root, WORK, directory=True, status=NOTEMPTY)
    assert lookup(c, work, name) == file
    remove(c, work, name)
    c.nfs(1, file, status=STALE).done()
    new(c, work, name, how=2, status=EXIST)  # retired verifier cannot recreate a deleted file
    absent(c, work, name)
    assert new(c, work, name, how=1) != file  # stale handle cannot retarget
    remove(c, work, name)
    remove(c, work, name, status=NOENT)
    remove(c, root, WORK, directory=True)
    commit(c, file, status=STALE)
    c.nfs(1, work, status=STALE).done()

    dest = new(c, root, TARGET, how=1)
    write(c, dest, 0, b"the old bytes")
    staging = new(c, root, "staging", directory=True)
    temp = new(c, staging, "editor .tmp", how=1)
    write(c, temp, 0, SAVED)
    commit(c, temp)
    move(c, staging, "editor .tmp", root, TARGET)
    absent(c, staging, "editor .tmp")
    assert lookup(c, root, TARGET) == temp
    c.nfs(1, dest, status=STALE).done()
    read(c, temp, 0, 1000, data=SAVED, eof=True)
    assert outside_read(TARGET) == SAVED
    move(c, root, TARGET, root, TARGET)  # same path is a no-op
    move(c, root, TARGET, root, "staging", status=ISDIR)
    move(c, root, "staging", root, TARGET, status=NOTDIR)
    deep = new(c, staging, "deep", directory=True)
    kept = new(c, deep, "hold", how=1)
    write(c, kept, 0, b"move a populated directory")
    move(c, root, "staging", deep, "cycle", status=INVAL)
    move(c, root, "staging", root, "moved")
    assert lookup(c, root, "moved") == staging and lookup(c, staging, "deep") == deep
    read(c, kept, 0, 1024, data=b"move a populated directory", eof=True)
    assert outside_read("moved/deep/hold") == b"move a populated directory"
    absent(c, root, "staging")
    empty_dir = new(c, root, "incoming", directory=True)
    move(c, root, "incoming", root, "moved", status=NOTEMPTY)
    assert lookup(c, root, "incoming") == empty_dir
    old_empty = new(c, root, "empty-destination", directory=True)
    move(c, root, "incoming", root, "empty-destination")
    assert lookup(c, root, "empty-destination") == empty_dir
    c.nfs(1, old_empty, status=STALE).done()
    return temp, token


class MutationFixture(http.server.ThreadingHTTPServer):
    daemon_threads = True

    def __init__(self):
        super().__init__(("127.0.0.1", 0), MutationHandler)
        self.files = {ROOT: None, "outside": b"do not touch"}
        self.gen = {}
        self.idem = set()  # retained keys, including retired verifiers
        self.live_exclusive = {}
        self.generation = 0
        self.mutations = []
        self.error = None
        self.guarded = True
        self.lose_write_receipt = False
        self.legacy = False
        self.legacy_rmdir = False

    def install(self, path, data):
        self.generation += 1
        self.files[path] = data
        self.gen[path] = self.generation
        return self.generation


class MutationHandler(Handler):
    def j(self, status, **payload):
        self.respond(status, json.dumps(payload).encode())

    def do_GET(self):
        req, fixture = urlsplit(self.path), self.server
        if ((req.path in (PREFIX + "/move", PREFIX + "/attrs") and not fixture.legacy) or
                (req.path == PREFIX + "/rmdir" and not fixture.legacy_rmdir)):
            return self.respond(405, b'{"error":"method_not_allowed"}', Allow="POST")
        if req.path == PREFIX + "/browse":
            path, = parse_qs(req.query, keep_blank_values=True)["path"]
            if path not in fixture.files or fixture.files[path] is not None:
                return self.j(404, error="not_found")
            entries = []
            for p, data in fixture.files.items():
                if p.rpartition("/")[0] != path:
                    continue
                e = dict(name=p.rsplit("/", 1)[-1], path=p, kind="folder" if data is None else "file")
                if data is not None:
                    e.update(size=len(data), generation=fixture.gen[p], sha256=hashlib.sha256(data).hexdigest())
                entries.append(e)
            capability = {"guarded_write_limit": 1 << 40} if fixture.guarded else {}
            return self.j(200, entries=entries, **capability)
        if req.path.startswith(PREFIX + "/files/"):
            p = unquote(req.path[len(PREFIX + "/files/"):])
            if fixture.files.get(p) is not None:
                data = fixture.files[p]
                lo, hi = map(int, self.headers["Range"][6:].split("-"))
                return self.respond(206, data[lo:hi+1], Content_Range=f"bytes {lo}-{hi}/{len(data)}",
                                    X_Content_SHA256=hashlib.sha256(data).hexdigest())
        self.j(404, error="not_found")

    def mutation(self):
        f = self.server
        route = self.path[len(PREFIX):]
        body = self.rfile.read(int(self.headers.get("Content-Length", 0)))
        file = route.startswith("/files/")
        params = {} if file else json.loads(body)
        path = unquote(route[7:]) if file else params["path"]
        assert path.startswith(ROOT + "/"), path
        assert path.rpartition("/")[0] in f.files
        f.mutations.append((self.command, path))
        if route == "/rmdir" and f.legacy_rmdir:
            return self.j(404, error="not_found")
        if f.error:
            status, code = f.error
            if code is None:
                return self.respond(status, b"not a transaction receipt")
            return self.j(status, error=code)
        if self.command == "PUT" and file:
            assert self.headers["If-None-Match"] == "*"
            key = self.headers.get("Idempotency-Key")
            if key in f.idem:
                if f.live_exclusive.get(path) == key:
                    return self.j(200, generation=f.gen[path], replayed=True)
                return self.j(412, error="precondition_failed")
            if path in f.files:
                return self.j(412, error="precondition_failed")
            gen = f.install(path, body)
            if key:
                f.idem.add(key)
                f.live_exclusive[path] = key
            return self.j(201, generation=gen)
        if self.command == "PATCH" and file:
            assert self.headers["Content-Type"] == "application/octet-stream"
            off, size = self.headers.get("X-OKDisk-Offset"), self.headers.get("X-OKDisk-Size")
            guard = self.headers.get("X-OKDisk-Offset-If-Generation")
            if guard:
                assert off is None and size is None
                off, gen = guard.split(":")
                if f.gen.get(path) != int(gen):
                    return self.j(412, error="precondition_failed")
            assert (off is None) != (size is None)
            old = f.files[path]
            if off is None:
                assert body == b""
                result = old[:int(size)].ljust(int(size), b"\0")
            else:
                at = int(off)
                result = old[:at].ljust(at, b"\0") + body + old[at+len(body):]
            gen = f.install(path, result)
            if f.lose_write_receipt:
                return self.respond(200, b"receipt missing")
            return self.j(200, generation=gen)
        if route == "/attrs" and self.command == "POST":
            assert set(params) <= {"path", "kind", "size", "generation"}
            if params.get("generation", f.gen[path]) != f.gen[path]:
                return self.j(412, error="not_sync")
            return self.j(200, generation=f.install(path, f.files[path][:params["size"]].ljust(params["size"], b"\0")))
        if route == "/folders" and self.command == "POST":
            f.install(path, None)
            return self.j(201, path=path)
        if route == "/rmdir" or self.command == "DELETE" and file:
            if any(p.startswith(path + "/") for p in f.files):
                return self.j(409, error="not_empty")
            del f.files[path]
            f.live_exclusive.pop(path, None)
            return self.j(200, path=path)
        if route == "/move" and self.command == "POST":
            dst = params["new_path"]
            assert dst.startswith(ROOT + "/")
            if any(p.startswith(dst + "/") for p in f.files):
                return self.j(409, error="not_empty")
            for p in list(f.files):
                if p == path or p.startswith(path + "/"):
                    target = dst + p[len(path):]
                    f.live_exclusive.pop(p, None)
                    f.live_exclusive.pop(target, None)
                    f.install(target, f.files.pop(p))
            return self.j(200, path=path, new_path=dst)
        raise AssertionError((self.command, route))

    do_PUT = do_PATCH = do_POST = do_DELETE = mutation


@contextlib.contextmanager
def controlled_bridge(upstream, dir_id, root_path=ROOT):
    with subprocess.Popen(["build/okdisk-mount-probe", str(upstream), dir_id, root_path],
                          stdin=subprocess.PIPE, stdout=subprocess.PIPE, text=True) as proc:
        try:
            port, export = ready_line(proc.stdout, "controlled mount probe").split()
            with client(int(port)) as c:
                yield proc, c, mount_root(c, export)
        finally:
            if proc.poll() is None:
                proc.kill()
            proc.wait(timeout=5)


def control(proc, cmd, expected):
    proc.stdin.write(cmd)
    proc.stdin.flush()
    assert ready_line(proc.stdout, cmd).strip() == expected


def until(predicate):
    end = time.monotonic() + 5
    while not predicate():
        assert time.monotonic() < end, "timed out waiting for idle writeback"
        time.sleep(0.02)


def fixture_writeback(f):
    path = ROOT + "/deferred"
    with controlled_bridge(f.server_port, DIR) as (proc, c, root):
        file = new(c, root, "deferred")
        other = new(c, root, "other")
        n = len(f.mutations)
        token = write(c, file, 0, b"abc")
        assert token == write(c, file, 3, b"def")
        assert token == commit(c, other)  # not a flush for this file
        assert len(f.mutations) == n
        assert token == commit(c, file, off=4, count=1)
        assert f.mutations[n:] == [("PATCH", path)] and f.files[path] == b"abcdef"
        assert token == commit(c, file, off=2)  # count=0: through EOF
        assert len(f.mutations) == n + 1

        write(c, file, 6, b"ghi")
        assert getattr_file(c, file)[0] == 9
        assert f.files[path] == b"abcdefghi"
        write(c, file, 9, b"jkl")
        read(c, file, 7, 20, data=b"hijkl", eof=True)
        write(c, file, 12, b"m")
        until(lambda: f.files[path] == b"abcdefghijklm")

        # The newer overlap must not be overwritten by an older batch.
        write(c, file, 3, b"AAAA")
        write(c, file, 5, b"ZZ", committed=2)
        assert f.files[path] == b"abcAAZZhijklm"

        # An unavailable backend must block every conflicting observation or
        # mutation and shutdown, without turning lost bytes into success.
        f.error = (503, "replica_unavailable")
        write(c, file, 13, b"tail")
        assert token == write(c, file, 17, b"!")
        commit(c, file, status=IO)
        c.nfs(1, file, status=IO).done()
        read(c, file, 0, 20, status=IO)
        lookup_fail = c.nfs(3, root, opaque("deferred"), status=IO)
        assert post(lookup_fail) is None
        lookup_fail.done()
        remove(c, root, "deferred", status=IO)
        move(c, root, "deferred", root, "renamed", status=IO)
        setattr(c, file, size=0, status=IO)
        new(c, root, "deferred", size=0, status=IO)
        write(c, file, 0, b"stable", stable=2, status=IO)
        control(proc, "d", f"drain {errno.EIO}")
        control(proc, "s", f"stop {errno.EIO}")
        assert f.files[path] == b"abcAAZZhijklm"
        f.error = None
        control(proc, "d", "drain 0")
        assert f.files[path] == b"abcAAZZhijklmtail!"
        # A WRITE during the unmount window has to be durable too.
        write(c, file, 18, b"drained", committed=2)
        assert f.files[path].endswith(b"tail!drained")
        control(proc, "r", "resumed")
        write(c, file, 0, b"changed")
        setattr(c, file, size=7)
        assert f.files[path] == b"changed"

        bounded = new(c, root, "bounded")
        block = b"\x17" * 65536
        n = len(f.mutations)
        for offset in range(0, 2 * 1024 * 1024, len(block)):
            write(c, bounded, offset, block)
        assert len(f.mutations) == n
        write(c, bounded, 2 * 1024 * 1024, block)
        assert len(f.files[ROOT + "/bounded"]) == 2 * 1024 * 1024
        assert len(f.mutations) == n + 1
        control(proc, "s", "stop 0")
        assert f.files[ROOT + "/bounded"] == block * 33
        assert proc.wait(timeout=5) == 0

    # A request may have reached the durable point but lost its response.
    # If another writer advances the file meanwhile, a retry must never
    # apply the old range a second time over the newer accepted value.
    with controlled_bridge(f.server_port, DIR) as (proc, c, root):
        file = lookup(c, root, "deferred")
        f.lose_write_receipt = True
        write(c, file, 0, b"uncertain")
        commit(c, file, status=IO)
        assert f.files[path] == b"uncertain"
        f.lose_write_receipt = False
        f.install(path, b"external durable")
        commit(c, file, status=IO)
        control(proc, "s", f"stop {errno.EIO}")
        assert f.files[path] == b"external durable"


def fixture_run():
    with MutationFixture() as f:
        thread = threading.Thread(target=f.serve_forever, daemon=True)
        thread.start()
        try:
            with probe_listener(f.server_port, DIR, ROOT) as (port, export), client(port) as c:
                root = mount_root(c, export)
                f.legacy = True
                new(c, root, "unsafe on legacy", status=NOTSUPP)
                assert not f.mutations, f.mutations
                f.legacy = False
                file, _ = exercise_writes(c, root, port, lambda path: f.files[ROOT + "/" + path])
                for http_status, error, nfs_status in [(503, "replica_unavailable", IO), (503, "read_only", 30),
                                                       (507, "no_space", NOSPC), (413, "too_large", FBIG),
                                                       (202, "queued", IO), (200, None, IO), (403, "access", 13)]:
                    f.error = (http_status, error)
                    write(c, file, 0, b"must not write", stable=2, status=nfs_status)
                    assert f.files[ROOT + "/" + TARGET] == SAVED
                f.error = None
                f.guarded = False
                legacy = new(c, root, "legacy-write")
                write(c, legacy, 0, b"old daemon", committed=2)
                assert f.files[ROOT + "/legacy-write"] == b"old daemon"
                f.guarded = True
                new(c, root, "vanished", directory=True)
                # Both a missing route and a folder removed after browse return
                # the same POST 404. Only the former is unsupported.
                f.legacy_rmdir = True
                remove(c, root, "vanished", directory=True, status=NOTSUPP)
                assert ROOT + "/vanished" in f.files
                f.legacy_rmdir = False
                f.error = (404, "not_found")
                remove(c, root, "vanished", directory=True, status=NOENT)
                f.error = None
                remove(c, root, "vanished", directory=True)
                f.error = (503, "in_doubt")
                move(c, root, TARGET, root, "failure", status=IO)
                absent(c, root, "failure")
                read(c, file, 0, 1000, data=SAVED, eof=True)
                assert f.files["outside"] == b"do not touch"
            f.error = None
            fixture_writeback(f)
            print("PASS writeback fixture: coalescing, idle/observation, ordered overlap, failed barriers/eject, lost receipt")
            print("PASS NFSv3 write wire fixture: offsets, stable commit, create replay, namespace, errors and isolation")
        finally:
            f.shutdown()
            thread.join()


def real_writeback(admin, port, dir_id, prefix, stores, outside_read):
    def replicas(data):
        digest = hashlib.sha256(data).hexdigest()
        for store in stores:
            assert (store / "objects" / digest[:2] / digest).read_bytes() == data

    with controlled_bridge(port, dir_id) as (proc, c, root):
        file = new(c, root, "recovery")
        token = write(c, file, 0, b"FILE-SYNC", stable=2)
        assert token == write(c, file, 9, b"+DATA-SYNC", stable=1)
        stable = b"FILE-SYNC+DATA-SYNC"
        replicas(stable)
        token = write(c, file, len(stable), b"+DIRTY")
        # Park the helper before its idle timer so the network failure is
        # injected after the UNSTABLE reply and before attempting publication.
        proc.send_signal(signal.SIGSTOP)
        try:
            listener = {"host": "127.0.0.1", "port": port}
            response = json_request(admin, "PUT", "/api/listener", 200, {**listener, "enabled": False})
            assert not response["status"]["running"]
        finally:
            proc.send_signal(signal.SIGCONT)
        commit(c, file, status=IO)
        read(c, file, 0, 100, status=IO)
        write(c, file, 0, b"cannot overtake", stable=2, status=IO)
        control(proc, "d", f"drain {errno.EIO}")
        route = prefix + "/files/" + quote(ROOT + "/recovery")
        status, _, body = request(admin, "GET", "/admin/files" + route)
        assert status == 200 and body == stable
        response = json_request(admin, "PUT", "/api/listener", 200, {**listener, "enabled": True})
        assert response["status"]["port"] == port
        assert token == commit(c, file, off=len(stable), count=0)
        durable = stable + b"+DIRTY"
        assert outside_read("recovery") == durable
        replicas(durable)
        control(proc, "r", "resumed")
        crash_token = write(c, file, len(durable), b"+VOLATILE")
        assert crash_token == token
        proc.kill()  # actual crash, not an EOF/draining exit
        assert proc.wait(timeout=5) == -signal.SIGKILL

    with controlled_bridge(port, dir_id) as (proc, c, root):
        commit(c, file, status=STALE)  # old incarnation's handles aren't reused
        file = lookup(c, root, "recovery")
        assert commit(c, file) != crash_token
        read(c, file, 0, 100, data=durable, eof=True)
        token = write(c, file, len(durable), b"+VOLATILE")  # client resends after resolving a fresh handle
        assert commit(c, file) == token
        assert outside_read("recovery") == durable + b"+VOLATILE"
        replicas(durable + b"+VOLATILE")

        # An outside client wins an overlapping overwrite while a range is
        # volatile. The old range must not be applied over that durable write.
        write(c, file, 1, b"stale batch")
        proc.send_signal(signal.SIGSTOP)
        try:
            route = prefix + "/files/" + quote(ROOT + "/recovery")
            status, _, body = request(port, "PATCH", route, b"newer", {"X-OKDisk-Offset": "1"})
            assert status == 200, body
        finally:
            proc.send_signal(signal.SIGCONT)
        commit(c, file, status=IO)
        control(proc, "s", f"stop {errno.EIO}")
        newer = durable[:1] + b"newer" + durable[6:] + b"+VOLATILE"
        assert outside_read("recovery") == newer
        replicas(newer)
    print("PASS real writeback: outage and recovery, crash/resend, external overlap rejected, two-replica bytes")


def real_run(scratch):
    stores = [scratch / "replica-a", scratch / "replica-b"]
    with daemon(scratch) as (proc, admin, _):
        for store in stores:
            store.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = enable_listener(admin)
        dir_id = json_request(port, "POST", "/v1/dirs", 201, {"name": "write-e2e", "replicas": 2})["id"]
        prefix = f"/v1/dirs/{dir_id}"
        json_request(port, "POST", prefix + "/folders", 201, {"path": ROOT})
        status, headers, payload = request(port, "GET", prefix + "/move")
        assert status == 405 and "POST" in headers.get("Allow", ""), ("writable API not installed", status, payload)

        def outside_read(name):
            status, _, payload = request(port, "GET", prefix + "/files/" + quote(ROOT + "/" + name))
            assert status == 200, (name, status, payload)
            return payload

        real_writeback(admin, port, dir_id, prefix, stores, outside_read)
        with probe_listener(port, dir_id, ROOT) as (nfs_port, export), client(nfs_port) as c:
            root = mount_root(c, export)
            file, token = exercise_writes(c, root, nfs_port, outside_read)
            stop(proc)
            write(c, file, 0, b"must not be acknowledged", stable=2, status=IO)
            commit(c, file, status=IO)
        digest = hashlib.sha256(SAVED).hexdigest()
        for store in stores:
            assert (store / "objects" / digest[:2] / digest).read_bytes() == SAVED
        print("PASS real writable NFSv3 RPC through okdiskd and C core on two replicas")

    with daemon(scratch) as (_, admin, _):
        port = enable_listener(admin)
        with probe_listener(port, dir_id, ROOT) as (nfs_port, export), client(nfs_port) as c:
            file = lookup(c, mount_root(c, export), TARGET)
            read(c, file, 0, 1000, data=SAVED, eof=True)
            assert commit(c, file) != token  # verifier rotates on bridge restart
        print("PASS real restart: committed bytes and namespace survive daemon and bridge restart")


if __name__ == "__main__":
    if sys.argv[1:] == ["--real"]:
        with tempfile.TemporaryDirectory(prefix="okdisk-nfs-write-") as root:
            real_run(Path(root).resolve())
    else:
        assert not sys.argv[1:]
        fixture_run()
