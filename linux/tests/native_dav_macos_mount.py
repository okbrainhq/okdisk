"""Opt-in stock macOS WebDAV write acceptance with two disposable replicas.

From the repository root with the writable native DAV implementation available:
    make build-core native-dav && python3 -B linux/tests/native_dav_macos_mount.py --macos-mount
"""

from contextlib import contextmanager
import errno
import os
from pathlib import Path
import subprocess
import sys
from tempfile import mkdtemp

MOUNT_WEBDAV = Path("/sbin/mount_webdav")
DISKUTIL = Path("/usr/sbin/diskutil")
UMOUNT = Path("/sbin/umount")


def unmount(node):
    # Disk Arbitration can eject our WebDAV volume even when a direct unmount(2)
    # by this process is denied. Neither invocation forces unmount.
    if DISKUTIL.is_file():
        proc = subprocess.run([str(DISKUTIL), "unmount", str(node)], stdin=subprocess.DEVNULL,
                              capture_output=True, text=True, timeout=25)
        if proc.returncode == 0 or mount_record(node) is None:
            return
        print(proc.stderr.strip() or proc.stdout.strip(), file=sys.stderr)
    subprocess.run([str(UMOUNT), str(node)], check=True, timeout=25, stdin=subprocess.DEVNULL)


class MountError(RuntimeError):
    """The stock client failed to attach the scratch mount."""


def supported():
    return (sys.platform == "darwin" and os.geteuid() != 0
            and MOUNT_WEBDAV.is_file() and UMOUNT.is_file())


def mount_record(node):
    table = subprocess.check_output(["/sbin/mount"], stdin=subprocess.DEVNULL,
                                    text=True, timeout=10)
    needle = f" on {node} ("
    for line in table.splitlines():
        if needle in line and line.endswith(")"):
            source, _, options = line.partition(needle)
            return source, options[:-1].split(", ")
    return None


@contextmanager
def mounted_dav(port, label, *, writable=False):
    if not supported():
        raise MountError("requires unprivileged macOS with mount_webdav and umount")
    if not 0 < port <= 65535:
        raise ValueError("expected a loopback fixture port")
    url = f"http://127.0.0.1:{port}/"
    # Not inside any recursively cleaned directory. Use only rmdir, after the
    # mount table confirms that this exact path is not mounted.
    node = Path(mkdtemp(prefix="okd-dav-mount-")).resolve()
    try:
        # -S suppresses UI, -s is secure authentication, and -i prompts for
        # credentials. No credentials here. Let WebDAV Class 1 select read-only.
        proc = subprocess.run([str(MOUNT_WEBDAV), "-S", "-v", node.name,
                               "-o", "nodev,nosuid,noexec", url, str(node)],
                              stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=25)
        record = mount_record(node)
        if not record or proc.returncode:
            reason = (proc.stderr + proc.stdout).strip()
            status = errno.errorcode.get(proc.returncode, str(proc.returncode))
            raise MountError(f"{label}: mount_webdav exit {proc.returncode} ({status}); "
                             f"mounted={record is not None}; {reason or 'no diagnostic'}")
        source, options = record
        if source != url or options[0] != "webdav":
            raise MountError(f"{label}: unexpected mount at {node}: {record!r}")
        mode = "read-only" if "read-only" in options else "read-write"
        print(f"MOUNTED {label}: stock webdav, uid={os.geteuid()}, {mode}", flush=True)
        if (mode == "read-write") != writable:
            raise MountError(f"{label}: unexpected {mode} mount")
        yield node
    finally:
        record = mount_record(node)
        if record is not None:
            if record[0] != url or record[1][0] != "webdav":
                raise MountError(f"refusing to unmount unexpected volume at {node}: {record!r}")
            unmount(node)
            if mount_record(node) is not None:
                raise MountError(f"mount still present at {node}; leaving it untouched")
            print(f"UNMOUNTED {label}", flush=True)
        node.rmdir()


@contextmanager
def writable_server(fixture, native, label):
    """Mount only the child that bound its own ephemeral loopback port."""
    from contextlib import closing
    import re
    import time
    from native_dav_fixture import HOST, check, connection, expect, request

    work = fixture.root / label
    work.mkdir()
    log = work / "server.log"
    cmd = [str(native.resolve()), "--state", str(fixture.state), "--host", HOST,
           "--port", "0", "--writable"]
    with log.open("wb") as output, subprocess.Popen(
        cmd, cwd=work, env={**os.environ, "TMPDIR": str(work)}, stdin=subprocess.DEVNULL,
        stdout=output, stderr=subprocess.STDOUT,
    ) as proc:
        try:
            deadline = time.monotonic() + 10
            while time.monotonic() < deadline and proc.poll() is None:
                ready = re.search(r"^DAV listening on 127\.0\.0\.1:([1-9][0-9]*)$",
                                  log.read_text(errors="replace"), re.MULTILINE)
                if ready:
                    break
                time.sleep(0.05)
            else:
                raise RuntimeError("native --writable listener did not start")
            port = int(ready[1])
            with closing(connection(port, timeout=5)) as conn:
                opts = expect(request(conn, "OPTIONS", "/"), 200, 204)
                classes = {value.strip() for value in (opts.header("DAV") or "").split(",")}
                check("2" in classes, "the native listener did not advertise DAV Class 2")
            yield port
        except Exception:
            with log.open("rb") as reader:
                reader.seek(max(0, log.stat().st_size - 6000))
                print(f"{label} log:\n" + reader.read().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


# Run operations in a bounded subprocess: the parent never traverses the mount.
MOUNT_IO = r'''
from pathlib import Path
import os
import sys


def require(condition, message):
    if not condition:
        raise SystemExit(message)


phase, node, directory, folder, media, offset, span, old, payload = sys.argv[1:]
volume = Path(node)
base = volume / directory / folder
final = base / "Mount Save Report.txt"
temp = base / ".Mount Save Report.tmp"
expected = Path(payload).read_bytes()
print(f"{phase}: listing mounted fixture", flush=True)
require(directory in os.listdir(volume), "missing fixture directory")
names = set(os.listdir(base))
require({media, final.name} <= names, "missing media or save destination")
require(temp.name not in names, "temporary save unexpectedly exists")
with (base / media).open("rb", buffering=0) as f:
    f.seek(int(offset))
    wanted = Path(span).read_bytes()
    require(f.read(len(wanted)) == wanted, "mounted seek returned wrong bytes")
if phase == "save":
    require(final.read_bytes() == Path(old).read_bytes(), "wrong original contents")
    print("save: writing and closing temporary sibling", flush=True)
    with temp.open("xb") as f:
        require(f.write(expected) == len(expected), "short mounted write")
    require(temp.read_bytes() == expected, "wrong temp bytes after close")
    require(final.read_bytes() == Path(old).read_bytes(), "temp write changed destination")
    print("save: replacing existing destination by rename", flush=True)
    os.replace(temp, final)
    require(temp.name not in os.listdir(base), "temporary save remains after rename")
require(final.read_bytes() == expected, "wrong saved bytes on mounted readback")
'''
SAVE_NAME = "Mount Save Report.txt"


def acceptance(fixture, native):
    import hashlib
    from native_dav_fixture import CROSS_END, CROSS_START, DIR, FOLDER, MEDIA, check

    # Stage expected bytes outside the mount. Save over an existing file with a
    # temp sibling >1 MiB, using only local filesystem calls to drive the client.
    root = fixture.root
    original, payload, span = (root / name for name in ("original.src", "save.src", "span.src"))
    original.write_bytes(b"previous document\n")
    expected = hashlib.shake_256(b"OKDisk scratch mounted save").digest((1 << 20) + 8193)
    payload.write_bytes(expected)
    span.write_bytes(fixture.span(CROSS_START, CROSS_END))
    destination = f"{FOLDER}/{SAVE_NAME}"
    fixture.core("put", fixture.dir_id, destination, original)
    for phase in ("save", "remount"):
        # Stop the first daemon after clean eject; the second mount has neither
        # the first mount's client cache nor the first daemon's in-memory state.
        label = f"native-{phase}"
        with writable_server(fixture, native, label) as port:
            with mounted_dav(port, label, writable=True) as node:
                subprocess.run([sys.executable, "-IB", "-c", MOUNT_IO, str(phase), str(node),
                                DIR, FOLDER, MEDIA, str(CROSS_START), str(span), str(original),
                                str(payload)], check=True, stdin=subprocess.DEVNULL, timeout=90)

    recovered = root / "recovered.src"
    fixture.core("get", fixture.dir_id, destination, recovered)
    check(recovered.read_bytes() == expected, "core readback did not match the mounted save")
    sha = hashlib.sha256(expected).hexdigest()
    for index in range(2):
        replica = root / f"replica-{index}" / "objects" / sha[:2] / sha
        check(replica.read_bytes() == expected, f"saved object mismatch on replica {index}")
    print("PASS native macOS WebDAV list/seek/save/close/readback/unmount/remount and two replicas", flush=True)


def main():
    import argparse
    from tempfile import TemporaryDirectory
    from native_dav_fixture import Fixture, ROOT

    parser = argparse.ArgumentParser(description="Opt-in stock macOS WebDAV write acceptance")
    parser.add_argument("--macos-mount", action="store_true", help="allow the temporary unprivileged mounts")
    parser.add_argument("--cli", type=Path, default=ROOT / "build" / "okdiskctl")
    parser.add_argument("--native", type=Path, default=ROOT / "build" / "okdisk-dav")
    args = parser.parse_args()
    if not args.macos_mount:
        print("SKIP macOS mount/write acceptance: opt-in via --macos-mount")
        return
    if not supported():
        parser.error("requires unprivileged macOS with mount_webdav and umount")
    for path in (args.cli, args.native):
        if not path.is_file() or not os.access(path, os.X_OK):
            parser.error(f"missing executable: {path}; run make build-core native-dav")
    with TemporaryDirectory(prefix="okd-dav-mount-write-") as tmp:
        acceptance(Fixture(Path(tmp), args.cli, 16, 32), args.native)


if __name__ == "__main__":
    main()
