"""Service-owned configuration (listener settings, user API tokens, admin token).

Stored in ``SERVICE_DIR`` (never inside the core state). All writes are atomic
(temp file + fsync + rename) with 0600 permissions.
"""

from __future__ import annotations

import copy
import datetime as _dt
import hashlib
import hmac
import json
import os
import secrets
import tempfile
import threading

DEFAULT_MAX_UPLOAD = 1024 * 1024 * 1024  # 1 GiB

DEFAULT_LISTENER = {
    "enabled": False,
    "host": "127.0.0.1",
    "port": 8771,
    "tls_cert": "",
    "tls_key": "",
    "max_upload_bytes": DEFAULT_MAX_UPLOAD,
    "allowed_hosts": [],
}


def now_iso() -> str:
    return _dt.datetime.now(_dt.timezone.utc).replace(microsecond=0).isoformat().replace("+00:00", "Z")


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
        dfd = os.open(directory, os.O_RDONLY)
        try:
            os.fsync(dfd)
        finally:
            os.close(dfd)
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise


def hash_token(token: str) -> str:
    return hashlib.sha256(token.encode("utf-8")).hexdigest()


class ServiceConfig:
    def __init__(self, service_dir: str):
        self.dir = os.path.abspath(service_dir)
        os.makedirs(self.dir, mode=0o700, exist_ok=True)
        os.chmod(self.dir, 0o700)
        self.path = os.path.join(self.dir, "service.json")
        self.token_path = os.path.join(self.dir, "admin.token")
        self._lock = threading.RLock()
        self._data = self._load()
        self.admin_token = self._load_admin_token()

    # ---- persistence -------------------------------------------------
    def _load(self) -> dict:
        data: dict = {"version": 1, "user_listener": dict(DEFAULT_LISTENER), "user_tokens": []}
        try:
            with open(self.path, "rb") as fh:
                loaded = json.loads(fh.read().decode("utf-8"))
        except FileNotFoundError:
            return data
        if isinstance(loaded.get("user_listener"), dict):
            listener = dict(DEFAULT_LISTENER)
            listener.update({k: v for k, v in loaded["user_listener"].items() if k in DEFAULT_LISTENER})
            data["user_listener"] = listener
        if isinstance(loaded.get("user_tokens"), list):
            data["user_tokens"] = [t for t in loaded["user_tokens"] if isinstance(t, dict) and "sha256" in t]
        return data

    def _write(self, data: dict) -> None:
        """Persist ``data``. Separate method so tests can inject failures."""
        atomic_write(self.path, json.dumps(data, indent=2, sort_keys=True).encode("utf-8"))

    def _load_admin_token(self) -> str:
        try:
            with open(self.token_path, "r", encoding="utf-8") as fh:
                token = fh.read().strip()
            if len(token) >= 32:
                os.chmod(self.token_path, 0o600)
                return token
        except FileNotFoundError:
            pass
        token = secrets.token_urlsafe(32)
        atomic_write(self.token_path, (token + "\n").encode("utf-8"))
        return token

    # ---- listener ----------------------------------------------------
    def listener(self) -> dict:
        with self._lock:
            return copy.deepcopy(self._data["user_listener"])

    def set_listener(self, listener: dict) -> None:
        """Persist a new listener config; raises on failure without changing memory."""
        with self._lock:
            new = copy.deepcopy(self._data)
            new["user_listener"] = copy.deepcopy(listener)
            self._write(new)
            self._data = new

    # ---- user tokens -------------------------------------------------
    def list_tokens(self) -> list[dict]:
        with self._lock:
            return [{k: t.get(k) for k in ("id", "name", "created_at")} for t in self._data["user_tokens"]]

    def create_token(self, name: str) -> tuple[dict, str]:
        token = "okd_" + secrets.token_urlsafe(32)
        record = {"id": secrets.token_hex(6), "name": name, "created_at": now_iso(), "sha256": hash_token(token)}
        with self._lock:
            new = copy.deepcopy(self._data)
            new["user_tokens"].append(record)
            self._write(new)
            self._data = new
        return {k: record[k] for k in ("id", "name", "created_at")}, token

    def revoke_token(self, token_id: str) -> bool:
        with self._lock:
            new = copy.deepcopy(self._data)
            before = len(new["user_tokens"])
            new["user_tokens"] = [t for t in new["user_tokens"] if t.get("id") != token_id]
            if len(new["user_tokens"]) == before:
                return False
            self._write(new)
            self._data = new
            return True

    def check_user_token(self, token: str) -> dict | None:
        if not token or len(token) > 256:
            return None
        digest = hash_token(token)
        found = None
        with self._lock:
            for record in self._data["user_tokens"]:
                # Compare every record so timing does not leak position.
                if hmac.compare_digest(digest, record.get("sha256", "")):
                    found = record
        return found
