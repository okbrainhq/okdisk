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
import socket
import threading

from .config import DEFAULT_SHARE
from .dav import DavServer
from .listener import ListenerError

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
        self._server = None       # the live DavServer
        self._retired: list = []  # stopped servers whose requests may still be finishing
        self._cfg = None
        self._closing = False
        self.last_error = None

    # ---- internals --------------------------------------------------------
    def _bind(self, cfg: dict) -> DavServer:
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
        log.info("network share listening on http://%s:%s/ (%s)", cfg["host"], cfg["port"],
                 "read-write" if cfg["writable"] else "read-only")
        return server

    def _serve(self, server: DavServer, cfg: dict) -> None:
        self._server, self._cfg = server, cfg

    def _stop_current(self) -> None:
        if self._server is not None:
            self._server.begin_drain()
            self._server.stop()  # in-flight requests finish on their own threads
            self._retired = [s for s in self._retired if s.active_requests()]
            if self._server.active_requests():
                self._retired.append(self._server)
        self._server, self._cfg = None, None

    def _persist(self, cfg: dict) -> None:
        try:
            self.app.config.set_share(cfg)
        except Exception as exc:
            raise ShareError("persist_failed", f"could not save share config: {exc}")

    def _status_locked(self) -> dict:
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
        """Validate, bind the new socket, persist, then switch.

        On any failure the running share and the saved config are unchanged.
        """
        with self._lock:
            if self._closing:
                raise ShareError("shutting_down", "the service is shutting down")
            cfg = validate(requested, self.admin_port)

            if not cfg["enabled"]:
                self._persist(cfg)
                self._stop_current()
                self.last_error = None
                return self._status_locked()

            server = self._server
            if server is not None and (self._cfg["host"], self._cfg["port"]) == (cfg["host"], cfg["port"]):
                # Same address: keep the bound socket and swap settings only after they are saved.
                self._persist(cfg)
                server.set_writable(cfg["writable"])
                self._cfg = cfg
                self.last_error = None
                return self._status_locked()

            new_server = self._bind(cfg)
            try:
                self._persist(cfg)
            except ShareError:
                new_server.stop()
                raise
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
            servers = list(self._retired) + ([self._server] if self._server is not None else [])
            for server in servers:
                server.begin_drain()
            if self._server is not None:
                self._server.stop()
            self._retired = []
            self._server, self._cfg = None, None
            return servers

    def stop(self) -> None:
        with self._lock:
            self._closing = True
            self._stop_current()
            self._retired = []
