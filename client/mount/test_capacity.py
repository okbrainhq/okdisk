"""Capacity over NFSv3, using a scratch two-replica catalog or a wire fixture. No VFS."""
import hashlib
import json
import os
from pathlib import Path
import sys
import tempfile
import threading
from unittest.mock import patch

from test_mount import DIR, PREFIX, ROOT, Fixture, Handler, client, mount_root, opaque, probe_listener
from test_real_mount import daemon, enable_listener, json_request, request, stop, upstream_gets
from test_write_mount import commit, new, write

FIELDS = ("total_bytes", "free_bytes", "available_bytes", "total_files", "free_files", "available_files")
ZERO = (0,) * 6


def fsstat(c, fh, status=0, attrs=True):
    rep = c.nfs(18, fh, status=status)
    assert rep.u32() == attrs
    attr = rep.take(84) if attrs else None
    counts = tuple(rep.u64() for _ in FIELDS) if not status else None
    if not status:
        assert rep.u32() == 0  # no invariance interval promised
    rep.done()
    return counts, attr


def api(port, prefix):
    headers = {"X-OKDisk-Admin": "1"} if prefix.startswith("/admin/") else {}
    status, _, body = request(port, "GET", prefix + "/capacity", headers=headers)
    assert status == 200, (status, body)
    r = json.loads(body)
    assert set(r) == set(FIELDS), r
    assert all(type(v) is int and 0 <= v < 1 << 63 for v in r.values()), r
    assert r["available_bytes"] <= r["free_bytes"] <= r["total_bytes"], r
    assert r["available_files"] <= r["free_files"] <= r["total_files"], r
    return tuple(r[k] for k in FIELDS)


def mock_wire():
    original = Handler.do_GET

    def get(self):
        if self.path == PREFIX + "/capacity":
            status, body = self.server.capacity_reply
            return self.respond(status, json.dumps(body).encode())
        return original(self)

    with patch.object(Handler, "do_GET", get), Fixture() as http:
        thread = threading.Thread(target=http.serve_forever, daemon=True)
        thread.start()
        try:
            with probe_listener(http.server_port, DIR, ROOT) as (port, export), client(port) as c:
                fh = mount_root(c, export)
                high = ((1 << 63) - 1, (1 << 57) + 13, 0, 100, 14, 0)
                http.capacity_reply = 200, dict(zip(FIELDS, high))
                assert fsstat(c, fh)[0] == high  # large counts must survive JSON and XDR exactly
                for v in (-1, True, "1", 0.5, 1 << 63, 1 << 64):
                    http.capacity_reply = 200, dict(zip(FIELDS, high)) | {"total_bytes": v}
                    fsstat(c, fh, status=5)
                for bad in ({}, dict(zip(FIELDS, (4, 3, 5, 1, 0, 0)))):
                    http.capacity_reply = 200, bad
                    fsstat(c, fh, status=5)
                for status in (404, 405, 501):
                    http.capacity_reply = status, {"error": "not_found"}
                    assert fsstat(c, fh)[0] == ZERO
                http.capacity_reply = 404, {"error": "dir_not_found"}
                fsstat(c, fh, status=70)
                http.capacity_reply = 503, {"error": "busy"}
                fsstat(c, fh, status=5)
                fsstat(c, fh[:-1] + bytes([fh[-1] ^ 1]), status=70, attrs=False)
                c.call(100003, 18, opaque(fh) + b"junk", accepted=4).done()
        finally:
            http.shutdown()
            thread.join()
    print("PASS FSSTAT wire: exact 64-bit counters, zero free, legacy, malformed, stale and unavailable")


def real(root):
    reserve = 64 << 20
    with daemon(root, disk_reserve=reserve) as (proc, admin, log):
        stores = [root / "store-a", root / "store-b"]
        for store in stores:
            store.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = enable_listener(admin)
        r2 = json_request(port, "POST", "/v1/dirs", 201, {"name": "two replicas", "replicas": 2})
        r1 = json_request(port, "POST", "/v1/dirs", 201, {"name": "one replica", "replicas": 1})
        p2, p1 = ["/v1/dirs/" + d["id"] for d in (r2, r1)]
        stage = root / "service/tmp/uploads"
        assert len({p.stat().st_dev for p in [*stores, stage]}) == 1, "expected shared scratch filesystem"
        empty = api(port, p2)
        v = os.statvfs(str(stores[0]))
        unit = v.f_frsize or v.f_bsize
        assert empty[0] == v.f_blocks * unit // 2, (empty, v)
        one = api(port, p1)
        assert one[0] == v.f_blocks * unit and 0 < empty[2] <= empty[1], (empty, one)
        assert 0 < empty[5] <= empty[4] and 0 < one[2] <= one[1], (empty, one)
        _, headers, _ = request(port, "GET", p2 + "/capacity")
        assert headers["Cache-Control"] == "no-store"
        json_request(port, "GET", p2 + "/capacity?path=other", 400)
        json_request(port, "DELETE", p2 + "/capacity", 405)
        json_request(port, "GET", "/v1/dirs/" + "f" * 32 + "/capacity", 404)
        assert api(admin, "/admin/files" + p2)[0] == empty[0]
        json_request(port, "POST", p2 + "/folders", 201, {"path": ROOT})

        with probe_listener(port, r2["id"], ROOT) as (nfs, export), client(nfs) as c:
            fh = mount_root(c, export)
            file = new(c, fh, "replicated.txt")
            payload = b"Capacity fixture: two real objects for one NFS write.\n"
            verifier = write(c, file, 0, payload)
            assert commit(c, file) == verifier  # Replica bytes are only promised after COMMIT.
            sha = hashlib.sha256(payload).hexdigest()
            for store in stores:
                assert (store / "objects" / sha[:2] / sha).read_bytes() == payload
            # Force proof replay through a capacity read; it must not rewrite the proof cache.
            cache = root / "state/proof" / r2["id"]
            cache.unlink()
            db = root / "state/okdisk.db"
            before = db.stat().st_mtime_ns
            mark = len(log.read_text())
            with client(nfs, 0) as boot:
                cap, rootattr = fsstat(boot, fh)
                attr = boot.nfs(1, fh)
                assert rootattr == attr.take(84)
                attr.done()
                for op, tail in ((19, 48), (20, 24)):
                    meta = boot.nfs(op, fh)
                    assert meta.u32() == 1 and meta.take(84) == rootattr
                    meta.take(tail)
                    meta.done()
                if os.geteuid() != 0:
                    boot.call(100003, 18, opaque(file), accepted=None)
            assert upstream_gets(log, p2, mark) == [(p2 + "/capacity", "200")]
            assert not cache.exists() and before == db.stat().st_mtime_ns
            assert cap[0] == empty[0] and cap[2] > 0 and cap[5] > 0, cap
            fcap, fattr = fsstat(c, file)
            assert fcap[0] == cap[0] and fattr[:4] == b"\0\0\0\1" and fcap[2] > 0, fcap

            # A real inaccessible staging path and a real missing assigned replica.
            stage.chmod(0o500)
            try:
                if os.geteuid() != 0:
                    unavailable, _ = fsstat(c, fh)
                    assert unavailable[0] == cap[0] and unavailable[2] == unavailable[5] == 0, unavailable
            finally:
                stage.chmod(0o700)
            detached = next(s for s in stores if not (s / "dirs" / r1["id"]).exists())
            hidden = root / "detached"
            detached.rename(hidden)
            try:
                assert fsstat(c, fh)[0] == ZERO
                assert api(port, p2) == ZERO
                assert api(port, p1)[2] > 0, "an unrelated directory must not depend on the missing store"
            finally:
                hidden.rename(detached)
            assert fsstat(c, fh)[0][2] > 0, "restoration should be visible without waiting for a cache"
            json_request(port, "DELETE", p2, 200)
            json_request(port, "GET", p2 + "/capacity", 404)
            fsstat(c, fh, status=70)
            stop(proc)
            fsstat(c, fh, status=5)
    print("PASS real two-store FSSTAT: correct scope, shared disk, root bootstrap, write, loss, recovery and stale export")


if __name__ == "__main__":
    if sys.argv[1:] == ["--real"]:
        with tempfile.TemporaryDirectory(prefix="okdisk-capacity-e2e-") as scratch:
            real(Path(scratch).resolve())
    else:
        assert not sys.argv[1:]
        mock_wire()
