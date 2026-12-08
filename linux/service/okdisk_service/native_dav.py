"""Own one native WebDAV child and its private, inherited control channel."""

from __future__ import annotations

import logging
import os
import socket
import subprocess
import threading

log = logging.getLogger("okdisk.share")
READY_TIMEOUT = 10.0
ACK_TIMEOUT = 1.0
# For disable/rebind while okdiskd keeps running. Daemon shutdown can cut this
# short after its own --shutdown-grace (or a second signal).
RETIRE_TIMEOUT = 180.0


class NativeDavError(Exception):
    pass


class NativeDavServer:
    def __init__(self, app, cfg: dict, binary: str):
        self.app = app
        self.cfg = cfg
        self.binary = binary
        self._control = None
        self._process = None
        self._retiring = threading.Event()

    def start(self) -> None:
        """Bind once, hand off that listener, and return only after READY."""
        family = socket.AF_INET6 if ":" in self.cfg["host"] else socket.AF_INET
        with socket.socket(family, socket.SOCK_STREAM) as listener:
            listener.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
            if family == socket.AF_INET6:
                listener.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            listener.bind((self.cfg["host"], self.cfg["port"]))
            listener.listen(socket.SOMAXCONN)
            try:
                self._launch(listener)
            except BaseException:
                self.abort()
                raise

    def _launch(self, listener: socket.socket) -> None:
        try:
            self._control, peer = socket.socketpair()
            with peer:
                fds = (listener.fileno(), peer.fileno())
                cmd = [self.binary, "--state", self.app.cli.state, "--ctl", self.app.cli.binary,
                       "--max-bytes", str(self.app.budget.max_temp_bytes),
                       "--listen-fd", str(fds[0]), "--control-fd", str(fds[1])]
                if self.cfg["writable"]:
                    cmd.append("--writable")
                env = {"PATH": "/usr/bin:/bin", "LANG": "C.UTF-8", "LC_ALL": "C.UTF-8",
                       "TMPDIR": self.app.budget.tmp_dir}
                self._process = subprocess.Popen(cmd, pass_fds=fds, env=env,
                                                 stdin=subprocess.DEVNULL, start_new_session=True)
            # Only the child owns the listener now. In particular, draining a child
            # must release its port even while its workers still have work to finish.
            listener.close()
            self._control.settimeout(READY_TIMEOUT)
            if self._control.recv(1) != b"!":
                raise NativeDavError(self.failure() or "did not send READY (!)")
            if error := self.failure():
                raise NativeDavError(error)
            self._control.settimeout(ACK_TIMEOUT)
        except (FileNotFoundError, PermissionError) as exc:
            raise NativeDavError(f"{exc}; install an executable okdisk-dav, set OKDISK_DAV_BINARY, "
                                 "or select the Python backend") from exc
        except socket.timeout as exc:
            raise NativeDavError("timed out waiting for READY (!)") from exc
        except OSError as exc:
            raise NativeDavError(str(exc)) from exc
        try:
            threading.Thread(target=self._reap, name="okdisk-dav-reap", daemon=True).start()
        except RuntimeError as exc:
            raise NativeDavError(f"could not start native WebDAV child reaper: {exc}") from exc

    def failure(self) -> str | None:
        code = self._process.poll() if self._process is not None else None
        return f"native WebDAV child exited (status {code})" if code is not None else None

    def _command(self, command: bytes) -> None:
        action = command.decode("ascii")
        try:
            self._control.sendall(command)
            if self._control.recv(1) == b"=":
                return
        except OSError as exc:
            raise NativeDavError(f"native WebDAV command {action} failed: {exc}") from exc
        raise NativeDavError(self.failure() or f"native WebDAV command {action} was not acknowledged")

    def set_writable(self, writable: bool) -> None:
        self._command(b"W" if writable else b"R")
        if error := self.failure():
            raise NativeDavError(error)

    def begin_drain(self) -> None:
        if self._control is not None:
            try:
                if not self.failure():
                    self._command(b"D")
            except NativeDavError as exc:
                log.warning("%s; closing native WebDAV control channel to drain", exc)
            finally:
                self._close_control()  # EOF is the fallback if D failed (also works on parent death)
                self._retiring.set()

    def stop(self) -> None:
        self.begin_drain()

    def active_requests(self) -> int:
        # The control protocol has no request counter. Treat an unreaped child
        # as one outstanding unit of work, so daemon drain waits for actual exit.
        return int(self._process is not None and self._process.poll() is None)

    def _close_control(self) -> None:
        if self._control is not None:
            self._control.close()
            self._control = None

    def _reap(self) -> None:
        # Reap unexpected exits even if nobody queries /api/share. Once asked to
        # retire, also bound the time a wedged, replaced child can linger.
        proc = self._process
        while proc.poll() is None:
            if self._retiring.wait(0.2):
                try:
                    proc.wait(timeout=RETIRE_TIMEOUT)
                except subprocess.TimeoutExpired:
                    log.warning("native WebDAV child %d did not drain; killing it", proc.pid)
                    proc.kill()
                    proc.wait()
                return

    def abort(self) -> None:
        """Fail closed on uncertain writable state or after the shutdown deadline."""
        self._close_control()
        self._retiring.set()
        if self._process is not None:
            if self._process.poll() is None:
                self._process.kill()
            self._process.wait()
