"""No VFS or stand-in upstream: ONC RPC -> probe -> okdiskd -> C core."""
import contextlib
import hashlib
import http.client
import json
from pathlib import Path
import re
import socket
import subprocess
import sys
import tempfile
from urllib.parse import quote

from test_mount import client, getattr_file, lookup, mount_root, probe_listener, read, ready_line, readdir

HOST = "127.0.0.1"
ROOT = "mount & space"
NESTED = "nested # %"
SPECIAL = "cafe\u0301 + ? # %.bin"
# Distinct blocks so wrong offsets (even if block-aligned) don't compare equal.
LARGE = b"".join(hashlib.sha256(i.to_bytes(4, "big")).digest() for i in range(7200))
BEFORE, AFTER = b"old file data\n", b"new file data\n"


def request(port, method, path, body=None, headers=None):
    headers = dict(headers or {})
    if path.startswith("/api/"):
        headers["X-OKDisk-Admin"] = "1"
    if isinstance(body, dict):
        body = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    conn = http.client.HTTPConnection(HOST, port, timeout=15)
    try:
        conn.request(method, path, body=body, headers=headers)
        resp = conn.getresponse()
        return resp.status, resp.headers, resp.read()
    finally:
        conn.close()


def json_request(port, method, path, expected, body=None):
    status, _, payload = request(port, method, path, body)
    assert status == expected, (method, path, status, payload)
    return json.loads(payload)


def enable_listener(admin):
    for _ in range(5):  # The admin API requires a nonzero port; retry a bind collision.
        with socket.socket() as sock:
            sock.bind((HOST, 0))
            port = sock.getsockname()[1]
        status, _, data = request(admin, "PUT", "/api/listener",
                                  {"enabled": True, "host": HOST, "port": port})
        result = json.loads(data)
        if status == 200:
            assert result["status"]["running"]
            return result["status"]["port"]
        assert result.get("error") == "bind_failed", (status, data)
    raise AssertionError("could not bind scratch user API")


def stop(proc):
    if proc.poll() is None:
        proc.terminate()
        try:
            proc.wait(timeout=10)
        except subprocess.TimeoutExpired:
            proc.kill()
            proc.wait(timeout=5)
            raise


@contextlib.contextmanager
def daemon(root, cli="build/okdiskctl", *, disk_reserve=0):
    log_path = root / "okdiskd.log"
    with log_path.open("wb") as log:
        args = [sys.executable, "-I", "linux/service/okdiskd.py", "--admin-port", "0",
                "--cli", str(Path(cli).resolve()), "--state", str(root / "state"),
                "--service-dir", str(root / "service"), "--shutdown-grace", "3",
                "--cli-timeout", "10", "--disk-reserve", str(disk_reserve), "--log-level", "INFO"]
        with subprocess.Popen(args, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                              stderr=log, text=True) as proc:
            try:
                try:
                    line = ready_line(proc.stdout, "okdiskd").strip()
                    match = re.fullmatch(r"okdiskd: admin site http://127\.0\.0\.1:(\d+)/", line)
                    assert match, line
                    yield proc, int(match[1]), log_path
                finally:
                    stop(proc)
                assert proc.returncode == 0, proc.returncode
            except Exception:
                print(log_path.read_text(), file=sys.stderr, end="")
                raise


def upstream_gets(log_path, prefix, start=0):
    # BaseHandler writes its access log before sending the response, so once the
    # bridge returns the RPC result there is no polling or timing guess needed.
    log = log_path.read_text()[start:]
    return [row for row in re.findall(r'"GET (\S+) HTTP/\d\.\d" (\d{3}) ', log)
            if row[0].startswith(prefix + "/")]


def exercise(root):
    with daemon(root) as (proc, admin, log):
        stores = [root / "store-a", root / "store-b"]
        for store in stores:
            store.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = enable_listener(admin)
        directory = json_request(port, "POST", "/v1/dirs", 201, {"name": "mount-e2e", "replicas": 2})
        dir_id = directory["id"]
        prefix = "/v1/dirs/" + dir_id
        dirs = json_request(port, "GET", "/v1/dirs", 200)["dirs"]
        assert [(d["id"], d["replicas"]) for d in dirs] == [(dir_id, 2)], dirs

        def file_url(path):
            return f"{prefix}/files/{quote(ROOT + '/' + path)}"

        def put(path, data):
            status, _, body = request(port, "PUT", file_url(path), data)
            assert status in (200, 201), (path, status, body)

        deep_path = f"{NESTED}/{SPECIAL}"
        deep = b"nested payload"
        put("mutable.txt", BEFORE)
        put("empty", b"")
        put("blocks.bin", LARGE)
        put(deep_path, deep)

        with probe_listener(port, dir_id, ROOT) as (nfs_port, export), client(nfs_port) as c:
            mark = len(log.read_text())
            fh = mount_root(c, export)
            names, _, _, eof = readdir(c, fh, 4096)
            assert names == [".", "..", "blocks.bin", "empty", "mutable.txt", NESTED] and eof, names
            child = lookup(c, fh, NESTED)
            names, _, _, eof = readdir(c, child, 4096)
            assert names == [".", "..", SPECIAL] and eof, names
            special = lookup(c, child, SPECIAL)
            empty = lookup(c, fh, "empty")
            blocks = lookup(c, fh, "blocks.bin")
            mutable = lookup(c, fh, "mutable.txt")
            gets = upstream_gets(log, prefix, mark)
            assert len(gets) == 10 and all(path.startswith(prefix + "/browse?") and code == "200"
                                          for path, code in gets), gets
            print("PASS real ls/LOOKUP: 10 browse requests, zero file GETs", flush=True)

            mark = len(log.read_text())
            read(c, empty, 0, 1024, eof=True)
            read(c, blocks, len(LARGE), 1024, eof=True)
            gets = upstream_gets(log, prefix, mark)
            assert len(gets) == 2 and all(path.startswith(prefix + "/browse?") for path, _ in gets), gets

            old_attrs = read(c, mutable, 0, 1024, data=BEFORE, eof=True)
            assert getattr_file(c, mutable) == old_attrs
            assert len(BEFORE) == len(AFTER)
            put("mutable.txt", AFTER)
            assert lookup(c, fh, "mutable.txt") == mutable
            new_attrs = read(c, mutable, 0, 1024, data=AFTER, eof=True)
            assert new_attrs[0] == old_attrs[0] == len(AFTER), (old_attrs, new_attrs)
            assert new_attrs[1] != old_attrs[1], (old_attrs, new_attrs)
            assert getattr_file(c, mutable) == new_attrs
            # Every file must actually have a payload on each store; a replica count
            # in the API alone doesn't prove the fixture made both copies.
            for store in stores:
                for data in (AFTER, b"", LARGE, deep):
                    digest = hashlib.sha256(data).hexdigest()
                    assert (store / "objects" / digest[:2] / digest).read_bytes() == data
            print("PASS real replacement: same handle and size, new bytes and mtime, both replicas verified")


            read(c, special, 0, 1024, data=deep, eof=True)
            try:
                read(c, special, 2, 5, data=deep[2:7])

                # Start at the end, then go back and jump across the 64 KiB boundary.
                mark = len(log.read_text())
                read(c, blocks, len(LARGE) - 37, 4096, data=LARGE[-37:], eof=True)
                read(c, blocks, 0, 100_000, data=LARGE[:65_536])
                read(c, blocks, 65_519, 4097, data=LARGE[65_519:69_616])
                read(c, blocks, 197_001, 400, data=LARGE[197_001:197_401])
                gets = upstream_gets(log, prefix, mark)
                ranged = [row for row in gets if row[0].startswith(prefix + "/files/")]
                assert ranged == [(file_url("blocks.bin"), "206")] * 4, gets
                status, headers, body = request(port, "GET", file_url("blocks.bin"),
                                                headers={"Range": "bytes=65519-69615"})
                assert status == 206 and body == LARGE[65_519:69_616], (status, len(body))
                assert headers["Content-Range"] == f"bytes 65519-69615/{len(LARGE)}", headers
                assert headers["Content-Length"] == "4097", headers
                assert headers["X-Content-SHA256"] == hashlib.sha256(LARGE).hexdigest(), headers
                print("PASS real READ: nested special path, empty/EOF, four out-of-order 206 reads and whole-object digest")
            finally:
                stop(proc)
                assert proc.returncode == 0, proc.returncode
                # The probe is still running. A repeated READ must not return previous bytes.
                read(c, mutable, 0, 1024, status=5)
                readdir(c, fh, 4096, status=5)
                print("PASS real outage: READ and READDIR returned NFS3ERR_IO, no stale bytes")


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="okdisk-mount-e2e-") as scratch:
        exercise(Path(scratch).resolve())
