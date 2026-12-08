#!/usr/bin/env python3
"""Benchmark verified writable DAV over loopback on disposable two-replica fixtures."""

from contextlib import closing, contextmanager
import hashlib
import json
import os
from pathlib import Path
import platform
from statistics import median
import subprocess
import sys
from tempfile import TemporaryDirectory
import time

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tests"))
from native_dav_fixture import (  # noqa: E402
    CROSS_END, CROSS_START, DIR, FOLDER_URL, HOST, MEDIA_URL, MIB, ROOT,
    Fixture, backends, check, common_args, connection, expect, free_ports,
    listing, propfind, request, target, verify_range,
)

WRITES = ("put-create", "put-replace", "finder-save")
WRITE_FOLDER = "Write bench"
BATCH = 32  # At most 65 requests/connection (native closes at 100).


@contextmanager
def writable_server(fixture, backend, native):
    # The shared read-only launcher deliberately does not expose writable mode.
    scratch = fixture.root / "tmp"
    scratch.mkdir()
    env = {**os.environ, "TMPDIR": str(scratch)}
    if backend == "python":
        # Pin legacy daemons too; current daemons use the saved engine below.
        env["OKDISK_DAV_BACKEND"] = "python"
        port, = free_ports(1)
        service = fixture.root / "service"
        service.mkdir(mode=0o700)
        (service / ".okdisk-service").write_text("okdiskd service directory\n", encoding="utf-8")
        (service / "service.json").write_text(json.dumps({
            "version": 2, "user_listener": {"enabled": False},
            "share": {"enabled": True, "host": HOST, "port": port, "writable": True, "backend": "python"},
        }), encoding="utf-8")
        cmd = [sys.executable, "-IB", str(ROOT / "linux/service/okdiskd.py"),
               "--state", str(fixture.state), "--cli", str(fixture.cli),
               "--service-dir", str(service), "--admin-port", "0", "--cli-timeout", "30"]
    else:
        port, = free_ports(1)
        cmd = [str(native.resolve()), "--state", str(fixture.state), "--host", HOST,
               "--port", str(port), "--writable"]
    log = fixture.root / "server.log"
    with log.open("wb") as output, subprocess.Popen(
        cmd, cwd=fixture.root, env=env,
        stdin=subprocess.DEVNULL, stdout=output, stderr=subprocess.STDOUT,
    ) as proc:
        try:
            deadline = time.monotonic() + 10
            while True:
                try:
                    with closing(connection(port, timeout=0.5)) as conn:
                        probe = expect(request(conn, "OPTIONS", "/"), 200, 204)
                        check(probe.header("DAV") and proc.poll() is None, "DAV not ready")
                    break
                except OSError as exc:
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError(f"{backend} did not start: {cmd}") from exc
                    time.sleep(0.05)
            yield port
        except Exception:
            with log.open("rb") as reader:
                reader.seek(max(0, log.stat().st_size - 6000))
                print(reader.read().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


def payload(case, index):
    # Different bytes on every write, but identical inputs across backends.
    return hashlib.shake_256(f"okdisk-dav-write-v1:{case}:{index}".encode()).digest(MIB)


def filename(case, index):
    return f"{case}-{index:04d}.bin"


def prepare(fixture, count):
    fixture.core("folder-create", fixture.dir_id, WRITE_FOLDER)
    seed = fixture.root / "old.bin"
    seed.write_bytes(payload("seed", 0))
    for case in WRITES[1:]:
        for index in range(count):
            fixture.core("put", fixture.dir_id, f"{WRITE_FOLDER}/{filename(case, index)}", seed)


def write_sample(conn, port, case, index):
    name = filename(case, index)
    dest = target(DIR, WRITE_FOLDER, name)
    body = payload(case, index)
    if case != "finder-save":
        reply = request(conn, "PUT", dest, body)
        expect(reply, 201 if case == "put-create" else 204)
        return reply.total_ms
    temp = target(DIR, WRITE_FOLDER, f".{name} temporary")
    headers = {"Destination": f"http://{HOST}:{port}{dest}", "Overwrite": "T"}
    started = time.perf_counter_ns()
    put = request(conn, "PUT", temp, body)
    check(conn.sock is not None, "server closed connection between Finder requests")
    move = request(conn, "MOVE", temp, b"", headers)
    elapsed = (time.perf_counter_ns() - started) / 1e6
    expect(put, 201)
    expect(move, 204)
    return elapsed


def measure(port, count, warmups, sample):
    times = []
    for start in range(0, count, BATCH):
        with closing(connection(port)) as conn:
            # Open and prime this connection outside the timer; detect silent reconnects.
            probe = expect(request(conn, "OPTIONS", "/"), 200, 204)
            sock = conn.sock
            check(probe.response.version == 11 and sock is not None, "need persistent HTTP/1.1")
            for index in range(start, min(start + BATCH, count)):
                elapsed = sample(conn, index)
                check(conn.sock is sock, "sample did not reuse its HTTP/1.1 connection")
                if index >= warmups:
                    times.append(elapsed)
    return median(times)


def verify_writes(fixture, port, count):
    out = fixture.root / "verify.out"
    for case in WRITES:
        for start in range(0, count, BATCH):
            with closing(connection(port)) as conn:
                for index in range(start, min(start + BATCH, count)):
                    name = filename(case, index)
                    expected = payload(case, index)
                    dest = target(DIR, WRITE_FOLDER, name)
                    check(expect(request(conn, "GET", dest), 200).body == expected, f"HTTP bytes: {dest}")
                    if case == "finder-save":
                        expect(request(conn, "GET", target(DIR, WRITE_FOLDER, f".{name} temporary")), 404)
                    fixture.core("get", fixture.dir_id, f"{WRITE_FOLDER}/{name}", out)
                    check(out.read_bytes() == expected, f"core bytes: {dest}")
                    out.unlink()
                    sha = hashlib.sha256(expected).hexdigest()
                    for replica in range(2):
                        obj = fixture.root / f"replica-{replica}" / "objects" / sha[:2] / sha
                        check(obj.read_bytes() == expected, f"replica {replica} bytes: {dest}")


def run(fixture, backend, args):
    count = args.warmups + args.trials
    prepare(fixture, count)
    span = fixture.span(CROSS_START, CROSS_END)

    def list_sample(conn, _):
        reply = propfind(conn, FOLDER_URL)
        listing(reply, fixture.folder_listing)
        return reply.total_ms

    def range_sample(conn, _):
        reply = request(conn, "GET", MEDIA_URL, headers={"Range": f"bytes={CROSS_START}-{CROSS_END}"})
        verify_range(reply, fixture, CROSS_START, CROSS_END, span)
        check(reply.header("ETag") == f'"{fixture.sha}"', "range returned wrong ETag")
        return reply.total_ms

    with writable_server(fixture, backend, args.native) as port:
        results = {case: measure(port, count, args.warmups,
                                 lambda conn, i: write_sample(conn, port, case, i)) for case in WRITES}
        results["list-depth1"] = measure(port, count, args.warmups, list_sample)
        results["range-4k"] = measure(port, count, args.warmups, range_sample)
        verify_writes(fixture, port, count)
    for case, p50 in results.items():
        print(f"{backend:8} {case:14} {p50:9.3f}", flush=True)


def main():
    parser = common_args(__doc__, "python")
    parser.add_argument("--trials", type=int, default=11, help="measured samples per workload and backend")
    parser.add_argument("--warmups", type=int, default=3, help="excluded samples per workload and backend")
    args = parser.parse_args()
    names = backends(parser, args)
    if args.trials < 1 or args.warmups < 0:
        parser.error("--trials must be positive and --warmups nonnegative")
    print(f"{platform.platform()} / Python {platform.python_version()}; persistent loopback HTTP/1.1; "
          f"{args.trials} samples + {args.warmups} warmups per workload/backend", flush=True)
    print(f"Fixture per backend: two replicas, {args.entries + 4} listing hrefs, "
          f"{args.media_mib} MiB indexed media / 4 KiB range, 1 MiB per PUT", flush=True)
    print(f"{'backend':8} {'workload':14} {'p50_ms':>9}", flush=True)
    for backend in names:
        with TemporaryDirectory(prefix="okd-dav-write-bench-") as tmp:
            run(Fixture(Path(tmp), args.cli, args.entries, args.media_mib), backend, args)


if __name__ == "__main__":
    main()
