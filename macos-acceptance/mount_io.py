"""Bounded subprocess for filesystem probes (the parent enforces the timeout)."""

import hashlib
import os
from pathlib import Path
import shutil
import subprocess
import sys

NESTED = "native folder"
ORIGINAL = "data + native.bin"
TEMP = "pending replacement.bin"
RENAMED = "moved proof.bin"
COPY = hashlib.shake_256(b"OKDisk acceptance copy").digest(80 * 1024 + 5)
REPLACEMENT = hashlib.shake_256(b"OKDisk acceptance replacement").digest(96 * 1024 + 9)
OFFSET = 32 * 1024 - 7
PATCH = b"non-aligned seek and overwrite\0\xff"
EDIT = COPY[:OFFSET] + PATCH + COPY[OFFSET + len(PATCH):]
TRUNCATED = EDIT[:57 * 1024 + 3]
FINAL = REPLACEMENT


def expect(condition, message):
    if not condition:
        raise RuntimeError(message)


def flush(stream):
    stream.flush()
    os.fsync(stream.fileno())


def run(action, fixture):
    """Use only relative paths within the mount pinned as this worker's cwd."""
    original, temp, renamed = (Path(NESTED, name) for name in (ORIGINAL, TEMP, RENAMED))
    if action == "mkdir":
        Path(NESTED).mkdir()
    elif action == "copy":
        with fixture.open("rb") as src, original.open("xb") as dst:
            shutil.copyfileobj(src, dst, length=64 * 1024)
            flush(dst)
    elif action == "edit-hold":
        with original.open("r+b") as f:
            f.seek(OFFSET)
            expect(f.read(len(PATCH)) == COPY[OFFSET:OFFSET + len(PATCH)], "wrong bytes at seek offset")
            f.seek(OFFSET)
            f.write(PATCH)
            flush(f)
            # Keep the write handle open until the parent checks the backend.
            os.write(sys.stdout.fileno(), b"FSYNCED\n")
            expect(sys.stdin.buffer.read(1) == b"1", "fsync verification was not acknowledged")
    elif action == "truncate":
        with original.open("r+b") as f:
            f.truncate(len(TRUNCATED))
            flush(f)
    elif action == "replace":
        with temp.open("xb") as f:
            f.write(REPLACEMENT)
            flush(f)
        os.replace(temp, original)  # Same-filesystem atomic-save pattern, no unlink/copy fallback.
        expect(not temp.exists(), "replacement source still exists")
    elif action == "rename":
        original.rename(renamed)
        expect(not original.exists(), "rename source still exists")
    elif action == "read":
        expect({p.name for p in Path(NESTED).iterdir()} == {RENAMED}, "wrong mounted directory listing")
        expect(renamed.read_bytes() == FINAL, "wrong mounted readback bytes")
    else:
        raise ValueError(f"unknown mount action: {action}")


def main():
    point, action, fixture = Path(sys.argv[1]), sys.argv[2], Path(sys.argv[3])
    observer, source, fs_type, fsid0, fsid1 = sys.argv[4:]
    # Independently confirm the opened directory, not just the parent's table
    # snapshot. Then pin it as the cwd for all native reads and writes.
    fd = os.open(point, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        result = subprocess.run([observer, "--fd", str(fd)], pass_fds=(fd,), capture_output=True,
                                timeout=10, check=True)
        expected = (point, source, fs_type, os.geteuid(), 1, 1, fsid0, fsid1)
        expect(result.stdout == b"\0".join(os.fsencode(str(value)) for value in (*expected, "")),
               f"opened directory is not the pinned FSKit volume: {point}")
        os.fchdir(fd)
    finally:
        os.close(fd)
    run(action, fixture)


if __name__ == "__main__":
    main()
