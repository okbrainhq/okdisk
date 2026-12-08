#!/usr/bin/env python3
"""Benchmark the original and current daemon/core pairs using only private scratch data."""
import argparse
import contextlib
import ctypes
import hashlib
import http.client
import json
import mmap
import os
from pathlib import Path
import socket
import statistics
import subprocess
import sys
import tempfile
import time
import wave


def core(binary, state, *args):
    return json.loads(subprocess.check_output([str(binary), "--state", str(state), *map(str, args)]))


@contextlib.contextmanager
def daemon(service, binary, root, state):
    log, wrapper = root / "io.json", root / "cli"
    wrapper.touch(mode=0o700, exist_ok=False)
    wrapper.write_text(f"#!{sys.executable}\n" + f'''
import json, os, subprocess, sys
args = sys.argv[1:]
p = subprocess.run([{str(binary)!r}, *args], stdout=subprocess.PIPE)
if len(args) >= 6 and args[2] in ('get', 'get-range') and p.returncode == 0:
    report = json.loads(p.stdout)
    if os.path.isfile(args[5]):
        report['staged_bytes'] = os.path.getsize(args[5])
    with open({str(log)!r}, 'w') as f:
        json.dump(report, f)
sys.stdout.buffer.write(p.stdout)
sys.exit(p.returncode)
''')
    with socket.socket() as sock:
        sock.bind(("127.0.0.1", 0))
        port = sock.getsockname()[1]
    cmd = [sys.executable, "-IB", str(service), "--cli", str(wrapper), "--state", str(state),
           "--service-dir", str(root / "service"), "--admin-port", str(port), "--disk-reserve", "0"]
    with subprocess.Popen(cmd, stdout=subprocess.DEVNULL) as proc:
        try:
            deadline = time.monotonic() + 5
            while True:
                try:
                    with socket.create_connection(("127.0.0.1", port), timeout=0.25):
                        break
                except OSError:
                    if proc.poll() is not None or time.monotonic() > deadline:
                        raise RuntimeError("benchmark daemon did not start")
                    time.sleep(0.02)
            yield port, log
        finally:
            proc.terminate()
            try:
                proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()


def make_cold(paths):
    """Evict and check just the scratch fixture's vnode pages, not global caches."""
    libc = ctypes.CDLL(None, use_errno=True)
    libc.mmap.argtypes = [ctypes.c_void_p, ctypes.c_size_t, ctypes.c_int, ctypes.c_int,
                         ctypes.c_int, ctypes.c_longlong]
    libc.mmap.restype = ctypes.c_void_p
    mapping = [ctypes.c_void_p, ctypes.c_size_t]
    libc.msync.argtypes = mapping + [ctypes.c_int]
    libc.mincore.argtypes = mapping + [ctypes.c_void_p]
    libc.munmap.argtypes = mapping
    for path in paths:
        with path.open("rb") as file:
            fd = file.fileno()
            size = os.fstat(fd).st_size
            pages = (ctypes.c_ubyte * ((size + mmap.PAGESIZE - 1) // mmap.PAGESIZE))()
            if sys.platform != "darwin":
                os.posix_fadvise(fd, 0, 0, os.POSIX_FADV_DONTNEED)
            addr = libc.mmap(None, size, mmap.PROT_READ, mmap.MAP_SHARED, fd, 0)
            if addr == ctypes.c_void_p(-1).value:
                raise OSError(ctypes.get_errno(), "mmap")
            try:
                if sys.platform == "darwin" and libc.msync(addr, size, 0x0010 | 0x0002):  # MS_SYNC | MS_INVALIDATE
                    raise OSError(ctypes.get_errno(), "msync invalidate")
                if libc.mincore(addr, size, pages):
                    raise OSError(ctypes.get_errno(), "mincore")
                resident = sum(bool(page & 1) for page in pages)
                if resident:
                    raise RuntimeError(f"{resident}/{len(pages)} pages still cached for {path.name}")
            finally:
                libc.munmap(addr, size)


def request(port, path, span, src, digest, size):
    headers = {"X-OKDisk-Admin": "1"}
    if span is not None:
        start, end = span
        headers["Range"] = f"bytes={start}-{end}"
        with src.open("rb") as file:
            file.seek(start)
            expected = hashlib.sha256(file.read(end - start + 1)).hexdigest()
    else:
        start, end = 0, size - 1
        expected = digest
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=25)
    t = time.monotonic()
    try:
        conn.request("GET", path, headers=headers)
        resp = conn.getresponse()
        header_time = time.monotonic() - t
        assert resp.status == (206 if span is not None else 200), (resp.status, resp.read())
        assert resp.getheader("ETag") == f'"{digest}"'
        if span is not None:
            assert resp.getheader("Content-Range") == f"bytes {start}-{end}/{size}"
        sha = hashlib.sha256()
        n = 0
        while chunk := resp.read(1 << 20):
            sha.update(chunk)
            n += len(chunk)
        transfer_time = time.monotonic() - t
    finally:
        conn.close()
    assert n == end - start + 1 and sha.hexdigest() == expected
    return header_time, transfer_time, n, resp.getheader("X-OKDisk-Range-Verification")


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--cli", type=Path, required=True)
    parser.add_argument("--baseline-cli", type=Path, required=True)
    parser.add_argument("--baseline-service", type=Path, required=True)
    parser.add_argument("--trials", type=int, default=3)
    args = parser.parse_args()
    if args.trials < 1:
        parser.error("--trials must be positive")
    current_service = Path(__file__).resolve().parents[1] / "service" / "okdiskd.py"
    with tempfile.TemporaryDirectory(prefix="okd-range-bench-") as tmp:
        root = Path(tmp).resolve()
        state, store, media = (root / name for name in ("state", "store", "media.wav"))
        store.mkdir()
        # Nonsparse 96 MiB PCM WAVE file with synthetic (non-user) samples.
        with wave.open(str(media), "wb") as wav:
            wav.setparams((2, 2, 48000, 0, "NONE", "not compressed"))
            for _ in range(96):
                wav.writeframesraw(os.urandom(1 << 20))
        cli = args.cli.resolve()
        core(cli, state, "register", store)
        d = core(cli, state, "mkdir", "bench", "1")["id"]
        pub = core(cli, state, "put", d, media.name, media)
        size, digest = pub["size"], pub["sha256"]
        obj = store / "objects" / digest[:2] / digest
        tree, = state.glob(f"range-v1/*/{digest[:2]}/{digest}.tree")
        print(f"file={size} bytes, allocated={obj.stat().st_blocks * 512} bytes, trials={args.trials}")
        eviction = "msync(MS_SYNC | MS_INVALIDATE)" if sys.platform == "darwin" else "POSIX_FADV_DONTNEED"
        print(f"OS file-cache eviction: {eviction} + mincore (object and index only; metadata may be warm)")
        print("version request   headers_ms   complete_ms   object_read   index_read   staged   stage_verify   sent  mode")
        path = f"/admin/files/v1/dirs/{d}/files/{media.name}"
        spans = (("header", (0, 4095)), ("tail", (size - 4096, size - 1)), ("full", None))
        for label, binary, service in (("baseline", args.baseline_cli.resolve(), args.baseline_service.resolve()),
                                       ("new", cli, current_service)):
            for what, span in spans:
                work = root / f"{label}-{what}"
                work.mkdir()
                timings = []
                with daemon(service, binary, work, state) as (port, log):
                    for _ in range(args.trials):
                        make_cold((obj, tree, tree.with_suffix(".root")))
                        log.unlink(missing_ok=True)
                        first, elapsed, sent, mode = request(port, path, span, media, digest, size)
                        result = json.loads(log.read_text())
                        stage = result["staged_bytes"]
                        # Baseline makes exactly one full pass for this healthy single replica.
                        read = result.get("object_bytes_read", size)
                        index = result.get("range_index_bytes_read", 0)
                        assert stage == (sent if label == "new" and span is not None else size)
                        if label == "new":
                            assert result["object_bytes_read"] == (size if span is None else
                                min(size, (span[1] // 65536 + 1) * 65536) - (span[0] // 65536) * 65536)
                            assert mode == ("blocks-v1" if span is not None else None)
                        timings.append((first * 1000, elapsed * 1000))
                    ttfh, total = map(statistics.median, zip(*timings))
                    print(f"{label:8} {what:7} {ttfh:10.2f} {total:13.2f} {read:13} {index:12} "
                          f"{stage:9} {stage:14} {sent:9}  {mode or '-'}", flush=True)


if __name__ == "__main__":
    main()
