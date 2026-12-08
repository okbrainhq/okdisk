"""Finder-style copy at the RPC boundary, with real daemon, core and two stores.

Optional --native uses /bin/cp (macOS fcopyfile), not Finder or Apple Events.
"""
import contextlib
import hashlib
import json
import os
import signal
from pathlib import Path
import sqlite3
import stat
import subprocess
import sys
import tempfile
import time

from test_mount import client, lookup, mount_root, mounted, opaque, probe_listener, read, ready_line, u32, u64
from test_real_mount import HOST, daemon, enable_listener, json_request, request
from test_write_mount import controlled_bridge, move, write

AT = (0, 456789123)
MT = (1600123456, 123456789)
SIDE = bytes.fromhex("0005160700020000") + bytes(range(32))
PAYLOAD = b"hello world\n" * 1024


def field(val):
    return u32(0) if val is None else u32(1, val)


def when(val):
    return u32(0) if val is None else u32(1) if val == "now" else u32(2, *val)


def attrs(mode=None, size=None, at=None, mt=None, uid=None, gid=None):
    return (field(mode) + field(uid) + field(gid) +
            (u32(0) if size is None else u32(1) + u64(size)) + when(at) + when(mt))


def get(c, fh):
    r = c.nfs(1, fh)
    kind, mode, _, uid, gid = [r.u32() for _ in range(5)]
    size = r.u64()
    r.take(32)  # used, specdata, fsid, fileid
    times = tuple((r.u32(), r.u32()) for _ in range(3))
    r.done()
    assert (uid, gid) == (os.geteuid(), os.getegid())
    return kind, mode, size, *times


def create(c, parent, name, mode, *, directory=False, status=0, **kw):
    args = opaque(name) + (b"" if directory else u32(1)) + attrs(mode, **kw)
    r = c.nfs(9 if directory else 8, parent, args, status)
    if status:
        return
    assert r.u32() == 1
    fh = r.opaque()
    assert get(c, fh)[:2] == (2 if directory else 1, mode & 0o700)
    return fh


def setattrs(c, fh, status=0, guard=None, **kw):
    c.nfs(2, fh, attrs(**kw) + (u32(0) if guard is None else u32(1, *guard)), status)


def access(c, fh, expected):
    r = c.nfs(4, fh, u32(63))
    assert r.u32() == 1
    r.take(84)
    assert r.u32() == expected
    r.done()


def cli(scratch, *args):
    run = subprocess.run(["build/okdiskctl", "--state", scratch / "state", *args],
                         check=True, capture_output=True, timeout=30)
    return json.loads(run.stdout)


def seed(scratch, admin):
    stores = [scratch / "replica-a", scratch / "replica-b"]
    for store in stores:
        store.mkdir()
        json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
    port = enable_listener(admin)
    did = json_request(port, "POST", "/v1/dirs", 201, {"name": "metadata", "replicas": 2})["id"]
    return stores, port, did


def core_call(scratch, *args, binary="build/okdiskctl", env=None):
    return subprocess.run([binary, "--state", scratch / "state", *args],
                          capture_output=True, timeout=30, env=env)


def old_engine_guard(scratch, stores):
    old = os.environ.get("OLD_OKDISK_CLI")
    if not old:
        return
    denied = core_call(scratch, "status", binary=old)
    assert denied.returncode and json.loads(denied.stdout)["error"] == "candidate_invalid", denied.stdout
    candidate = scratch / "old-candidate.db"
    rebuilt = core_call(scratch, "rebuild", candidate, *stores, binary=old)
    if rebuilt.returncode == 0:
        refused = core_call(scratch, "promote", candidate, binary=old)
        assert refused.returncode, refused.stdout
    print("PASS old engine refuses schema v3 and cannot promote a truncated metadata history")


def crash_resize(scratch, stores, did, port, prefix, c, fh):
    path = "source tree/nested/crash-copy"
    target = 1600123456123456789
    stage = scratch / "patch-stage"
    stage.mkdir()
    cmd = ("setattrs", did, path, "file", f"-1:-1:{target}", "", "4", "1024", stage)
    before = get(c, fh)
    crashed = core_call(scratch, *cmd, env={**os.environ, "OKDISK_CRASH": "after_commit_store"})
    assert crashed.returncode == 86, (crashed.returncode, crashed.stdout, crashed.stderr)
    old = sorted(len(list((p / "dirs" / did / "commits").glob("*.json"))) for p in stores)
    assert old[1] == old[0] + 1
    assert get(c, fh) == before  # authoritative index still has the entire old pair
    refused = request(port, "POST", prefix + "/attrs", {"path": path, "kind": "file", "attrs": "-1:0:0"})
    assert refused[0] == 503
    cli(scratch, "repair", did)
    assert get(c, fh)[2:5] == (4, AT, MT)
    read(c, fh, 0, 16, data=b"copy", eof=True)
    print("PASS split-publication crash rolls forward data and metadata together")


def metadata_writeback(scratch, port, did, prefix):
    with controlled_bridge(port, did, "") as (proc, c, root):
        fh = create(c, root, "writeback-meta", 0o644)
        head = cli(scratch, "browse", did)["generation"]
        write(c, fh, 0, b"ABCDE", committed=0)
        setattrs(c, fh, size=3, mode=0o444, mt=MT)
        assert cli(scratch, "browse", did)["generation"] == head + 2
        assert get(c, fh)[1:5] == (0o400, 3, (0, 0), MT)
        read(c, fh, 0, 16, data=b"ABC", eof=True)

        fh = create(c, root, "stale-writeback-meta", 0o644)
        write(c, fh, 0, b"dirty", committed=0)
        proc.send_signal(signal.SIGSTOP)
        try:
            body = {"path": "stale-writeback-meta", "kind": "file", "attrs": "493:0:1"}
            json_request(port, "POST", prefix + "/attrs", 200, body)
        finally:
            proc.send_signal(signal.SIGCONT)
        # The pending guarded WRITE now conflicts with a metadata-only
        # revision. Its failed drain must block this subsequent SETATTR.
        setattrs(c, fh, status=5, size=2, mode=0o400, mt=MT)
        entry = next(e for e in cli(scratch, "browse", did)["entries"] if e["name"] == "stale-writeback-meta")
        assert entry["size"] == 0 and entry["attrs"]["mode"] == 0o755
        assert entry["attrs"]["mtime"] == {"seconds": 0, "nanoseconds": 1}
    print("PASS SETATTR drains guarded writes; a metadata-only revision fences stale writeback")


def run_protocol(scratch):
    with daemon(scratch) as (_, admin, _):
        stores, port, did = seed(scratch, admin)
        prefix = f"/v1/dirs/{did}"
        r = request(port, "PUT", prefix + "/files/legacy", b"legacy",
                    {"Content-Type": "application/octet-stream"})
        assert r[0] == 201, r
        with probe_listener(port, did, "") as (nfs_port, export), client(nfs_port) as c:
            root = mount_root(c, export)
            assert get(c, lookup(c, root, "legacy"))[:3] == (1, 0o600, 6)
            read_only = create(c, root, "read-only directory", 0o555, directory=True, mt=MT)
            assert get(c, read_only)[4] == MT
            access(c, read_only, 3)
            create(c, read_only, "blocked", 0o644, status=13)
            outer = create(c, root, "source tree", 0o755, directory=True)
            inner = create(c, outer, "nested", 0o755, directory=True, at=AT, mt=MT)
            ro = create(c, inner, "read-only", 0o444, at=AT, mt=MT)
            assert get(c, ro)[3:5] == (AT, MT)
            assert get(c, inner)[3] == AT and get(c, inner)[4] != MT
            access(c, ro, 1)
            # A read-only CREATE is still writable through the owner's open fd.
            write(c, ro, 0, PAYLOAD)
            assert get(c, ro)[3] == AT and get(c, ro)[4] != MT
            exec_file = create(c, inner, "exec", 0o755)
            side = create(c, inner, "._exec", 0o644)
            zero = create(c, inner, "empty", 0o444, size=0, at=AT, mt=MT)
            assert get(c, zero)[2:5] == (0, AT, MT)
            write(c, side, 0, SIDE)
            write(c, exec_file, 0, b"old")
            access(c, exec_file, 0x2d)
            alt = create(c, inner, "replacement", 0o755)
            write(c, alt, 0, b"new data")
            setattrs(c, alt, at=AT, mt=MT)
            move(c, inner, "replacement", inner, "exec")
            c.nfs(1, exec_file, status=70).done()
            assert get(c, alt)[1:5] == (0o700, 8, AT, MT)
            assert get(c, lookup(c, inner, "exec")) == get(c, alt)

            before = get(c, ro)
            setattrs(c, ro, status=1, size=6, mt=MT, gid=os.getegid() + 1)
            setattrs(c, ro, status=10004, mode=0o4444, size=6, mt=MT)
            setattrs(c, ro, status=10002, size=6, mt=MT, guard=(0, 0))
            assert get(c, ro) == before
            old_gen = cli(scratch, "browse", did)["generation"]
            setattrs(c, ro, size=6, mt=MT, guard=before[5])
            assert cli(scratch, "browse", did)["generation"] == old_gen + 1
            assert get(c, ro)[1:5] == (0o400, 6, AT, MT)
            read(c, ro, 0, 32, data=PAYLOAD[:6], eof=True)
            found = {e["name"]: e for e in cli(scratch, "browse", did, "source tree/nested")["entries"]}
            assert found["read-only"]["attrs"]["mode"] == 0o444
            assert found["exec"]["attrs"]["mode"] == 0o755
            guard = found["read-only"]["generation"]
            for body, status in [({"generation": guard - 1}, 412), ({"size": 1 << 60}, 413),
                                 ({"attrs": "512:0:0"}, 400)]:
                params = {"kind": "file", "path": "source tree/nested/read-only", "size": 4, "attrs": "-1:0:0", **body}
                json_request(port, "POST", prefix + "/attrs", status, params)
            offline = stores[1].with_suffix(".offline")
            stores[1].rename(offline)
            try:
                setattrs(c, ro, status=5, size=4, mt=(1, 0))
            finally:
                offline.rename(stores[1])
            assert get(c, ro)[2:5] == (6, AT, MT)
            # Same-size SETATTR still applies times; use server time for access, epoch for modification.
            setattrs(c, side, size=len(SIDE), at="now", mt=(0, 0))
            assert abs(get(c, side)[3][0] - time.time()) < 15 and get(c, side)[4] == (0, 0)
            crash_file = create(c, inner, "crash-copy", 0o644, at=AT)
            write(c, crash_file, 0, b"copy payload")
            crash_resize(scratch, stores, did, port, prefix, c, crash_file)
            setattrs(c, inner, mode=0o555, at=AT, mt=MT)
            move(c, root, "source tree", root, "copied tree")
            snapshot = {"dir": get(c, inner), **{name: get(c, lookup(c, inner, name))
                         for name in ("read-only", "exec", "._exec", "empty")}}
            assert snapshot["dir"][1:5] == (0o500, 0, AT, MT)
            assert snapshot["read-only"][2:5] == (6, AT, MT)
        metadata_writeback(scratch, port, did, prefix)
    records = [list(sorted((p / "dirs" / did / "commits").glob("*.json"))) for p in stores]
    left, right = ([f.read_bytes() for f in seq] for seq in records)
    assert left == right and any(json.loads(f)["format"] == "okdisk-commit-v2" for f in left)
    for p in stores:
        for data in (PAYLOAD[:6], b"new data", SIDE, b""):
            digest = hashlib.sha256(data).hexdigest()
            assert (p / "objects" / digest[:2] / digest).read_bytes() == data
    old_engine_guard(scratch, stores)
    # Rebuild and promote using only on-store history, not the old catalog/proof cache.
    candidate = scratch / "rebuilt.db"
    cli(scratch, "rebuild", candidate, *stores)
    with sqlite3.connect(candidate) as conn:
        assert conn.execute("select value from meta where key='schema_version'").fetchone() == ("3",)
    cli(scratch, "promote", candidate)
    with daemon(scratch) as (_, admin, _):
        port = enable_listener(admin)
        with probe_listener(port, did, "") as (nfs_port, export), client(nfs_port) as c:
            root = mount_root(c, export)
            inner = lookup(c, lookup(c, root, "copied tree"), "nested")
            assert get(c, inner) == snapshot["dir"]
            for name, data in (("read-only", PAYLOAD[:6]), ("exec", b"new data"), ("._exec", SIDE), ("empty", b"")):
                fh = lookup(c, inner, name)
                assert get(c, fh) == snapshot[name]
                read(c, fh, 0, 128, data=data, eof=True)
    print("PASS two-replica metadata: RPC, atomic resize, replacement, rebuild, restart and cold remount")


@contextlib.contextmanager
def native_mount(port, did, point):
    args = ["build/okdisk-mount", "--host", HOST, "--port", str(port), "--dir", did,
            "--path", "", "--mountpoint", str(point)]
    with subprocess.Popen(args, stdout=subprocess.PIPE, stderr=subprocess.PIPE, text=True) as proc:
        try:
            assert ready_line(proc.stdout, "native mount").strip() == "READY"
            assert mounted(point)
            yield
        finally:
            if proc.poll() is None:
                proc.terminate()
            _, err = proc.communicate(timeout=35)
            assert proc.returncode == 0 and not mounted(point), err


def run_native(scratch):
    source, point = scratch / "source", scratch / "mount"
    point.mkdir(mode=0o700)
    (source / "nested").mkdir(parents=True)
    files = {"read-only": (0o444, PAYLOAD), "exec": (0o755, b"#!/bin/sh\n"),
             "._orphan": (0o644, SIDE), "empty": (0o444, b"")}
    for name, (mode, data) in files.items():
        f = source / "nested" / name
        f.write_bytes(data)
        f.chmod(mode)
        os.utime(f, ns=(1600123456567890000, 1600123456123456000))
    (source / "nested").chmod(0o555)
    os.utime(source / "nested", ns=(1600123456567890000, 1600123456123456000))
    with daemon(scratch) as (_, admin, _):
        _, port, did = seed(scratch, admin)
        with native_mount(port, did, point):
            subprocess.run(["/bin/cp", "-RpX", source, point / "copy"], check=True, timeout=90)
    with daemon(scratch) as (_, admin, _):
        with native_mount(enable_listener(admin), did, point):
            nested = point / "copy" / "nested"
            assert stat.S_IMODE(nested.stat().st_mode) == 0o500
            assert nested.stat().st_mtime_ns == 1600123456123456000
            assert nested.stat().st_atime_ns == 1600123456567890000
            for name, (mode, data) in files.items():
                f = nested / name
                assert stat.S_IMODE(f.stat().st_mode) == (mode & 0o700)
                assert f.stat().st_mtime_ns == 1600123456123456000
                assert f.stat().st_atime_ns == 1600123456567890000
                assert f.read_bytes() == data
    (source / "nested").chmod(0o755)  # let TemporaryDirectory clean up source
    print("PASS native macOS cp/fcopyfile and cold remount")


if __name__ == "__main__":
    assert sys.argv[1:] in ([], ["--native"])
    with tempfile.TemporaryDirectory(prefix="okdisk-nfs-metadata-") as root:
        (run_native if sys.argv[1:] else run_protocol)(Path(root).resolve())
