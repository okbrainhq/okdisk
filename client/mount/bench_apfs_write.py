#!/usr/bin/env python3
"""Compare two OKDisk cores on the same 4 MiB NFSv3 WRITE workload, no VFS mount."""
import argparse
import hashlib
from pathlib import Path
import subprocess
import tempfile
import time

from test_mount import client, mount_root, probe_listener
from test_real_mount import daemon, enable_listener, json_request, request
from test_write_mount import new, write

BLOCK = 64 * 1024
COUNT = 64
DATA = hashlib.shake_256(b"OKDisk NFS sequential APFS benchmark").digest(BLOCK * COUNT)
ROOT = "scratch"
NAME = "copy.bin"


def unique_bytes(helper, files):
    raw = subprocess.check_output([helper, *files], text=True)
    ranges = sorted(tuple(map(int, row.split())) for row in raw.splitlines())
    total, prev_dev, end = 0, None, 0
    for dev, start, stop in ranges:
        if dev != prev_dev or start >= end:
            total += stop - start
            end = stop
        elif stop > end:
            total += stop - end
            end = stop
        prev_dev = dev
    return total


def exercise(root, cli, helper):
    root.mkdir()
    stores = [root / "replica-a", root / "replica-b"]
    with daemon(root, cli) as (_, admin, _):
        for store in stores:
            store.mkdir()
            json_request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = enable_listener(admin)
        dir_id = json_request(port, "POST", "/v1/dirs", 201, {"name": "bench", "replicas": 2})["id"]
        prefix = f"/v1/dirs/{dir_id}"
        json_request(port, "POST", prefix + "/folders", 201, {"path": ROOT})
        with probe_listener(port, dir_id, ROOT) as (nfs_port, export), client(nfs_port) as c:
            file = new(c, mount_root(c, export), NAME)
            start = time.perf_counter()
            for pos in range(0, len(DATA), BLOCK):
                write(c, file, pos, DATA[pos:pos + BLOCK], stable=2)
            elapsed = time.perf_counter() - start
        status, _, body = request(port, "GET", prefix + f"/files/{ROOT}/{NAME}")
        assert status == 200 and body == DATA

    expected = {hashlib.sha256(DATA[:n]).hexdigest(): n for n in range(0, len(DATA) + 1, BLOCK)}
    replica_files = [sorted(store.glob("objects/*/*")) for store in stores]
    for paths in replica_files:
        assert {p.name: p.stat().st_size for p in paths} == expected
        for p in paths:
            assert p.read_bytes() == DATA[:expected[p.name]], p
            assert p.stat().st_nlink == 1, p
    files = sum(replica_files, [])
    logical = sum(p.stat().st_size for p in files)
    attributed = sum(p.stat().st_blocks * 512 for p in files)
    unique = unique_bytes(helper, files)
    per_store = [unique_bytes(helper, paths) for paths in replica_files]
    assert per_store[0] + per_store[1] == unique, "unexpected cross-store sharing"
    print(f"{root.name}: {elapsed:.3f} s for {COUNT} FILE_SYNC WRITEs; "
          f"{len(files)} objects ({COUNT} nonempty prefixes + one empty per replica); "
          f"{logical} logical bytes, {attributed} st_blocks bytes, {unique} unique data bytes "
          f"({per_store} by replica)", flush=True)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("before", type=Path, help="path to the baseline okdiskctl")
    p.add_argument("after", type=Path, help="path to the optimized okdiskctl")
    p.add_argument("--scratch-parent", type=Path, help="APFS directory for new private scratch")
    args = p.parse_args()
    with tempfile.TemporaryDirectory(prefix="okdisk-apfs-bench-", dir=args.scratch_parent) as tmp:
        root = Path(tmp).resolve()
        helper = root / "apfs-extents"
        subprocess.run(["cc", "-Wall", "-Wextra", "-Werror", "-O2", "-o", helper,
                        Path(__file__).with_name("apfs_extents.c")], check=True)
        exercise(root / "before", args.before, helper)
        exercise(root / "after", args.after, helper)


if __name__ == "__main__":
    main()
