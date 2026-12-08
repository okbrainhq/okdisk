"""Compare two builds of the scratch NFS probe on real two-replica okdiskd.

Build and save the old probe before rebuilding. Run from the repo root:
  python3 client/mount/bench_write_mount.py build/okdisk-mount-probe-baseline
"""
import argparse
import os
from pathlib import Path
import re
import statistics
import tempfile
import time
from urllib.parse import quote

from test_mount import client, mount_root, probe_listener
from test_real_mount import daemon, enable_listener, json_request, request
from test_write_mount import commit, new, write

BLOCK = 65536
MIB = 1024 * 1024


def sample(scratch, binary, mib, stable, committed):
    size = mib * MIB
    data = os.urandom(size)
    with daemon(scratch) as (_, admin, log):
        for i in range(2):
            replica = scratch / f"replica-{i}"
            replica.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(replica)})
        upstream = enable_listener(admin)
        dir_id = json_request(upstream, "POST", "/v1/dirs", 201,
                              {"name": "rpc-write-benchmark", "replicas": 2})["id"]
        with probe_listener(upstream, dir_id, "", binary=binary) as (port, export), client(port) as c:
            fh = new(c, mount_root(c, export), "copy.bin")
            start = time.perf_counter()
            token = None
            for offset in range(0, size, BLOCK):
                reply = write(c, fh, offset, data[offset:offset + BLOCK], stable=stable, committed=committed)
                assert token is None or token == reply
                token = reply
            assert commit(c, fh) == token
            elapsed = time.perf_counter() - start
        route = f"/v1/dirs/{dir_id}/files/" + quote("copy.bin")
        patches = len(re.findall(r'"PATCH ' + re.escape(route) + r' HTTP/\d\.\d" 200 ', log.read_text()))
        status, _, copied = request(upstream, "GET", route)
        assert status == 200 and copied == data
        assert patches == size // (BLOCK if committed == 2 else 2 * MIB), patches
        return elapsed, patches


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("before")
    parser.add_argument("--after", default="build/okdisk-mount-probe")
    parser.add_argument("--repeats", type=int, default=3)
    args = parser.parse_args()
    assert args.repeats > 0
    variants = [("before", args.before, 2), ("after", args.after, 0)]
    for size, stable in [(4, 0), (8, 0), (16, 0), (4, 2)]:
        results = {key: [] for key, *_ in variants}
        for i in range(args.repeats):
            for key, binary, committed in variants[::(-1 if i % 2 else 1)]:
                with tempfile.TemporaryDirectory(prefix="okdisk-rpc-bench-") as temp:
                    results[key].append(sample(Path(temp).resolve(), binary, size, stable, 2 if stable else committed))
        print(f"{size} MiB {'FILE_SYNC' if stable else 'UNSTABLE'} + COMMIT:", flush=True)
        for key, rows in results.items():
            median = statistics.median(s for s, _ in rows)
            patches = [p for _, p in rows]
            print(f"  {key}: {median:.3f} s, {size / median:.2f} MiB/s, PATCH calls {patches}", flush=True)


if __name__ == "__main__":
    main()
