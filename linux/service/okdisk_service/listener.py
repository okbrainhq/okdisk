"""User listener lifecycle: validation, bind-before-persist and rollback."""

from __future__ import annotations

import ipaddress
import logging
import os
import ssl
import threading

from .config import DEFAULT_LISTENER
from .httpbase import BoundedServer
from .userapi import UserApiHandler

log = logging.getLogger("okdisk.listener")

MAX_UPLOAD_CAP = 1 << 40  # 1 TiB


class ListenerError(Exception):
    def __init__(self, code: str, message: str):
        super().__init__(message)
        self.code = code
        self.message = message


def validate(cfg: dict, admin_port: int) -> dict:
    out = dict(DEFAULT_LISTENER)
    unknown = set(cfg) - set(DEFAULT_LISTENER)
    if unknown:
        raise ListenerError("invalid_argument", f"unknown fields: {sorted(unknown)}")
    out.update(cfg)
    if not isinstance(out["enabled"], bool):
        raise ListenerError("invalid_argument", "enabled must be a boolean")
    try:
        ip = ipaddress.ip_address(str(out["host"]))
    except ValueError:
        raise ListenerError("invalid_argument", "host must be an IP address literal")
    out["host"] = str(ip)
    port = out["port"]
    if not isinstance(port, int) or isinstance(port, bool) or not 1 <= port <= 65535:
        raise ListenerError("invalid_argument", "port must be 1-65535")
    if port == admin_port and (ip.is_loopback or ip.is_unspecified):
        raise ListenerError("invalid_argument", "port collides with the admin listener")
    for key in ("tls_cert", "tls_key"):
        val = out[key] or ""
        if not isinstance(val, str):
            raise ListenerError("invalid_argument", f"{key} must be a path")
        if val and not os.path.isabs(val):
            raise ListenerError("invalid_argument", f"{key} must be an absolute path")
        out[key] = val
    if bool(out["tls_cert"]) != bool(out["tls_key"]):
        raise ListenerError("invalid_argument", "tls_cert and tls_key must be set together")
    if not ip.is_loopback and not out["tls_cert"]:
        raise ListenerError("tls_required", "TLS (tls_cert + tls_key) is required on non-loopback addresses")
    mub = out["max_upload_bytes"]
    if not isinstance(mub, int) or isinstance(mub, bool) or not 1 <= mub <= MAX_UPLOAD_CAP:
        raise ListenerError("invalid_argument", "max_upload_bytes out of range")
    hosts = out["allowed_hosts"]
    if not isinstance(hosts, list) or not all(isinstance(h, str) and h and len(h) <= 253 for h in hosts):
        raise ListenerError("invalid_argument", "allowed_hosts must be a list of hostnames")
    out["allowed_hosts"] = [h.lower() for h in hosts]
    return out


def make_tls_context(cfg: dict) -> ssl.SSLContext | None:
    if not cfg["tls_cert"]:
        return None
    ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
    ctx.minimum_version = ssl.TLSVersion.TLSv1_2
    try:
        ctx.load_cert_chain(cfg["tls_cert"], cfg["tls_key"])
    except (OSError, ssl.SSLError) as exc:
        raise ListenerError("tls_invalid", f"cannot load TLS certificate/key: {exc}")
    return ctx


class UserListener:
    """Owns the (optional) user API server."""

    def __init__(self, app, admin_port: int):
        self.app = app
        self.admin_port = admin_port
        self._lock = threading.Lock()
        self._server: BoundedServer | None = None
        self._thread: threading.Thread | None = None
        self._cfg: dict | None = None
        self._closing = False
        self._retired: list[BoundedServer] = []  # stopped servers whose requests may still run
        self.last_error: str | None = None

    # ---- internals ----------------------------------------------------
    def _bind(self, cfg: dict, ctx: ssl.SSLContext | None) -> BoundedServer:
        try:
            server = BoundedServer((cfg["host"], cfg["port"]), UserApiHandler, ssl_context=ctx,
                                  max_connections=self.app.max_connections)
        except OSError as exc:
            raise ListenerError("bind_failed", f"cannot bind {cfg['host']}:{cfg['port']}: {exc.strerror or exc}")
        server.app = self.app
        server.listener_cfg = cfg
        return server

    def _serve(self, server: BoundedServer, cfg: dict):
        log.warning("user API listening on %s:%s WITHOUT authentication: anyone who can reach it has "
                    "full read/write/delete access to every dir", cfg["host"], cfg["port"])
        thread = threading.Thread(target=server.serve_forever, kwargs={"poll_interval": 0.2},
                                  name="user-listener", daemon=True)
        thread.start()
        self._server, self._thread, self._cfg = server, thread, cfg

    def _stop_current(self):
        if self._server is not None:
            self._server.retired = True  # open keep-alive connections get no further requests
            self._server.shutdown()
            self._server.server_close()
            # keep it while requests accepted on it are still running, so shutdown can await them
            self._retired = [s for s in self._retired if s.active_requests()] + [self._server]
        self._server, self._thread, self._cfg = None, None, None

    # ---- public -------------------------------------------------------
    def start_from_config(self) -> None:
        """Start using the persisted config (daemon startup). Errors are recorded, not raised."""
        with self._lock:
            if self._closing:
                return
            try:
                cfg = validate(self.app.config.listener(), self.admin_port)
                if cfg["enabled"]:
                    self._serve(self._bind(cfg, make_tls_context(cfg)), cfg)
                self.last_error = None
            except ListenerError as exc:
                self.last_error = exc.message
                log.error("user listener not started: %s", exc.message)

    def apply(self, requested: dict) -> dict:
        """Validate, load TLS, bind the new socket, persist, then switch.
        On any failure the running listener and the saved config are unchanged."""
        with self._lock:
            if self._closing:
                raise ListenerError("shutting_down", "the service is shutting down")
            cfg = validate(requested, self.admin_port)

            if not cfg["enabled"]:
                self._persist(cfg)
                self._stop_current()
                self.last_error = None
                return self.status_locked()

            ctx = make_tls_context(cfg)
            server = self._server
            if server is not None and (self._cfg["host"], self._cfg["port"]) == (cfg["host"], cfg["port"]):
                # Same address: keep the bound socket; swap settings only after they are saved.
                self._persist(cfg)
                server.reconfigure(ctx, listener_cfg=cfg)  # also retires older connections
                self._cfg = cfg
                self.last_error = None
                return self.status_locked()

            new_server = self._bind(cfg, ctx)
            try:
                self._persist(cfg)
            except ListenerError:
                new_server.server_close()
                raise
            self._stop_current()
            self._serve(new_server, cfg)
            self.last_error = None
            return self.status_locked()

    def _persist(self, cfg: dict) -> None:
        try:
            self.app.config.set_listener(cfg)
        except Exception as exc:
            raise ListenerError("persist_failed", f"could not save listener config: {exc}")

    def status_locked(self) -> dict:
        running = self._server is not None
        out = {"running": running, "error": self.last_error}
        if running:
            host, port = self._server.server_address[:2]
            out.update({"host": host, "port": port, "tls": self._server.ssl_context is not None})
        return out

    def status(self) -> dict:
        with self._lock:
            return self.status_locked()

    def drain(self) -> list[BoundedServer]:
        """Daemon shutdown: stop accepting, refuse new requests on open connections, and never
        start again. Returns the current server and any retired ones (after a listener change or
        disable), so requests still running on them can be awaited before stop()."""
        with self._lock:
            self._closing = True
            servers = list(self._retired) + ([self._server] if self._server is not None else [])
            for server in servers:
                server.begin_drain()
            if self._server is not None:
                self._server.shutdown()
                self._server.server_close()  # new connections are refused at once instead of queueing
            return servers

    def stop(self):
        with self._lock:
            self._closing = True
            self._stop_current()
