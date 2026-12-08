"""Same-Mac NFSv3 copy-out and cache checks, with two real replicas; no VFS attach.

Run from repo root: python3 client/mount/test_readcache.py [--before BASELINE_PROBE]
"""
import argparse
from concurrent.futures import ThreadPoolExecutor
import contextlib
import hashlib
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
import json
from pathlib import Path
import subprocess
import tempfile
import threading
import time
from urllib.parse import quote

from test_mount import client, file_attrs, getattr_file, lookup, mount_root, read, readdir, ready_line, u32, u64
from test_real_mount import HOST, daemon, enable_listener, json_request, request, stop, upstream_gets
from test_write_mount import move, write

MIB = 1024 * 1024
BLOCK = 64 * 1024


@contextlib.contextmanager
def probe(binary, port, directory):
    with subprocess.Popen([binary, str(port), directory, ""], stdin=subprocess.PIPE,
                          stdout=subprocess.PIPE, text=True) as proc:
        try:
            nfs_port, export = ready_line(proc.stdout, "mount probe").split()
            yield int(nfs_port), export
        finally:
            proc.stdin.close()
            try:
                proc.wait(timeout=12)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait(timeout=5)
                raise
        assert proc.returncode == 0


def copy_out(binary, port, directory, name, data, log, prefix, dest, baseline):
    with probe(binary, port, directory) as (nfs, export), client(nfs) as c:
        mark = len(log.read_text())
        root = mount_root(c, export)
        readdir(c, root, 4096)
        file = lookup(c, root, name)
        getattr_file(c, file)
        gets = upstream_gets(log, prefix, mark)
        assert len(gets) == 4 and all("/browse?" in url for url, _ in gets), gets
        mark = len(log.read_text())
        start = time.perf_counter()
        with dest.open("wb") as out:
            for off in range(0, len(data), BLOCK):
                rep = c.nfs(6, file, u64(off) + u32(BLOCK))
                assert rep.u32() == 1 and file_attrs(rep)[0] == len(data)
                assert rep.u32() == BLOCK and rep.u32() == (off + BLOCK == len(data))
                out.write(rep.opaque())
                rep.done()
        elapsed = time.perf_counter() - start
        assert dest.read_bytes() == data
        gets = upstream_gets(log, prefix, mark)
        browses = sum("/browse?" in url for url, _ in gets)
        files = sum("/files/" in url for url, _ in gets)
        assert browses == len(data) // BLOCK and files == (browses if baseline else 1), gets
        print(f"{name} {'before' if baseline else 'after'}: {elapsed:.3f}s, "
              f"{files} file GETs + {browses} browse GETs", flush=True)


class FaultHandler(BaseHTTPRequestHandler):
    """Normally forwards to the real service; perturb only the selected response."""
    def log_message(self, *_):
        pass

    def do_GET(self):
        span = self.headers.get("Range")
        is_file = "/files/" in self.path
        if is_file:
            self.server.spans.append(span)
        mode = self.server.mode
        if (mode == "file-down" and is_file) or (mode == "browse-down" and not is_file):
            code, headers, body = 503, {}, b"down"
        else:
            code, headers, body = request(self.server.upstream, "GET", self.path,
                                          headers={"Range": span} if span else None)
            headers = dict(headers.items())
            if not is_file and mode == "unproven":
                obj = json.loads(body)
                obj.update(latest_unknown=True, head_proven=False, entries=[])
                body = json.dumps(obj).encode()
                headers["Content-Length"] = str(len(body))
            if is_file and code == 206:
                if mode == "body":
                    body = bytes([body[0] ^ 1]) + body[1:]
                if mode == "generation":
                    headers["X-OKDisk-Generation"] = str(int(headers["X-OKDisk-Generation"]) + 1)
                if mode == "missing-generation":
                    del headers["X-OKDisk-Generation"]
                if mode == "unknown-download":
                    headers["X-OKDisk-Latest-Unknown"] = "1"
                if mode == "short":
                    body = body[:-1]  # Keep the advertised, correct length.
        self.send_response(code)
        for key, value in headers.items():
            if key.lower() not in {"server", "date", "connection"}:
                self.send_header(key, value)
        self.end_headers()
        try:
            self.wfile.write(body)
        except (BrokenPipeError, ConnectionResetError):
            pass  # The bridge rejects malformed headers without consuming the body.


@contextlib.contextmanager
def fault_proxy(port):
    with ThreadingHTTPServer((HOST, 0), FaultHandler) as server:
        server.upstream, server.mode, server.spans = port, "", []
        thread = threading.Thread(target=server.serve_forever)
        thread.start()
        try:
            yield server
        finally:
            server.shutdown()
            thread.join()


def checks(binary, port, directory, put, data, sixteen, large, bad, proc, log, prefix):
    with fault_proxy(port) as proxy, probe(binary, proxy.server_port, directory) as (nfs, export):
        with client(nfs) as c:
            root = mount_root(c, export)
            file = lookup(c, root, "4MiB")
            for mode in ("body", "generation", "missing-generation", "unknown-download", "short", "file-down"):
                proxy.mode = mode
                mark = len(proxy.spans)
                read(c, file, 0, BLOCK, status=5)
                assert len(proxy.spans) == mark + 1, proxy.spans[mark:]
            proxy.mode = ""
            mark = len(proxy.spans)
            # Two sockets contend for a cold fill; the second must use the ready object.
            barrier = threading.Barrier(2, timeout=5)

            def race():
                with client(nfs) as other:
                    barrier.wait()
                    read(other, file, 0, BLOCK, data=data[:BLOCK])

            with ThreadPoolExecutor(2) as workers:
                futures = [workers.submit(race) for _ in range(2)]
                for future in futures:
                    future.result()
            assert proxy.spans[mark:] == [f"bytes=0-{len(data)-1}"]

            for mode in ("unproven", "browse-down"):
                proxy.mode = mode
                mark = len(proxy.spans)
                read(c, file, BLOCK, BLOCK, status=5)
                assert len(proxy.spans) == mark
                proxy.mode = ""
                read(c, file, 0, BLOCK, data=data[:BLOCK])
                assert len(proxy.spans) == mark + 1

            # Changing only generation (the digest/size still agree) forces a refill.
            generation_before = getattr_file(c, file)
            put("4MiB", pack("different", len(data)))
            put("4MiB", data)
            assert getattr_file(c, file) != generation_before
            mark = len(proxy.spans)
            read(c, file, 0, BLOCK, data=data[:BLOCK])
            assert len(proxy.spans) == mark + 1
            # Same-size replacement, then a WRITE and a rename round trip via the direct bridge.
            replacement = pack("replacement", len(data))
            put("4MiB", replacement)
            read(c, file, 0, BLOCK, data=replacement[:BLOCK])
            with probe(binary, port, directory) as (direct, direct_export), client(direct) as rpc:
                dr = mount_root(rpc, direct_export)
                df = lookup(rpc, dr, "4MiB")
                read(rpc, df, 0, BLOCK, data=replacement[:BLOCK])
                write(rpc, df, 0, b"x")
                replacement = b"x" + replacement[1:]
                read(rpc, df, 0, BLOCK, data=replacement[:BLOCK])
                move(rpc, dr, "4MiB", dr, "moved")
                move(rpc, dr, "moved", dr, "4MiB")
                mark = len(log.read_text())
                read(rpc, df, 0, BLOCK, data=replacement[:BLOCK])
                assert sum("/files/" in url for url, _ in upstream_gets(log, prefix, mark)) == 1

            huge = lookup(c, root, "large")
            mark = len(proxy.spans)
            for off in (len(large) - 1, 101):
                read(c, huge, off, 1, data=large[off : off + 1], eof=off + 1 == len(large))
            for off in range(0, len(large), BLOCK):
                read(c, huge, off, BLOCK, data=large[off : off + BLOCK], eof=off + BLOCK == len(large))
            assert proxy.spans[mark:] == [f"bytes={len(large)-1}-{len(large)-1}", "bytes=101-101"] + [
                f"bytes={off}-{min(off + 4*MIB, len(large))-1}" for off in range(0, len(large), 4*MIB)]

            f16 = lookup(c, root, "16MiB")
            second = lookup(c, root, "16MiB-b")
            read(c, f16, 0, BLOCK, data=sixteen[:BLOCK])
            read(c, second, 0, BLOCK, data=sixteen[:BLOCK])
            mark = len(proxy.spans)
            read(c, f16, BLOCK, BLOCK, data=sixteen[BLOCK : 2*BLOCK])
            read(c, file, 0, BLOCK, data=replacement[:BLOCK])
            assert proxy.spans[mark:] == [f"bytes=0-{len(data)-1}"]  # LRU freed older paths.

            broken = lookup(c, root, "corrupt")
            read(c, broken, 0, BLOCK, status=5)
            put("corrupt", bad)  # Restore on new digest via a genuinely different payload.
            read(c, broken, 0, BLOCK, data=bad[:BLOCK])
            print("PASS cache: concurrent cold fill, body/length/version/errors, replacement, WRITE/RENAME, "
                  "large windows/exact random reads, LRU, two corrupt replicas", flush=True)

            with probe(binary, port, directory) as (direct, direct_export), client(direct) as rpc:
                dr = mount_root(rpc, direct_export)
                df = lookup(rpc, dr, "4MiB")
                read(rpc, df, 0, BLOCK, data=replacement[:BLOCK])
                stop(proc)
                read(rpc, df, BLOCK, BLOCK, status=5)
                readdir(rpc, dr, 4096, status=5)
            print("PASS warm read after real daemon shutdown: NFS3ERR_IO, no stale bytes", flush=True)


def pack(label, size):
    return hashlib.shake_256(label.encode()).digest(size)


def run(root, args):
    with daemon(root) as (proc, admin, log):
        stores = [root / "replica-a", root / "replica-b"]
        for store in stores:
            store.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = enable_listener(admin)
        directory = json_request(port, "POST", "/v1/dirs", 201, {"name": "read-cache", "replicas": 2})["id"]
        prefix = "/v1/dirs/" + directory

        def put(name, data):
            code, _, response = request(port, "PUT", prefix + "/files/" + quote(name), data)
            assert code in (200, 201), (code, response)
            sha = hashlib.sha256(data).hexdigest()
            paths = [store / "objects" / sha[:2] / sha for store in stores]
            assert all(path.read_bytes() == data for path in paths), paths
            return paths

        data, sixteen = pack("four", 4*MIB), pack("sixteen", 16*MIB)
        for name, payload in [("4MiB", data), ("16MiB", sixteen)]:
            put(name, payload)
            if args.before:
                copy_out(args.before, port, directory, name, payload, log, prefix, root / "copy", True)
            copy_out(args.probe, port, directory, name, payload, log, prefix, root / "copy", False)

        put("16MiB-b", sixteen)
        large = pack("large", 17*MIB)
        put("large", large)
        broken = pack("to corrupt", MIB)
        for path in put("corrupt", broken):
            path.chmod(0o600)
            with path.open("r+b") as f:
                f.write(bytes([broken[0] ^ 1]))  # Keep the exact on-disk size on both stores.
        checks(args.probe, port, directory, put, data, sixteen, large, pack("fixed", MIB), proc, log, prefix)


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--before", help="path to the pre-cache probe for comparison")
    parser.add_argument("--probe", default="build/okdisk-mount-probe")
    args = parser.parse_args()
    with tempfile.TemporaryDirectory(prefix="okdisk-readcache-") as tmp:
        run(Path(tmp).resolve(), args)
