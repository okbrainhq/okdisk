"""Fixtures and bounded filesystem workers for the desktop copy acceptance gate."""

import hashlib
import os
from pathlib import Path
import stat
import subprocess
import sys
import time
import unicodedata

HERE = Path(__file__).resolve().parent
PROBE = "Copy reader probe"
PROBE_BYTES = b"OKDisk scratch mount reader\n"
NFC = "Normalization caf\u00e9.txt"
NFD = unicodedata.normalize("NFD", NFC)
DIRS = ("", "Nested files", "Nested files/Empty folder", "Nested files/Deeper")
FILES = {
    "zero bytes": (0, 0o600),
    "notes + % #.txt": (61, 0o600),
    "Nested files/readonly.txt": (47, 0o400),
    "Nested files/Deeper/run-test": (97, 0o700),
    "Nested files/Deeper/multi block \U0001f4be.bin": (128 * 1024 + 7, 0o600),
}


def payload(relative, number, profile):
    size, _ = FILES[relative]
    seed = f"OKDisk desktop copy {number} {profile} {relative}".encode()
    if relative.endswith(".txt"):
        return (seed + b"\n")[:size].ljust(size, b".")
    return hashlib.shake_256(seed).digest(size)


def mtime(relative, number):
    # Distinct, intentionally old whole seconds; no subsecond comparison ambiguity across filesystems.
    offset = (*DIRS, *FILES).index(relative)
    return 1_600_000_000 + number * 100 + offset


def make_fixture(root, number, profile):
    for relative in DIRS:
        (root / relative).mkdir(mode=0o700)
    for relative, (_, mode) in FILES.items():
        path = root / relative
        path.write_bytes(payload(relative, number, profile))
        path.chmod(mode if profile == "preserve" else 0o600)
    for relative in (*DIRS, *FILES):
        stamp = mtime(relative, number)
        os.utime(root / relative, (stamp, stamp))


def fs(operation, path, call):
    try:
        return call()
    except OSError as exc:
        raise RuntimeError(f"{operation} {str(path)!r}: errno={exc.errno} ({exc.strerror})") from exc


def children(relative):
    prefix = relative + "/" if relative else ""
    return {p[len(prefix):] for p in (*DIRS, *FILES)
            if p.startswith(prefix) and p != relative and "/" not in p[len(prefix):]}


def verify_tree(root, number, profile, ignore_finder):
    tree = hashlib.sha256()

    def record(kind, relative):
        tree.update(kind + relative.encode() + b"\0")

    def verify(relative):
        path = root / relative
        entry = fs("lstat", path, path.lstat)
        if relative in DIRS:
            if not stat.S_ISDIR(entry.st_mode):
                raise RuntimeError(f"lstat {str(path)!r}: expected directory")
            record(b"D", relative)
            mode = 0o700
            prefix = relative + "/" if relative else ""
            names = children(relative)
            listing = set(fs("readdir", path, lambda: os.listdir(path)))
            if ignore_finder:
                listing.discard(".DS_Store")
            if listing != names:
                raise RuntimeError(f"readdir {str(path)!r}: missing={sorted(names-listing)!r}, "
                                   f"unexpected={sorted(listing-names)!r}")
            for name in sorted(names):
                verify(prefix + name)
        else:
            if not stat.S_ISREG(entry.st_mode):
                raise RuntimeError(f"lstat {str(path)!r}: expected regular file")
            _, mode = FILES[relative]
            data = fs("read", path, path.read_bytes)
            want = payload(relative, number, profile)
            digest = hashlib.sha256(data)
            if data != want:
                raise RuntimeError(f"read/checksum {str(path)!r}: got {len(data)} bytes sha256={digest.hexdigest()}, "
                                   f"expected {len(want)} bytes sha256={hashlib.sha256(want).hexdigest()}")
            record(b"F", relative)
            tree.update(digest.digest())
        if profile == "preserve":
            actual_mode = stat.S_IMODE(entry.st_mode)
            actual_time = entry.st_mtime_ns
            expected_time = mtime(relative, number) * 10**9
            if actual_mode != mode or actual_time != expected_time:
                raise RuntimeError(f"lstat/metadata {str(path)!r}: mode={actual_mode:04o}, mtime_ns={actual_time}; "
                                   f"expected mode={mode:04o}, mtime_ns={expected_time}")

    verify("")
    print(f"  tree sha256={tree.hexdigest()}  {str(root)!r}", flush=True)


def probe(root):
    listing = fs("readdir", root, lambda: os.listdir(root))
    if PROBE not in listing:
        raise RuntimeError(f"readdir {str(root)!r}: missing server-seeded {PROBE!r}; got {listing!r}")
    path = root / PROBE
    if fs("read", path, path.read_bytes) != PROBE_BYTES:
        raise RuntimeError(f"read {str(path)!r}: wrong bytes for server-seeded reader probe")


def unicode_report(root):
    def spelling(name):
        path = root / name
        try:
            data = path.read_bytes()
            result = "seed bytes" if data == PROBE_BYTES else "different bytes"
        except OSError as exc:
            result = f"errno={exc.errno} ({exc.strerror})"
        codepoints = " ".join(f"U+{ord(c):04X}" for c in name)
        return f"{name!r} [{codepoints}]: {result}"

    print("NFC/NFD diagnostic (no aliasing assumption; only NFC seeded):", flush=True)
    print(f"  NFC {spelling(NFC)}\n  NFD {spelling(NFD)}", flush=True)


class CopyTools:
    def __init__(self, run):
        self.run = run
        self.binary = run.root / "copyfile-worker"
        self.call("build copyfile worker", ["/usr/bin/xcrun", "clang", "-std=c11", "-Wall", "-Wextra", "-Werror",
                                              HERE / "copyfile_worker.c", "-o", self.binary], timeout=60)

    def call(self, label, command, *, timeout=90):
        try:
            result = subprocess.run(command, cwd=self.run.root, env=self.run.env,
                                    capture_output=True, text=True, errors="replace", timeout=timeout)
        except subprocess.TimeoutExpired as exc:
            detail = (exc.stderr or b"").decode(errors="replace").strip()
            raise RuntimeError(f"{label}: timed out after {timeout}s\n{detail}") from exc
        if result.returncode:
            raise RuntimeError(f"{label}: exit {result.returncode}\n{result.stderr.strip()}")
        if result.stdout:
            print(result.stdout.rstrip(), flush=True)

    def worker(self, label, action, root, *args, timeout=90):
        self.call(f"{label} at {str(root)!r}",
                  [sys.executable, "-I", "-B", str(HERE / "finder_copy.py"), action, str(root), *map(str, args)],
                  timeout=timeout)

    def copy(self, label, source, dest, profile):
        if self.run.args.finder_manual and profile == "preserve":
            print(f"Finder: copy the folder {str(source)!r}\n"
                  f"Paste into {str(dest.parent)!r}. Expected new folder: {dest.name!r}.\n"
                  "When Finder finishes, close the scratch Finder windows before returning to Terminal.", flush=True)
            input("Press Return to verify or Ctrl-C to abort: ")
            return
        started = time.monotonic()
        self.call(f"{label} ({profile}) {str(source)!r} -> {str(dest)!r}", [self.binary, profile, source, dest])
        if self.run.args.copy_timing:
            print(f"  {label} copyfile wall time: {time.monotonic() - started:.3f}s", flush=True)


if __name__ == "__main__":
    action, target, *args = sys.argv[1:]
    try:
        if action == "probe":
            probe(Path(target))
        elif action == "unicode":
            unicode_report(Path(target))
        elif action == "verify":
            number, profile, finder = args
            verify_tree(Path(target), int(number), profile, finder == "True")
        else:
            raise RuntimeError(f"unknown copy worker action {action!r}")
    except RuntimeError as exc:
        sys.exit(str(exc))
