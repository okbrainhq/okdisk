"""File/dir/folder routes shared by the user API and the admin site.

The user listener serves them at ``/v1/...``; the admin site mirrors the same routes, with the same
semantics, at ``/admin/files/v1/...`` (it works while the user listener is off). Relative to the
prefix:

  GET    /v1/health                               -> {"ok": true}
  GET    /v1/dirs                                 -> {"dirs": [{id, name, replicas, ...}]}
  POST   /v1/dirs              {"name","replicas"} -> 201 core `mkdir`
  PATCH  /v1/dirs/<dir>        {"name"}            -> core `dir-rename DIR NAME`
  DELETE /v1/dirs/<dir>                           -> core `dir-delete DIR`
  GET    /v1/dirs/<dir>/capacity                 -> numeric snapshot for required replicas
  GET    /v1/dirs/<dir>/browse?path=P             -> {"entries": [{name, path, kind, size?}]}
  POST   /v1/dirs/<dir>/folders {"path"}           -> 201 core `folder-create DIR PATH`
  PATCH  /v1/dirs/<dir>/folders {"path","new_path"} -> core `folder-rename DIR PATH NEWPATH`
  DELETE /v1/dirs/<dir>/folders {"path"}           -> core `folder-delete DIR PATH` (JSON body)
  GET    /v1/dirs/<dir>/files                     -> core `list`
  PUT    /v1/dirs/<dir>/files/<path>              raw body -> core `put` or `put-if-absent`
  PATCH  /v1/dirs/<dir>/files/<path>              raw body -> core `write-at` or `resize`
  POST   /v1/dirs/<dir>/rmdir {"path"}             -> core `rmdir DIR PATH`
  POST   /v1/dirs/<dir>/move {"path","new_path"}  -> core `move DIR PATH NEWPATH`
  GET    /v1/dirs/<dir>/files/<path>              -> verified bytes (core `get` / `get-range`)
  DELETE /v1/dirs/<dir>/files/<path>              -> core `delete`

The bin (deleted items) is never reachable through these routes; it is admin-only (``admin.py``).
"""

from __future__ import annotations

import errno
import hashlib
import os
import re
import shutil
import stat
import tempfile
import threading
import urllib.parse
from dataclasses import dataclass

from .capacity import capacity
from .cli import CliError, NO_RETRY_CODES, PASSTHROUGH_ERROR_FIELDS, check_arg
from .httpbase import HttpError

DIR_ID_RE = re.compile(r"^[0-9a-f]{32}$")  # core ids: 32 lowercase hex
IDEMPOTENCY_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
BYTE_RANGE_RE = re.compile(r"([0-9]*)-([0-9]*)")
CHUNK = 1024 * 1024
MAX_PATH_BYTES = 1024
MAX_SEGMENT_BYTES = 255
MAX_NAME_BYTES = 255
MAX_FILE_BYTES = (1 << 63) - 1

# Allowed methods per route kind.
ROUTE_METHODS = {
    "health": ("GET",),
    "dirs": ("GET", "POST"),
    "dir": ("PATCH", "DELETE"),
    "browse": ("GET",),
    "capacity": ("GET",),
    "folders": ("POST", "PATCH", "DELETE"),
    "list": ("GET",),
    "file": ("GET", "PUT", "PATCH", "DELETE"),
    "move": ("POST",),
    "rmdir": ("POST",),
    "attrs": ("POST",),
}
# Fields of a core `status` dir that clients see (no store paths, nothing about the bin).
DIR_FIELDS = ("id", "name", "replicas", "generation", "state", "latest_unknown")
BROWSE_ENTRY_FIELDS = ("name", "path", "kind", "size", "sha256", "generation", "modified", "attrs")
BROWSE_TOP_FIELDS = ("generation", "latest_unknown", "degraded", "index_verified", "head_proven", "warnings")
ENTRY_KINDS = ("file", "folder")


@dataclass(frozen=True)
class Upload:
    dir_id: str
    path: str
    length: int
    reserve: int
    cap: int
    command: str
    number: int | None
    key: str | None
    digest: str | None
    generation: int | None
    attrs: str | None


def attrs_tuple(value: str) -> str:
    # Fixed-size wire tuple; see API.md. Validate before staging or calling the core.
    if not isinstance(value, str) or len(value) > 48:
        raise HttpError(400, "invalid_argument", "invalid attributes")
    fields = value.split(":")
    if len(fields) != 3 or any(not re.fullmatch(r"-?[0-9]{1,19}", v) for v in fields):
        raise HttpError(400, "invalid_argument", "invalid attributes")
    mode, atime, mtime = map(int, fields)
    if (value != f"{mode}:{atime}:{mtime}" or not -1 <= mode <= 0o777 or
        any(not -2 <= t < (1 << 32) * 10**9 for t in (atime, mtime)) or
        (mode, atime, mtime) == (-1, -1, -1)):
        raise HttpError(400, "invalid_argument", "invalid attributes")
    return value


class TransferBudget:
    """Bounds concurrent transfers and the bytes reserved in the temp dir."""

    def __init__(self, tmp_dir: str, max_transfers: int, max_temp_bytes: int, disk_reserve: int):
        self.tmp_dir = tmp_dir
        self.max_transfers = max_transfers
        self.max_temp_bytes = max_temp_bytes
        self.disk_reserve = disk_reserve
        self._lock = threading.Lock()
        self.active = 0
        self.reserved = 0

    def capacity_budget(self) -> tuple[int, int]:
        """Snapshot disk headroom and the remaining staging budget without reserving either."""
        with self._lock:
            remaining = max(0, self.max_temp_bytes - self.reserved) if self.active < self.max_transfers else 0
            return self.disk_reserve + self.reserved, remaining

    def check(self, nbytes: int) -> None:
        """Non-reserving check used before accepting an upload body."""
        with self._lock:
            self._check_locked(nbytes)

    def _check_locked(self, nbytes: int) -> None:
        if self.active >= self.max_transfers:
            raise HttpError(503, "busy", "too many concurrent transfers")
        if self.reserved + nbytes > self.max_temp_bytes:
            raise HttpError(503, "busy", "temporary space budget exhausted")
        free = shutil.disk_usage(self.tmp_dir).free
        if free - nbytes - self.reserved < self.disk_reserve:
            raise HttpError(507, "insufficient_storage", "not enough local temp space")

    def acquire(self, nbytes: int) -> None:
        with self._lock:
            self._check_locked(nbytes)
            self.active += 1
            self.reserved += nbytes

    def release(self, nbytes: int) -> None:
        with self._lock:
            self.active -= 1
            self.reserved -= nbytes


def cli_http_error(exc: CliError) -> HttpError:
    err = HttpError(exc.http_status, exc.code, str(exc))
    err.no_retry = exc.code in NO_RETRY_CODES  # type: ignore[attr-defined]
    payload = exc.payload if isinstance(exc.payload, dict) else {}
    extra = {k: payload[k] for k in PASSTHROUGH_ERROR_FIELDS
             if isinstance(payload.get(k), (str, int)) and not isinstance(payload.get(k), bool)}
    if extra:
        err.extra = extra  # type: ignore[attr-defined]
    return err


def check_segments(segments: list[str]) -> str:
    """Validate decoded path segments and join them into a core path."""
    for seg in segments:
        if any(0xD800 <= ord(c) <= 0xDFFF for c in seg):
            raise HttpError(400, "invalid_path", "path is not UTF-8")
        if seg in ("", ".", "..") or "/" in seg or "\\" in seg or len(seg.encode("utf-8")) > MAX_SEGMENT_BYTES:
            raise HttpError(400, "invalid_path", "invalid path segment")
        if any(ord(c) < 0x20 or ord(c) == 0x7F for c in seg):
            raise HttpError(400, "invalid_path", "control characters in path")
    rel = "/".join(segments)
    if not rel or len(rel.encode("utf-8")) > MAX_PATH_BYTES or rel.startswith("-"):
        raise HttpError(400, "invalid_path", "invalid path")
    return rel


def clean_path(value, what: str = "path", allow_root: bool = False) -> str:
    """Validate a path given as a JSON string or query value (``a/b``; one leading or trailing
    ``/`` is tolerated). Returns ``""`` for the root when ``allow_root``."""
    if not isinstance(value, str):
        raise HttpError(400, "invalid_argument", f"{what} must be a string")
    trimmed = value
    if trimmed.startswith("/"):
        trimmed = trimmed[1:]
    if trimmed.endswith("/"):
        trimmed = trimmed[:-1]
    if not trimmed:
        if allow_root:
            return ""
        raise HttpError(400, "invalid_path", f"{what} is required")
    try:
        return check_segments(trimmed.split("/"))
    except HttpError as err:
        raise HttpError(err.status, err.code, f"{what}: {err.message}")


def resolve(rel: str):
    """Map a request path (without prefix and query) to ``(kind, dir_id, file_path)``.
    Returns None for unknown routes; raises 400 for a malformed dir id or file path."""
    if rel == "/v1/health":
        return "health", None, None
    if rel in ("/v1/dirs", "/v1/dirs/"):
        return "dirs", None, None
    prefix = "/v1/dirs/"
    if not rel.startswith(prefix):
        return None
    rest = rel[len(prefix):]
    dir_enc, sep, tail = rest.partition("/")
    dir_id = urllib.parse.unquote(dir_enc)
    if not DIR_ID_RE.match(dir_id):
        raise HttpError(400, "invalid_argument", "invalid dir id")
    if not sep:
        return "dir", dir_id, None
    if tail in ("browse", "capacity", "folders", "move", "rmdir", "attrs"):
        return tail, dir_id, None
    if tail in ("files", "files/"):
        return "list", dir_id, None
    if not tail.startswith("files/"):
        return None
    segments = []
    for seg_enc in tail[len("files/"):].split("/"):
        try:
            segments.append(urllib.parse.unquote(seg_enc, errors="strict"))
        except UnicodeDecodeError:
            raise HttpError(400, "invalid_path", "path is not UTF-8")
    return "file", dir_id, check_segments(segments)


def _req_name(body: dict) -> str:
    name = body.get("name")
    if not isinstance(name, str) or not name:
        raise HttpError(400, "invalid_argument", "name (string) is required")
    if "/" in name or len(name.encode("utf-8", "surrogatepass")) > MAX_NAME_BYTES:
        raise HttpError(400, "invalid_argument", "name must be at most 255 bytes without '/'")
    check_arg(name, "name")
    return name


def _pick(obj: dict, fields) -> dict:
    return {k: obj[k] for k in fields if k in obj}


def _is_binned(d: dict) -> bool:
    return bool(d.get("deleted") or d.get("in_bin") or d.get("trashed")) or d.get("state") in ("deleted", "trashed")


class FilesApi:
    """Mixin for a ``BaseHandler`` subclass serving the routes above under ``files_prefix``.

    The host class provides ``transfer_limit()`` (largest upload, also the per-file download
    staging cap) and handles HttpError/CliError raised by ``files_dispatch()``."""

    files_prefix = ""

    # ---- routing ------------------------------------------------------
    def files_rel(self) -> str | None:
        path = self.path.split("?", 1)[0]
        prefix = self.files_prefix + "/v1/"
        if not path.startswith(prefix):
            return None
        return path[len(self.files_prefix):]

    def files_route(self):
        rel = self.files_rel()
        route = resolve(rel) if rel is not None else None
        if route is None:
            raise HttpError(404, "not_found")
        allowed = ROUTE_METHODS[route[0]]
        if self.command not in allowed:
            raise HttpError(405, "method_not_allowed", f"{self.command} is not allowed here",
                            {"Allow": ", ".join(allowed)})
        return route

    def body_allowed(self) -> bool:
        if self.command == "DELETE":
            try:
                rel = self.files_rel()
                return rel is not None and (resolve(rel) or ("",))[0] == "folders"
            except HttpError:
                return False
        return super().body_allowed()

    def parse_request(self):
        self._prechecked = None  # per request; the handler object lives for the whole connection
        return super().parse_request()

    def transfer_limit(self) -> int:
        raise NotImplementedError

    def files_dispatch(self) -> None:
        kind, dir_id, fpath = self.files_route()
        method = self.command
        if kind == "health":
            return self.send_json(200, {"ok": True})
        if kind == "dirs":
            return self._list_dirs() if method == "GET" else self._mkdir()
        if kind == "dir":
            return self._rename_dir(dir_id) if method == "PATCH" else self._delete_dir(dir_id)
        if kind == "browse":
            return self._browse(dir_id)
        if kind == "capacity":
            if "?" in self.path and self.path.split("?", 1)[1]:
                raise HttpError(400, "invalid_argument", "capacity takes no query parameters")
            return self.send_json(200, capacity(self.server.app, dir_id, self.transfer_limit()))
        if kind == "attrs":
            return self._setattrs(dir_id)
        if kind == "folders":
            return self._folders(dir_id)
        if kind == "list":
            return self.send_json(200, self.server.app.cli.run("list", dir_id))
        if kind == "rmdir":
            path = clean_path(self.read_json_body().get("path"))
            return self.send_json(200, self.server.app.cli.run("rmdir", dir_id, path))
        if kind == "move":
            body = self.read_json_body()
            old, new = clean_path(body.get("path")), clean_path(body.get("new_path"), "new_path")
            return self.send_json(200, self.server.app.cli.run("move", dir_id, old, new))
        if method in ("PUT", "PATCH"):
            return self._upload()
        if method == "GET":
            return self._download(dir_id, fpath)
        return self.send_json(200, self.server.app.cli.run("delete", dir_id, fpath))

    # ---- dirs ---------------------------------------------------------
    def _list_dirs(self):
        status = self.server.app.cli.run("status", timeout=60)
        dirs = status.get("dirs")
        if not isinstance(dirs, list):
            dirs = []
        out = [_pick(d, DIR_FIELDS) for d in dirs if isinstance(d, dict) and not _is_binned(d)]
        self.send_json(200, {"dirs": out})

    def _mkdir(self):
        body = self.read_json_body()
        name = body.get("name")
        replicas = body.get("replicas")
        if not isinstance(name, str) or not isinstance(replicas, int) or isinstance(replicas, bool):
            raise HttpError(400, "invalid_argument", "name (string) and replicas (integer) required")
        if not 1 <= replicas <= 64:
            raise HttpError(400, "invalid_argument", "replicas out of range")
        check_arg(name, "name")
        self.send_json(201, self.server.app.cli.run("mkdir", name, str(replicas)))

    def _rename_dir(self, dir_id: str):
        name = _req_name(self.read_json_body())
        self.send_json(200, self.server.app.cli.run("dir-rename", dir_id, name))

    def _delete_dir(self, dir_id: str):
        self.send_json(200, self.server.app.cli.run("dir-delete", dir_id))

    # ---- folders / browse --------------------------------------------
    def _browse(self, dir_id: str):
        query = self.path.split("?", 1)[1] if "?" in self.path else ""
        try:
            params = urllib.parse.parse_qs(query, keep_blank_values=True, strict_parsing=bool(query),
                                           errors="strict", max_num_fields=8)
        except (ValueError, UnicodeDecodeError):
            raise HttpError(400, "invalid_argument", "malformed query string")
        unknown = set(params) - {"path"}
        if unknown:
            raise HttpError(400, "invalid_argument", f"unknown query parameters: {sorted(unknown)}")
        values = params.get("path", [""])
        if len(values) != 1:
            raise HttpError(400, "invalid_argument", "path given more than once")
        path = clean_path(values[0], allow_root=True)
        res = self.server.app.cli.run("browse", dir_id, *([path] if path else []))
        entries = res.get("entries")
        if not isinstance(entries, list):
            raise HttpError(500, "cli_bad_output", "core browse did not return entries")
        out = _pick(res, BROWSE_TOP_FIELDS)
        out.update({"dir": dir_id, "path": path,
                    "guarded_write_limit": min(int(self.transfer_limit()), MAX_FILE_BYTES),
                    "entries": [_pick(e, BROWSE_ENTRY_FIELDS) for e in entries
                                if isinstance(e, dict) and e.get("kind") in ENTRY_KINDS]})
        self.send_json(200, out)

    def _folders(self, dir_id: str):
        body = self.read_json_body()
        if self.command == "PATCH":
            old = clean_path(body.get("path"), "path")
            new = clean_path(body.get("new_path"), "new_path")
            if old == new:
                raise HttpError(400, "invalid_argument", "path and new_path are the same")
            return self.send_json(200, self.server.app.cli.run("folder-rename", dir_id, old, new))
        path = clean_path(body.get("path"), "path")
        if self.command == "POST":
            attrs = [attrs_tuple(body["attrs"])] if "attrs" in body else []
            return self.send_json(201, self.server.app.cli.run("folder-create", dir_id, path, *attrs))
        return self.send_json(200, self.server.app.cli.run("folder-delete", dir_id, path))

    def _setattrs(self, dir_id: str):
        body = self.read_json_body()
        if set(body) - {"path", "kind", "attrs", "generation", "size"}:
            raise HttpError(400, "invalid_argument", "unknown SETATTR fields")
        path, kind = clean_path(body.get("path")), body.get("kind")
        attrs = attrs_tuple(body["attrs"]) if "attrs" in body else ""
        size, gen = body.get("size"), body.get("generation", "")
        if (kind not in ENTRY_KINDS or (not attrs and "size" not in body) or
            ("size" in body and (kind != "file" or type(size) is not int or size < 0)) or
            ("generation" in body and (type(gen) is not int or not 0 < gen <= MAX_FILE_BYTES))):
            raise HttpError(400, "invalid_argument", "invalid SETATTR request")
        app = self.server.app
        if size is None:
            return self.send_json(200, app.cli.run("setattrs", dir_id, path, kind, attrs, str(gen)))
        cap = min(int(self.transfer_limit()), MAX_FILE_BYTES)
        if size > cap:
            raise HttpError(413, "too_large", f"PATCH size limit is {cap} bytes")
        app.budget.acquire(size)
        try:
            result = app.cli.run("setattrs", dir_id, path, kind, attrs, str(gen),
                                 str(size), str(cap), app.upload_dir)
            return self.send_json(200, result)
        finally:
            app.budget.release(size)

    # ---- uploads ------------------------------------------------------
    def _one_header(self, name: str) -> str | None:
        values = self.headers.get_all(name, [])
        if len(values) > 1:
            raise HttpError(400, "invalid_argument", f"{name} given more than once")
        return values[0].strip(" \t") if values else None

    def upload_precheck(self) -> Upload:
        """Check framing and reserve estimates, but never make a namespace decision here."""
        kind, dir_id, fpath = self.files_route()
        if kind != "file" or self.command not in ("PUT", "PATCH"):
            raise HttpError(417, "expectation_failed")
        n = self.content_length()  # single decimal length; no Transfer-Encoding
        limit = min(int(self.transfer_limit()), MAX_FILE_BYTES)
        key, digest = self._one_header("Idempotency-Key"), self._one_header("X-Content-SHA256")
        conditional = self._one_header("If-None-Match")
        offset, size = self._one_header("X-OKDisk-Offset"), self._one_header("X-OKDisk-Size")
        attrs = self._one_header("X-OKDisk-Attrs")
        if attrs is not None:
            attrs_tuple(attrs)
            if self.command != "PUT" or conditional != "*" or key is not None:
                raise HttpError(400, "invalid_argument", "attributes require a conditional create without verifier")
        guarded = self._one_header("X-OKDisk-Offset-If-Generation")
        number = generation = None
        if guarded is not None:
            # Not an optional modifier: old servers see no offset and reject it
            # instead of accidentally applying an unconditional write.
            match = re.fullmatch(r"([0-9]+):([0-9]{1,19})", guarded)
            if self.command != "PATCH" or offset is not None or size is not None or not match:
                raise HttpError(400, "invalid_argument", "expected exclusive offset:generation PATCH header")
            offset, gen = match.groups()
            generation = int(gen)
            if not 0 < generation < (1 << 63):
                raise HttpError(400, "invalid_argument", "invalid PATCH generation")
        if self.command == "PUT":
            if offset is not None or size is not None:
                raise HttpError(400, "invalid_argument", "offset and size headers require PATCH")
            if conditional is not None and conditional != "*":
                raise HttpError(400, "invalid_argument", "only If-None-Match: * is supported for PUT")
            command = "create-with-attrs" if attrs else ("put-if-absent" if conditional else "put")
            scratch = 0
        else:
            if conditional is not None or key is not None:
                raise HttpError(400, "invalid_argument", "PATCH does not accept If-None-Match or Idempotency-Key")
            if (offset is None) == (size is None):
                raise HttpError(400, "invalid_argument", "PATCH requires exactly one offset or size header")
            digits = size if size is not None else offset
            if re.fullmatch(r"[0-9]+", digits) is None:
                raise HttpError(400, "invalid_argument", "offset and size must be decimal byte counts")
            number = _bounded_decimal(digits, limit + 1)
            if number > limit:
                raise HttpError(413, "too_large", f"PATCH size limit is {limit} bytes")
            if size is not None:
                if n:
                    raise HttpError(400, "unexpected_body", "size PATCH requires an empty body")
                command, n, scratch = "resize", 0, number
            else:
                command = "write-at" if generation is None else "write-at-if-generation"
                scratch = limit if n else 0
                if n is not None and n > limit - number:
                    raise HttpError(413, "too_large", f"write end exceeds the {limit}-byte limit")
        if n is None:
            raise HttpError(411, "length_required")
        if n > limit:
            raise HttpError(413, "too_large", f"upload limit is {limit} bytes")
        if key is not None and not IDEMPOTENCY_RE.fullmatch(key):
            raise HttpError(400, "invalid_argument", "invalid Idempotency-Key")
        if digest is not None and not SHA256_RE.fullmatch(digest.lower()):
            raise HttpError(400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars")
        self.server.app.budget.check(n + scratch)
        self.server.app.preflight(dir_id)
        return Upload(dir_id, fpath, n, n + scratch, limit, command, number, digest=digest.lower() if digest else None,
                      key=key, generation=generation, attrs=attrs)

    def _receive_upload(self, fd: int, upload: Upload) -> str:
        hasher = hashlib.sha256()
        remaining = upload.length
        try:
            with os.fdopen(fd, "wb") as fh:
                # A daemon shutdown cuts off a body still being received (nothing is stored yet).
                if not self.server.body_receiving(self.connection):
                    raise HttpError(503, "shutting_down", "the service is shutting down; retry shortly")
                while remaining:
                    try:
                        chunk = self.rfile.read(min(CHUNK, remaining))
                    except OSError:
                        chunk = b""
                    if not chunk:
                        if self.server.draining:
                            raise HttpError(503, "shutting_down", "the service is shutting down; retry shortly")
                        raise HttpError(400, "incomplete_body", "connection closed before full body")
                    fh.write(chunk)
                    hasher.update(chunk)
                    remaining -= len(chunk)
                fh.flush()
                os.fsync(fh.fileno())
        except BaseException:
            self.server.body_received(self.connection)
            raise
        if not self.server.body_received(self.connection):
            raise HttpError(503, "shutting_down", "the service is shutting down; retry shortly")
        return hasher.hexdigest()

    def _upload(self):
        app = self.server.app
        pre, self._prechecked = self._prechecked, None
        upload = pre or self.upload_precheck()
        app.budget.acquire(upload.reserve)
        tmp_path = None
        try:
            try:
                if upload.command == "resize":
                    got = hashlib.sha256(b"").hexdigest()
                else:
                    fd, tmp_path = tempfile.mkstemp(prefix="up-", dir=app.upload_dir)
                    got = self._receive_upload(fd, upload)
            except OSError as exc:
                if exc.errno in (errno.ENOSPC, errno.EDQUOT):
                    raise HttpError(507, "no_space", "could not stage request body: local storage is full") from exc
                raise HttpError(500, "io_error", "could not stage request body") from exc
            if upload.digest is not None and got != upload.digest:
                raise HttpError(400, "digest_mismatch", "body does not match X-Content-SHA256")
            args = [upload.dir_id, upload.path]
            if upload.number is not None:
                args += [str(upload.number), str(upload.cap), app.upload_dir]
                if tmp_path is not None:
                    args.append(tmp_path)
                if upload.generation is not None:
                    args.append(str(upload.generation))
                return self.send_json(200, app.cli.run(upload.command, *args))
            args.append(tmp_path)
            if upload.attrs:
                args.append(upload.attrs)
            if upload.key:
                args.append(upload.key)
            result = app.cli.run(upload.command, *args)
            # Exclusive replays return the live metadata, not the original payload metadata.
            if upload.command != "put-if-absent" or not result.get("replayed"):
                if isinstance(result.get("sha256"), str) and result["sha256"].lower() != got:
                    raise HttpError(500, "verification_failed", "core stored different content")
                if isinstance(result.get("size"), int) and result["size"] != upload.length:
                    raise HttpError(500, "verification_failed", "core stored a different size")
            self.send_json(200 if result.get("replayed") else 201, result)
        finally:
            try:
                if tmp_path:
                    try:
                        os.unlink(tmp_path)
                    except FileNotFoundError:
                        pass
            finally:
                app.budget.release(upload.reserve)

    # ---- downloads ----------------------------------------------------
    def _download(self, dir_id: str, fpath: str):
        app = self.server.app
        # Reserve the largest file served; the CLI is killed if its staged output grows past that.
        cap = int(self.transfer_limit())
        app.budget.acquire(cap)
        work = None
        try:
            work = tempfile.mkdtemp(prefix="dl-", dir=app.download_dir)
            out = os.path.join(work, "out")
            result = None
            args = cli_range(self.headers)
            if args is not None:
                try:
                    result = app.cli.run("get-range", dir_id, fpath, out, *args, str(min(cap, MAX_FILE_BYTES)),
                                         watch_dir=work, watch_limit=cap)
                except CliError as err:
                    if err.code != "unknown_command":
                        raise
                if result is not None and result.get("range_status") == "full":
                    result = None
            if result is None:
                result = app.cli.run("get", dir_id, fpath, out, watch_dir=work, watch_limit=cap)
                ranged = False
                fh = open_verified(out, result)
            else:
                ranged = True
                size, sha = result.get("size"), result.get("sha256")
                mode = result.get("range_verification")
                if (type(size) is not int or not 0 < size <= cap or not isinstance(sha, str)
                        or not SHA256_RE.fullmatch(sha) or mode not in ("blocks-v1", "whole-sha256")):
                    raise HttpError(500, "verification_failed", "invalid core range metadata")
                interval = download_range(self.headers, size, f'"{sha}"')
                if interval is None or interval != (result.get("range_start"), result.get("range_end")):
                    raise HttpError(500, "verification_failed", "core returned a different range")
                start, end = interval
                fh = open_verified(out, {"sha256": result.get("slice_sha256"), "size": end - start + 1})
            with fh:
                if not ranged:
                    size = os.fstat(fh.fileno()).st_size
                name = fpath.rsplit("/", 1)[-1]
                headers = {
                    "Content-Disposition": "attachment; filename*=UTF-8''" + urllib.parse.quote(name, safe=""),
                    "ETag": '"%s"' % result.get("sha256", ""),
                    "X-Content-SHA256": str(result.get("sha256", "")),
                }
                if result.get("generation") is not None:
                    headers["X-OKDisk-Generation"] = str(result["generation"])
                if result.get("degraded"):
                    headers["X-OKDisk-Degraded"] = "1"
                if result.get("latest_unknown"):
                    headers["X-OKDisk-Latest-Unknown"] = "1"
                headers["Accept-Ranges"] = "bytes"
                status, remaining = 200, size
                # Resolve against the same verified snapshot, never against browse metadata.
                if not ranged:
                    interval = download_range(self.headers, size, headers["ETag"])
                if interval is not None:
                    start, end = interval
                    if not ranged:
                        fh.seek(start)
                    status, remaining = 206, end - start + 1
                    headers["Content-Range"] = f"bytes {start}-{end}/{size}"
                    headers["X-OKDisk-Range-Verification"] = result["range_verification"] if ranged else "whole-sha256"
                self.send_response(status)
                merged = self.security_headers()
                merged.update(headers)
                merged["Content-Type"] = "application/octet-stream"
                merged["Content-Length"] = str(remaining)
                for k, v in merged.items():
                    self.send_header(k, v)
                self.end_headers()
                while remaining > 0:
                    chunk = fh.read(min(CHUNK, remaining))
                    if not chunk:
                        # File changed under us after verification: abort the connection.
                        self.close_connection = True
                        break
                    self.wfile.write(chunk)
                    remaining -= len(chunk)
        finally:
            if work:
                shutil.rmtree(work, ignore_errors=True)
            app.budget.release(cap)


def _bounded_decimal(digits: str, limit: int) -> int:
    # Values above the file size have the same effect; don't convert unbounded numerals.
    digits = digits.lstrip("0") or "0"
    return limit if len(digits) > len(str(limit)) else min(int(digits), limit)


def single_range_spec(headers) -> str | None:
    values = headers.get_all("Range", [])
    if len(values) != 1:
        return None  # Absent or repeated; no multi-range support.
    unit, sep, spec = values[0].strip(" \t").partition("=")
    return spec if sep and unit.lower() == "bytes" and "," not in spec else None


def cli_range(headers) -> tuple[str, str, str] | None:
    """Pass only a well-formed single range; the core resolves it under its read lock."""
    spec = single_range_spec(headers)
    match = BYTE_RANGE_RE.fullmatch(spec) if spec is not None else None
    if not match or not any(match.groups()):
        return None
    validators = headers.get_all("If-Range", [])
    digest = ""
    if validators:
        strong = re.fullmatch(r'"([0-9a-f]{64})"', validators[0].strip(" \t")) if len(validators) == 1 else None
        if not strong:
            return None
        digest = strong[1]
    first, last = (str(_bounded_decimal(text, MAX_FILE_BYTES)) if text else "" for text in match.groups())
    return first, last, digest


def download_range(headers, size: int, etag: str) -> tuple[int, int] | None:
    """Return inclusive byte offsets, or None to send the full representation."""
    spec = single_range_spec(headers)
    if spec is None:
        return None
    validators = headers.get_all("If-Range", [])
    if validators and (len(validators) != 1 or validators[0].strip(" \t") != etag):
        return None  # Only the exact strong ETag can match; we don't emit Last-Modified.

    err = HttpError(416, "range_not_satisfiable", headers={
        "Accept-Ranges": "bytes", "Content-Range": f"bytes */{size}",
    })
    match = BYTE_RANGE_RE.fullmatch(spec)
    if not match or not size:
        raise err
    first, last = match.groups()
    if not first:
        suffix = _bounded_decimal(last, size)
        if suffix == 0:
            raise err
        return size - suffix, size - 1
    start = _bounded_decimal(first, size)
    end = min(_bounded_decimal(last, size), size - 1) if last else size - 1
    if start > end:
        raise err
    return start, end


def open_verified(path: str, result: dict):
    """Open the CLI's output file and re-verify it against the CLI's report
    before a single byte is sent. Raises HttpError on any mismatch."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except OSError:
        raise HttpError(500, "verification_failed", "core produced no output file")
    fh = os.fdopen(fd, "rb")
    try:
        st = os.fstat(fd)
        if not stat.S_ISREG(st.st_mode):
            raise HttpError(500, "verification_failed", "output is not a regular file")
        want_sha = result.get("sha256")
        want_size = result.get("size")
        if not isinstance(want_sha, str) or not SHA256_RE.match(want_sha.lower()):
            raise HttpError(500, "verification_failed", "core did not report a sha256")
        if isinstance(want_size, int) and want_size != st.st_size:
            raise HttpError(500, "verification_failed", "size mismatch")
        hasher = hashlib.sha256()
        while True:
            chunk = fh.read(CHUNK)
            if not chunk:
                break
            hasher.update(chunk)
        if hasher.hexdigest() != want_sha.lower():
            raise HttpError(500, "verification_failed", "sha256 mismatch")
        fh.seek(0)
        return fh
    except BaseException:
        fh.close()
        raise
