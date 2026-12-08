"""Service object wiring CLI, config, jobs, transfer budget and listeners."""

from __future__ import annotations

import fcntl
import logging
import os
import shutil
import sys
import threading
import unicodedata

from .cli import Cli, CliError, check_arg
from .config import ServiceConfig, atomic_write
from .jobs import JobManager

log = logging.getLogger("okdisk.app")


MARKER = ".okdisk-service"


class ServiceSetupError(Exception):
    pass


def _mac_path_key(path: str) -> tuple:
    """Identify a realpath by inode, plus the suffix if it does not exist yet."""
    tail = []
    while True:
        try:
            st = os.stat(path)
            return st.st_dev, st.st_ino, tuple(reversed(tail))
        except (FileNotFoundError, NotADirectoryError):
            parent, name = os.path.split(path)
            if parent == path:
                raise
            # Be conservative for missing names: they could alias on case-insensitive APFS.
            tail.append(unicodedata.normalize("NFD", name.casefold()))
            path = parent


def _paths_overlap(a: str, b: str) -> bool:
    if os.path.commonpath([a, b]) in (a, b):
        return True
    if sys.platform == "darwin":
        # Python's realpath can preserve the caller's spelling on case-insensitive APFS.
        # Use filesystem identity for each ancestor rather than trusting that spelling.
        for outer, inner in ((a, b), (b, a)):
            key = _mac_path_key(outer)
            while True:
                if _mac_path_key(inner) == key:
                    return True
                parent = os.path.dirname(inner)
                if parent == inner:
                    break
                inner = parent
    return False


class Service:
    def __init__(self, *, cli: Cli, service_dir: str, admin_port: int,
                 max_transfers: int = 8, max_temp_bytes: int = 8 << 30,
                 disk_reserve: int = 256 << 20, max_connections: int = 64):
        from .files import TransferBudget

        self.cli = cli
        state_real = os.path.realpath(cli.state)
        svc_real = os.path.realpath(service_dir)
        if _paths_overlap(state_real, svc_real):
            raise ServiceSetupError("--service-dir and --state must not contain one another "
                                    f"(state={state_real}, service-dir={svc_real})")
        # Only adopt a directory we created: a nonempty dir without our marker
        # is refused before anything in it is chmod-ed, locked or deleted.
        marker = os.path.join(svc_real, MARKER)
        if os.path.isdir(svc_real):
            if os.listdir(svc_real) and not os.path.isfile(marker):
                raise ServiceSetupError(f"{svc_real} is not empty and is not an okdiskd service dir "
                                        f"(missing {MARKER}); choose an empty or new --service-dir")
        else:
            os.makedirs(svc_real, mode=0o700)
        if not os.path.isfile(marker):
            atomic_write(marker, b"okdiskd service directory\n")
        # Exclusive lock: a second daemon on the same service dir must not purge
        # or reuse this one's temp files.
        self._lock_fd = os.open(os.path.join(svc_real, "service.lock"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
        try:
            fcntl.flock(self._lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError:
            os.close(self._lock_fd)
            raise ServiceSetupError(f"another okdiskd is already using {svc_real}")
        self.config = ServiceConfig(svc_real)
        self.service_dir = self.config.dir
        self.admin_port = admin_port
        self.max_connections = max_connections
        self.jobs = JobManager()
        self.candidates_dir = os.path.join(self.service_dir, "candidates")
        tmp_root = os.path.join(self.service_dir, "tmp")
        # Temp files from a previous run are never needed: purge them (we hold
        # the service-dir lock, and tmp is never a symlink we follow).
        if os.path.islink(tmp_root):
            os.unlink(tmp_root)
        shutil.rmtree(tmp_root, ignore_errors=True)
        self.upload_dir = os.path.join(tmp_root, "uploads")
        self.download_dir = os.path.join(tmp_root, "downloads")
        for d in (self.candidates_dir, tmp_root, self.upload_dir, self.download_dir):
            os.makedirs(d, mode=0o700, exist_ok=True)
            os.chmod(d, 0o700)
        self.budget = TransferBudget(tmp_root, max_transfers, max_temp_bytes, disk_reserve)
        self._preflight_supported = True
        self._lock = threading.Lock()

        from .listener import UserListener
        from .share import ShareListener
        self.listener = UserListener(self, admin_port)
        self.share = ShareListener(self, admin_port)

    def preflight(self, dir_id: str) -> None:
        """Cheap read-only check that a put to ``dir_id`` can currently succeed."""
        if not self._preflight_supported:
            return
        check_arg(dir_id, "dir")
        try:
            self.cli.run("preflight", dir_id, timeout=30)
        except CliError as exc:
            if exc.code == "unknown_command" or (exc.code == "usage" and "command" in str(exc).lower()):
                log.warning("okdiskctl has no preflight command; skipping upload preflight")
                self._preflight_supported = False
                return
            raise

    def close(self) -> None:
        """Stop the user listener and the network share, then release the service-dir lock."""
        self.listener.stop()
        self.share.stop()
        if self._lock_fd is not None:
            os.close(self._lock_fd)
            self._lock_fd = None
