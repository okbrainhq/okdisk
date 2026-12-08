"""Shared exact-layout assertion for the signed browser-only Client bundle."""

import argparse
from pathlib import Path
import stat
import subprocess

CLIENT_DIRS = {"Contents", "Contents/MacOS", "Contents/Helpers", "Contents/Resources", "Contents/_CodeSignature"}
CLIENT_FILES = {"Contents/Info.plist", "Contents/MacOS/OKDiskClient", "Contents/Helpers/okdisk-client",
                "Contents/Resources/OKDiskClient.icns", "Contents/_CodeSignature/CodeResources"}


def verify_client_layout(app):
    # Walk only expected real directories; never accept or follow symlinks.
    pending = [app]
    seen = set()
    while pending:
        for entry in pending.pop().iterdir():
            path = entry.relative_to(app).as_posix()
            mode = entry.lstat().st_mode
            if path in CLIENT_DIRS:
                if not stat.S_ISDIR(mode):
                    raise RuntimeError(f"expected a directory: {entry}")
                pending.append(entry)
            elif path in CLIENT_FILES:
                if not stat.S_ISREG(mode):
                    raise RuntimeError(f"expected a regular file: {entry}")
            else:
                raise RuntimeError(f"unexpected Client bundle entry: {entry}")
            seen.add(path)
    missing = (CLIENT_DIRS | CLIENT_FILES) - seen
    if missing:
        raise RuntimeError(f"missing Client bundle entries in {app}: {sorted(missing)}")


def verify_client_links(app):
    helper = app / "Contents/Helpers/okdisk-client"
    result = subprocess.run(["/usr/bin/otool", "-L", str(helper)], capture_output=True,
                            text=True, timeout=10, check=True)
    libraries = {line.split(" (compatibility version", 1)[0].strip()
                 for line in result.stdout.splitlines() if " (compatibility version" in line}
    if libraries != {"/usr/lib/libSystem.B.dylib"}:
        raise RuntimeError(f"unexpected Client helper libraries: {sorted(libraries)}")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("app", type=Path)
    args = parser.parse_args()
    verify_client_layout(args.app)
    verify_client_links(args.app)
