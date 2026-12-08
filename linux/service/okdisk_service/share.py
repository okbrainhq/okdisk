"""Network-share lifecycle: validation, bind-before-persist and rollback.

The share is plain HTTP without authentication, exactly like the user API: loopback by default,
or one specific LAN address on a trusted network. It exposes every live dir; changes (upload,
rename, delete) stay refused until the admin also enables ``writable``. There is no SMB daemon
involved: macOS only serves SMB as a root system service over a real filesystem tree, so the
mountable protocol here is WebDAV (see ``dav.py``).
"""

from __future__ import annotations

import ipaddress
import logging
import os
import socket
import threading

from .config import DEFAULT_SHARE
from .dav import DavServer
from .listener import ListenerError
from .native_dav import NativeDavError, NativeDavServer

log = logging.getLogger("okdisk.share")


class ShareError(ListenerError):
    """Same shape as ListenerError so the admin dispatcher reports it unchanged."""


def validate(cfg: dict, admin_port: int) -> dict:
    cfg = dict(cfg)
    out = dict(DEFAULT_SHARE)
    unknown = set(cfg) - set(DEFAULT_SHARE)
    if unknown:
        raise ShareError("invalid_argument", f"unknown fields: {sorted(unknown)}")
    out.update(cfg)
    if not isinstance(out["enabled"], bool):
        raise ShareError("invalid_argument", "enabled must be a boolean")
    if not isinstance(out["writable"], bool):
        raise ShareError("invalid_argument", "writable must be a boolean")
    try:
        ip = ipaddress.ip_address(str(out["host"]))
    except ValueError:
        raise ShareError("invalid_argument", "host must be an IP address literal")
    out["host"] = str(ip)
    port = out["port"]
    if not isinstance(port, int) or isinstance(port, bool) or not 1 <= port <= 65535:
        raise ShareError("invalid_argument", "port must be 1-65535")
    if port == admin_port and (ip.is_loopback or ip.is_unspecified):
        raise ShareError("invalid_argument", "port collides with the admin site")
    return out


class ShareListener:
    """Owns the optional WebDAV listener."""

    def __init__(self, app, admin_port: int):
        self.app = app
        self.admin_port = admin_port
        self._lock = threading.Lock()
        self._backend = os.environ.get("OKDISK_DAV_BACKEND", "python")
        override = os.environ.get("OKDISK_DAV_BINARY")
        self._native_binary = os.path.abspath(override) if override else os.path.join(
            os.path.dirname(app.cli.binary), "okdisk-dav")
        self._server = None       # the live Python or native DAV server
        self._retired: list = []  # stopped servers whose requests may still be finishing
        self._cfg = None
        self._closing = False
        self.last_error = None

    # ---- internals --------------------------------------------------------
    def _bind(self, cfg: dict) -> DavServer | NativeDavServer:
        if self._backend == "native":
            server = NativeDavServer(self.app, cfg, self._native_binary)
            try:
                server.start()
            except OSError as exc:
                raise ShareError("bind_failed", f"cannot bind http://{cfg['host']}:{cfg['port']}: {exc}") from exc
            except NativeDavError as exc:
                raise ShareError("start_failed", f"cannot start native WebDAV ({self._native_binary}): {exc}") from exc
            return server
        if self._backend != "python":
            raise ShareError("start_failed", "OKDISK_DAV_BACKEND must be 'python' or 'native'")
        # Fail fast (and with our own message) when the address is already taken.
        probe = socket.socket(socket.AF_INET6 if ":" in cfg["host"] else socket.AF_INET, socket.SOCK_STREAM)
        try:
            probe.bind((cfg["host"], int(cfg["port"])))
        except OSError as exc:
            raise ShareError("bind_failed", f"cannot bind http://{cfg['host']}:{cfg['port']}: {exc}")
        finally:
            probe.close()
        server = DavServer(self.app, cfg)
        try:
            server.start()
        except OSError as exc:
            raise ShareError("bind_failed", f"cannot bind http://{cfg['host']}:{cfg['port']}: {exc}")
        return server

    def _serve(self, server: DavServer | NativeDavServer, cfg: dict) -> None:
        self._server, self._cfg = server, cfg
        log.info("network share listening on http://%s:%s/ (%s, %s)", cfg["host"], cfg["port"],
                 "read-write" if cfg["writable"] else "read-only", self._backend)

    def _retire(self, server: DavServer | NativeDavServer) -> None:
        server.begin_drain()
        server.stop()
        self._retired = [s for s in self._retired if s.active_requests()]
        if server.active_requests():
            self._retired.append(server)

    def _stop_current(self) -> None:
        if self._server is not None:
            self._retire(self._server)
        self._server, self._cfg = None, None

    @staticmethod
    def _failure(server) -> str | None:
        return server.failure() if isinstance(server, NativeDavServer) else None

    def _check_current(self) -> None:
        if error := self._failure(self._server):
            self._stop_current()
            self.last_error = error
            log.error("%s", error)

    def _persist(self, cfg: dict) -> None:
        try:
            self.app.config.set_share(cfg)
        except Exception as exc:
            raise ShareError("persist_failed", f"could not save share config: {exc}")

    def _restore(self, old: dict, error: ShareError) -> None:
        try:
            self._persist(old)
        except ShareError as exc:
            self.last_error = f"{error.message}; rollback failed: {exc.message}"
            log.error("%s", self.last_error)
            raise ShareError("persist_failed", self.last_error) from exc

    def _status_locked(self) -> dict:
        self._check_current()
        running = self._server is not None
        out = {"running": running, "error": self.last_error, "writable": bool(self._cfg["writable"]) if running else False}
        if running:
            out.update({"host": self._cfg["host"], "port": int(self._cfg["port"])})
        return out

    # ---- public -----------------------------------------------------------
    def start_from_config(self) -> None:
        """Start using the persisted config (daemon startup). Errors are recorded, not raised."""
        with self._lock:
            if self._closing:
                return
            try:
                cfg = validate(self.app.config.share(), self.admin_port)
                if cfg["enabled"]:
                    self._serve(self._bind(cfg), cfg)
                self.last_error = None
            except ShareError as exc:
                self.last_error = exc.message
                log.error("network share not started: %s", exc.message)

    def apply(self, requested: dict) -> dict:
        """Validate, bind/start a replacement, persist, then switch."""
        with self._lock:
            if self._closing:
                raise ShareError("shutting_down", "the service is shutting down")
            cfg = validate(requested, self.admin_port)

            if not cfg["enabled"]:
                self._persist(cfg)
                self._stop_current()
                self.last_error = None
                return self._status_locked()

            self._check_current()
            server = self._server
            if server is not None and (self._cfg["host"], self._cfg["port"]) == (cfg["host"], cfg["port"]):
                # Keep the socket and apply the runtime change only after saving.
                old = self.app.config.share()
                self._persist(cfg)
                try:
                    server.set_writable(cfg["writable"])
                except NativeDavError as exc:
                    # Without an ACK we cannot trust the old OR the new write mode.
                    server.abort()
                    self._server, self._cfg = None, None
                    self.last_error = str(exc)
                    error = ShareError("reconfigure_failed", self.last_error)
                    self._restore(old, error)
                    raise error from exc
                self._cfg = cfg
                self.last_error = None
                return self._status_locked()

            old = self.app.config.share()
            new_server = self._bind(cfg)
            try:
                self._persist(cfg)
            except ShareError:
                self._retire(new_server)
                raise
            if failure := self._failure(new_server):
                self._retire(new_server)
                error = ShareError("start_failed", failure)
                self._restore(old, error)
                raise error
            self._stop_current()
            self._serve(new_server, cfg)
            self.last_error = None
            return self._status_locked()

    def status(self) -> dict:
        with self._lock:
            return self._status_locked()

    def drain(self) -> list:
        """Daemon shutdown: refuse new work, stop accepting, and hand back the servers."""
        with self._lock:
            self._closing = True
            self._stop_current()
            # Keep the retiring native children until Service.close(), which
            # follows the grace wait and must enforce its deadline.
            return list(self._retired)

    def stop(self) -> None:
        with self._lock:
            self._closing = True
            self._stop_current()
            for server in self._retired:
                if isinstance(server, NativeDavServer):
                    server.abort()
            self._retired = []
