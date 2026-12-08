"""Safe invocation of the C core CLI (``okdiskctl``).

The CLI is always executed with an explicit argv list (never through a shell),
with stdin closed, a minimal environment and a timeout. Its stdout is a single
JSON object; failures are a nonzero exit plus ``{"error": "<code>", ...}``.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import signal
import subprocess
import sys
import threading
import time

# Error codes from okdiskctl (see README "CLI contract") mapped to HTTP.
# "try again later" (storage temporarily unavailable / needs repair):
UNAVAILABLE_CODES = {
    "replica_unavailable",
    "replica_stale",
    "insufficient_stores",
    "locked",
    "in_doubt",
    "frozen",
    "read_only",
    "not_initialized",
    # service-side
    "timeout",
    "cli_unavailable",
    "busy",
}
# 507: a store or the STATE filesystem is full / over quota before any decision (core "no_space"),
# or (service-side) a download did not fit the local staging budget. A put that fails with a full
# disk AFTER its decision is "in_doubt" (503 + Retry-After) with "cause": "no_space".
INSUFFICIENT_STORAGE_CODES = {"no_space", "staging_limit"}
# Detail fields of a core error that the HTTP layer passes on (what failed underneath, and which
# transaction is in doubt).
PASSTHROUGH_ERROR_FIELDS = ("cause", "txid", "generation")
# Service misconfiguration: the download file-size limit cannot be enforced.
SERVICE_UNAVAILABLE_CODES = {"staging_unenforceable"}
# Unavailable but sticky: do not suggest an automatic retry.
NO_RETRY_CODES = {"read_only", "not_initialized", "staging_unenforceable"}
NOT_FOUND_CODES = {"not_found"}
CONFLICT_CODES = {
    "exists",
    "not_empty",
    "is_directory",
    "not_directory",
    "conflict",
    "idempotency_conflict",
    "plan_invalid",
    "plan_stale",
    "candidate_invalid",
    "regression_refused",
    "unprovable",
}
BAD_REQUEST_CODES = {"usage", "invalid_argument", "invalid_path", "unsafe_path"}

MAX_STDOUT = 64 * 1024 * 1024
MAX_STDERR = 64 * 1024
PRLIMIT = shutil.which("prlimit", path="/usr/bin:/bin")
MACOS_FSIZE_HELPER = os.path.join(os.path.dirname(os.path.abspath(__file__)), "_fsize_exec.py")

_SAFE_ARG = re.compile(r"^[^\x00-\x1f\x7f]+$")


class CliError(Exception):
    """A CLI failure with a machine error code and the parsed payload."""

    def __init__(self, code: str, payload: dict | None = None, message: str | None = None):
        self.code = code
        self.payload = payload or {"error": code}
        super().__init__(message or self.payload.get("message") or code)

    @property
    def http_status(self) -> int:
        return http_status_for(self.code)


def http_status_for(code: str) -> int:
    if code in UNAVAILABLE_CODES:
        return 503
    if code in INSUFFICIENT_STORAGE_CODES:
        return 507
    if code in SERVICE_UNAVAILABLE_CODES:
        return 503
    if code in NOT_FOUND_CODES:
        return 404
    if code in CONFLICT_CODES:
        return 409
    if code in ("precondition_failed", "not_sync"):
        return 412
    if code == "too_large":
        return 413
    if code in BAD_REQUEST_CODES:
        return 400
    return 500


def check_arg(value: str, what: str = "argument") -> str:
    """Reject values that could be confused with options or are malformed."""
    if not isinstance(value, str) or not value:
        raise CliError("invalid_argument", message=f"{what} is required")
    if len(value.encode("utf-8", "surrogatepass")) > 4096:
        raise CliError("invalid_argument", message=f"{what} is too long")
    if value.startswith("-"):
        raise CliError("invalid_argument", message=f"{what} must not start with '-'")
    if not _SAFE_ARG.match(value):
        raise CliError("invalid_argument", message=f"{what} contains control characters")
    return value


def _bounded_download_argv(argv: list[str], limit: int) -> list[str]:
    if sys.platform == "darwin":
        if sys.executable and os.path.isfile(MACOS_FSIZE_HELPER):
            # Use a fresh single-threaded child, not preexec_fn in the threaded daemon.
            return [sys.executable, "-IB", MACOS_FSIZE_HELPER, str(limit), *argv]
        message = "the macOS RLIMIT_FSIZE launcher is required to serve downloads"
    else:
        if PRLIMIT:
            return [PRLIMIT, f"--fsize={limit}", "--", *argv]
        message = "prlimit (util-linux) is required to serve downloads"
    # A staged file could outgrow its reservation before polling notices.
    raise CliError("staging_unenforceable", message=message)


class Cli:
    """Runs ``okdiskctl --state STATE <command> ...``."""

    def __init__(self, binary: str, state: str, timeout: float = 600.0, max_concurrency: int = 8):
        self.binary = os.path.abspath(binary)
        self.state = os.path.abspath(state)
        self.timeout = timeout
        self._slots = threading.BoundedSemaphore(max_concurrency)
        self._env = {
            "PATH": "/usr/bin:/bin",
            "LANG": "C.UTF-8",
            "LC_ALL": "C.UTF-8",
        }

    def available(self) -> bool:
        return os.path.isfile(self.binary) and os.access(self.binary, os.X_OK)

    def run(self, command: str, *args: str, timeout: float | None = None,
            watch_dir: str | None = None, watch_limit: int | None = None) -> dict:
        """Run one CLI command.

        With ``watch_dir``/``watch_limit`` (downloads), the child runs under a
        kernel file-size limit so no file it writes can exceed the limit
        (refused with ``staging_unenforceable`` if no limiter is available).
        The staging dir is also polled as a second guard. Overruns raise
        ``staging_limit``.
        """
        argv = [self.binary, "--state", self.state, command, *args]
        for a in argv[3:]:
            if not isinstance(a, str) or "\x00" in a:
                raise CliError("invalid_argument", message="bad argument")
        if not self.available():
            raise CliError("cli_unavailable", message=f"okdiskctl not found at {self.binary}")
        limit = None
        if watch_dir is not None:
            limit = max(int(watch_limit or 0), 1)
            argv = _bounded_download_argv(argv, limit)
        deadline = time.monotonic() + (timeout or self.timeout)
        with self._slots:
            try:
                proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                        stderr=subprocess.PIPE, env=self._env, close_fds=True, shell=False)
            except OSError as exc:
                raise CliError("cli_unavailable", message=str(exc))
            out = _BoundedReader(proc.stdout, MAX_STDOUT)
            err = _BoundedReader(proc.stderr, MAX_STDERR, keep_tail=True)
            try:
                while True:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise CliError("timeout", message=f"okdiskctl {command} timed out")
                    if out.overflow:
                        raise CliError("cli_output_too_large", message="CLI output exceeded the limit")
                    if limit is not None and _dir_size(watch_dir) > limit:
                        raise CliError("staging_limit", message="output exceeds the staging limit")
                    try:
                        proc.wait(timeout=min(remaining, 0.05))
                        break
                    except subprocess.TimeoutExpired:
                        continue
            except CliError:
                _kill(proc)
                out.join()
                err.join()
                raise
            out.join()
            err.join()
        if out.overflow:
            raise CliError("cli_output_too_large", message="CLI output exceeded the limit")
        if limit is not None and (_dir_size(watch_dir) > limit or proc.returncode == -signal.SIGXFSZ
                                  or (proc.returncode != 0 and _dir_size(watch_dir) >= limit)):
            raise CliError("staging_limit", message="output exceeds the staging limit")
        payload = parse_output(bytes(out.data))
        if proc.returncode != 0:
            if isinstance(payload, dict) and isinstance(payload.get("error"), str):
                raise CliError(payload["error"], payload)
            detail = bytes(err.data).decode("utf-8", "replace").strip()[-500:]
            raise CliError("cli_failed", {"error": "cli_failed", "exit_code": proc.returncode, "message": detail})
        if not isinstance(payload, dict):
            raise CliError("cli_bad_output", {"error": "cli_bad_output", "message": "CLI did not print a JSON object"})
        if isinstance(payload.get("error"), str):
            # Defensive: an error object with a zero exit is still an error.
            raise CliError(payload["error"], payload)
        return payload


class _BoundedReader:
    """Drains a pipe in a thread, keeping at most ``limit`` bytes."""

    def __init__(self, pipe, limit: int, keep_tail: bool = False):
        self.data = bytearray()
        self.overflow = False
        self._pipe, self._limit, self._tail = pipe, limit, keep_tail
        self._thread = threading.Thread(target=self._run, daemon=True)
        self._thread.start()

    def _run(self):
        try:
            while True:
                chunk = self._pipe.read1(65536) if hasattr(self._pipe, "read1") else self._pipe.read(65536)
                if not chunk:
                    break
                self.data += chunk
                if len(self.data) > self._limit:
                    if self._tail:
                        del self.data[: len(self.data) - self._limit]
                    else:
                        self.overflow = True
                        del self.data[self._limit:]
                        # keep draining (discarding) so the child is not blocked
        except (OSError, ValueError):
            pass
        finally:
            try:
                self._pipe.close()
            except OSError:
                pass

    def join(self):
        self._thread.join(timeout=15)


def _kill(proc: subprocess.Popen) -> None:
    try:
        proc.kill()
    except OSError:
        pass
    try:
        proc.wait(timeout=10)
    except Exception:
        pass


def _dir_size(path: str) -> int:
    total = 0
    try:
        with os.scandir(path) as it:
            for entry in it:
                try:
                    if entry.is_file(follow_symlinks=False):
                        total += entry.stat(follow_symlinks=False).st_size
                except OSError:
                    continue
    except OSError:
        pass
    return total


def parse_output(raw: bytes):
    text = raw.decode("utf-8", "replace").strip()
    if not text:
        return None
    try:
        return json.loads(text)
    except ValueError:
        pass
    # Tolerate leading noise: take the last line that parses as JSON.
    for line in reversed(text.splitlines()):
        line = line.strip()
        if line.startswith("{"):
            try:
                return json.loads(line)
            except ValueError:
                continue
    return None
