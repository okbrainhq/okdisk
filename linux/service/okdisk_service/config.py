"""Service-owned configuration (user listener and network share settings).

Stored in ``SERVICE_DIR`` (never inside the core state). All writes are atomic
(temp file + fsync + rename) with 0600 permissions.

There are no credentials and no TLS: the admin site is reachable only on 127.0.0.1, the
user API is plain HTTP without authentication, on the configured address, and the WebDAV
share is the same with an optional read-write switch.
Configs written by earlier versions are migrated on load:

* ``version`` 1 (an ``admin.token`` file and hashed ``user_tokens``): the obsolete credentials
  are dropped and a previously enabled user listener is switched OFF (it used to be protected by
  bearer tokens) until a local admin explicitly re-enables it.
* ``version`` 2 with ``tls_cert``/``tls_key``: the TLS settings are dropped and the listener keeps
  its address and enabled state, now serving plain HTTP. Never fatal: if the cleaned config
  cannot be saved, the in-memory config is used and the rewrite is retried at the next start.
"""

from __future__ import annotations

import copy
import json
import logging
import os
import tempfile
import threading

log = logging.getLogger("okdisk.config")

CONFIG_VERSION = 2
LEGACY_ADMIN_TOKEN = "admin.token"  # written by earlier versions; removed after migration
LEGACY_NOTICE = ("The user API listener was disabled during the upgrade: earlier versions required "
                 "bearer tokens, which no longer exist. Re-enable it here when you are ready.")

# Listener keys of earlier versions that are dropped on load (TLS was removed).
LEGACY_LISTENER_KEYS = ("tls_cert", "tls_key")

DEFAULT_MAX_UPLOAD = 1024 * 1024 * 1024  # 1 GiB

DEFAULT_LISTENER = {
    "enabled": False,
    "host": "127.0.0.1",
    "port": 8771,
    "max_upload_bytes": DEFAULT_MAX_UPLOAD,
    "allowed_hosts": [],
}

# Network share (WebDAV) the dirs can be mounted from another Mac or Linux box with. Off by
# default and read-only by default: it is plain HTTP without authentication, like the user API.
DEFAULT_SHARE = {
    "enabled": False,
    "host": "127.0.0.1",
    "port": 8773,
    "writable": False,
    "backend": "native",
}


class _ReplacedError(OSError):
    """rename succeeded, but durability of the new directory entry is uncertain."""


def atomic_write(path: str, data: bytes, mode: int = 0o600) -> None:
    directory = os.path.dirname(path) or "."
    fd, tmp = tempfile.mkstemp(prefix=".tmp-", dir=directory)
    try:
        os.fchmod(fd, mode)
        with os.fdopen(fd, "wb") as fh:
            fh.write(data)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, path)
        try:
            dfd = os.open(directory, os.O_RDONLY)
            try:
                os.fsync(dfd)
            finally:
                os.close(dfd)
        except OSError as exc:
            raise _ReplacedError(str(exc)) from exc
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise


class ServiceConfig:
    def __init__(self, service_dir: str):
        self.dir = os.path.abspath(service_dir)
        os.makedirs(self.dir, mode=0o700, exist_ok=True)
        os.chmod(self.dir, 0o700)
        self.path = os.path.join(self.dir, "service.json")
        self._lock = threading.RLock()
        self.migration_error: str | None = None
        self.dropped_tls = False  # the loaded config had TLS settings (now ignored)
        self._initial_backend = os.environ.get("OKDISK_DAV_BACKEND", DEFAULT_SHARE["backend"])
        self._data, legacy = self._load()
        if legacy:
            self._migrate()
        elif self.dropped_tls:
            self._drop_tls()

    # ---- persistence -------------------------------------------------
    def _load(self) -> tuple[dict, bool]:
        """Return (config, needs_migration). The in-memory result is always safe to use: a legacy
        enabled listener is already switched off here, before anything could bind it."""
        data: dict = {"version": CONFIG_VERSION, "user_listener": dict(DEFAULT_LISTENER),
                      "share": dict(DEFAULT_SHARE)}
        # Do not turn the initial default into a persisted choice on unrelated saves.
        del data["share"]["backend"]
        legacy_token = os.path.lexists(os.path.join(self.dir, LEGACY_ADMIN_TOKEN))
        try:
            with open(self.path, "rb") as fh:
                loaded = json.loads(fh.read().decode("utf-8"))
        except FileNotFoundError:
            return data, legacy_token
        if not isinstance(loaded, dict):
            raise ValueError(f"{self.path}: expected a JSON object")
        if isinstance(loaded.get("user_listener"), dict):
            self.dropped_tls = any(k in loaded["user_listener"] for k in LEGACY_LISTENER_KEYS)
            listener = dict(DEFAULT_LISTENER)
            listener.update({k: v for k, v in loaded["user_listener"].items() if k in DEFAULT_LISTENER})
            data["user_listener"] = listener
        if isinstance(loaded.get("share"), dict):
            # An optional section: its absence is not a migration, and unknown keys are dropped.
            data["share"].update({k: v for k, v in loaded["share"].items() if k in DEFAULT_SHARE})
        if isinstance(loaded.get("notice"), str):
            data["notice"] = loaded["notice"]
        current = loaded.get("version") == CONFIG_VERSION and "user_tokens" not in loaded
        if not current:
            # Written by an earlier (token-authenticated) version, or of unknown provenance: never
            # reopen its listener without authentication behind the operator's back.
            if data["user_listener"].get("enabled") is not False:
                data["user_listener"]["enabled"] = False
                data["notice"] = LEGACY_NOTICE
        return data, (not current) or legacy_token

    def _migrate(self) -> None:
        """Persist the migrated (credential-free, listener-disabled) config, then remove the
        obsolete admin token file. If saving fails, the listener stays disabled in memory and the
        migration is retried at the next start; the token file is only removed after a save."""
        try:
            self._write(self._data)
        except Exception as exc:
            self.migration_error = f"could not save migrated service config: {exc}"
            log.error("%s (the user listener stays disabled)", self.migration_error)
            return
        token = os.path.join(self.dir, LEGACY_ADMIN_TOKEN)
        try:
            os.unlink(token)  # a symlink is removed, never followed
            log.info("removed obsolete %s", token)
        except FileNotFoundError:
            pass
        except OSError as exc:
            log.warning("could not remove obsolete %s: %s (it is no longer used)", token, exc)
        if self._data.get("notice"):
            log.warning("user listener disabled by upgrade: token authentication was removed; "
                        "re-enable it explicitly in the admin site")

    def _drop_tls(self) -> None:
        """Rewrite a TLS-era (version 2) config without its TLS keys. Failure is only logged:
        the in-memory config is already clean, and the rewrite is retried at the next start."""
        try:
            self._write(self._data)
        except Exception as exc:
            log.warning("could not rewrite %s without its TLS settings: %s (they are ignored)",
                        self.path, exc)
            return
        log.info("removed obsolete TLS settings from %s; the user listener serves plain HTTP",
                 self.path)

    def _write(self, data: dict) -> None:
        """Persist ``data``. Separate method so tests can inject failures."""
        atomic_write(self.path, json.dumps(data, indent=2, sort_keys=True).encode("utf-8"))

    # ---- listener ----------------------------------------------------
    def listener(self) -> dict:
        with self._lock:
            return copy.deepcopy(self._data["user_listener"])

    def notice(self) -> str | None:
        with self._lock:
            return self._data.get("notice")

    def set_listener(self, listener: dict) -> None:
        """Persist a new listener config; raises on failure without changing memory.
        An explicit change by the admin clears the upgrade notice."""
        with self._lock:
            new = copy.deepcopy(self._data)
            new["version"] = CONFIG_VERSION
            new["user_listener"] = copy.deepcopy(listener)
            new.pop("notice", None)
            self._write(new)
            self._data = new

    # ---- network share (WebDAV) ---------------------------------------
    def share(self) -> dict:
        with self._lock:
            share = copy.deepcopy(self._data["share"])
            share.setdefault("backend", self._initial_backend)
            return share

    def set_share(self, share: dict) -> None:
        """Persist a new share config; raises on failure without changing memory."""
        with self._lock:
            new = copy.deepcopy(self._data)
            new["version"] = CONFIG_VERSION
            new["share"] = copy.deepcopy(share)
            try:
                self._write(new)
            except _ReplacedError as exc:
                # The candidate is already visible to a restart. Put the prior
                # settings back, under the config lock (including other settings).
                try:
                    self._write(self._data)
                except OSError as rollback:
                    raise OSError(f"{exc}; restoring saved share settings failed: {rollback}") from rollback
                raise
            self._data = new
