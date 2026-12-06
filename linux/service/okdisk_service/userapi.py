"""User data API (separate, disabled-by-default listener).

Routes (all JSON unless noted). There is NO authentication: anyone who can reach this
listener can create dirs and read, overwrite and delete every file. It is disabled by
default, and non-loopback addresses require TLS.

  GET    /v1/health                          -> {"ok": true}
  POST   /v1/dirs   {"name": N, "replicas": R} -> 201 {"id": ...}
  PUT    /v1/dirs/<dir>/files/<path>         body = raw bytes (Content-Length required)
         optional headers: Idempotency-Key, X-Content-SHA256
  GET    /v1/dirs/<dir>/files                -> {"files": [...]}   (core `list`)
  GET    /v1/dirs/<dir>/files/<path>         -> verified bytes
  DELETE /v1/dirs/<dir>/files/<path>

The admin API is never routed here. Browsers are not clients: requests carrying an
``Origin`` header or a cross-site/same-site ``Sec-Fetch-Site`` are refused, CORS preflights
get 405 without any ``Access-Control-Allow-*`` header, and POST bodies must be JSON.
"""

from __future__ import annotations

import hashlib
import os
import re
import shutil
import tempfile
import threading
import urllib.parse

from .cli import CliError, NO_RETRY_CODES, PASSTHROUGH_ERROR_FIELDS, check_arg
from .httpbase import BaseHandler, HttpError, is_loopback

DIR_ID_RE = re.compile(r"^[0-9a-f]{32}$")  # core ids: 32 lowercase hex
LIST_RE = re.compile(r"^/v1/dirs/([0-9a-f]{32})/files/?$")
IDEMPOTENCY_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
CHUNK = 1024 * 1024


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


def parse_file_route(raw_path: str):
    """Return (dir_id, rel_path) for /v1/dirs/<dir>/files/<path>, else None."""
    path = raw_path.split("?", 1)[0]
    prefix = "/v1/dirs/"
    if not path.startswith(prefix):
        return None
    rest = path[len(prefix):]
    dir_enc, sep, file_part = rest.partition("/files/")
    if not sep or "/" in dir_enc:
        return None
    dir_id = urllib.parse.unquote(dir_enc)
    if not DIR_ID_RE.match(dir_id):
        raise HttpError(400, "invalid_argument", "invalid dir id")
    segments = []
    for seg_enc in file_part.split("/"):
        seg = urllib.parse.unquote(seg_enc, errors="strict")
        if seg in ("", ".", "..") or "/" in seg or "\\" in seg or len(seg.encode("utf-8")) > 255:
            raise HttpError(400, "invalid_path", "invalid path segment")
        if any(ord(c) < 0x20 or ord(c) == 0x7F for c in seg):
            raise HttpError(400, "invalid_path", "control characters in path")
        segments.append(seg)
    rel = "/".join(segments)
    if not rel or len(rel.encode("utf-8")) > 1024 or rel.startswith("-"):
        raise HttpError(400, "invalid_path", "invalid path")
    return dir_id, rel


class UserApiHandler(BaseHandler):
    """Handler bound to a specific listener; ``self.server.app`` is the Service."""

    def security_headers(self) -> dict:
        h = super().security_headers()
        h["Cross-Origin-Resource-Policy"] = "same-origin"  # no cross-site embedding of file bytes
        return h

    # ---- request gate (host/origin/browser), also used for Expect: 100-continue ----
    def _gate(self) -> None:
        cfg = self.server.listener_cfg
        name, _port = self.host_header()
        if not name:
            raise HttpError(400, "bad_host", "Host header required")
        if is_loopback(cfg["host"]):
            if not is_loopback(name.strip("[]")):
                raise HttpError(421, "bad_host", "Host not allowed")
        allowed = [h.lower() for h in cfg.get("allowed_hosts") or []]
        if allowed and name not in allowed:
            raise HttpError(421, "bad_host", "Host not allowed")
        if self.headers.get("Origin") is not None:
            # Browsers are not clients of this API; refuse cross-origin use outright.
            raise HttpError(403, "origin_not_allowed", "browser origins are not accepted")
        site = self.headers.get("Sec-Fetch-Site")
        if site is not None and site not in ("none", "same-origin"):
            # A page on another site (or another port of this host) made this request.
            raise HttpError(403, "cross_site_request", "cross-site browser requests are not accepted")

    def _upload_precheck(self):
        """Everything we can decide before reading an upload body."""
        route = parse_file_route(self.path)
        if route is None:
            raise HttpError(404, "not_found")
        n = self.content_length()  # framing (single, numeric, no Transfer-Encoding) already checked
        if n is None:
            raise HttpError(411, "length_required")
        limit = int(self.server.listener_cfg["max_upload_bytes"])
        if n > limit:
            raise HttpError(413, "too_large", f"upload limit is {limit} bytes")
        key = self.headers.get("Idempotency-Key")
        if key is not None and not IDEMPOTENCY_RE.match(key):
            raise HttpError(400, "invalid_argument", "invalid Idempotency-Key")
        digest = self.headers.get("X-Content-SHA256")
        if digest is not None and not SHA256_RE.match(digest.lower()):
            raise HttpError(400, "invalid_argument", "X-Content-SHA256 must be 64 hex chars")
        self.server.app.budget.check(n)
        self.server.app.preflight(route[0])
        return route, n, key, (digest.lower() if digest else None)

    def setup(self):
        super().setup()
        # Connections accepted under an older listener configuration are retired.
        self._generation = self.server.connection_generation()

    def connection_check(self):
        if self.server.retired or self._generation != self.server.generation:
            raise HttpError(503, "listener_reconfigured", "listener settings changed; reconnect")

    def parse_request(self):
        self._prechecked = None  # per-request; the handler object lives for the whole connection
        return super().parse_request()

    def expect_100_precheck(self):
        try:
            self._gate()
            if self.command != "PUT":
                raise HttpError(417, "expectation_failed")
            self._prechecked = self._upload_precheck()
        except CliError as exc:
            raise cli_http_error(exc)

    # ---- dispatch -----------------------------------------------------
    def _send_err(self, err: HttpError):
        self.send_http_error(err)

    def _dispatch(self, fn):
        try:
            self._gate()
            fn()
        except HttpError as err:
            if self.command in ("PUT", "POST"):
                self.close_connection = True  # body may be unread
            self._send_err(err)
        except CliError as exc:
            if self.command in ("PUT", "POST"):
                self.close_connection = True
            self._send_err(cli_http_error(exc))

    def do_GET(self):
        self._dispatch(self._get)

    def do_PUT(self):
        self._dispatch(self._put)

    def do_POST(self):
        self._dispatch(self._post)

    def do_DELETE(self):
        self._dispatch(self._delete)

    # ---- handlers -----------------------------------------------------
    def _post(self):
        if self.path.split("?", 1)[0] != "/v1/dirs":
            self.close_connection = True
            raise HttpError(404, "not_found")
        body = self.read_json_body()
        name = body.get("name")
        replicas = body.get("replicas")
        if not isinstance(name, str) or not isinstance(replicas, int) or isinstance(replicas, bool):
            raise HttpError(400, "invalid_argument", "name (string) and replicas (integer) required")
        if not 1 <= replicas <= 64:
            raise HttpError(400, "invalid_argument", "replicas out of range")
        check_arg(name, "name")
        result = self.server.app.cli.run("mkdir", name, str(replicas))
        self.send_json(201, result)

    def _delete(self):
        route = parse_file_route(self.path)
        if route is None:
            raise HttpError(404, "not_found")
        result = self.server.app.cli.run("delete", route[0], route[1])
        self.send_json(200, result)

    def _put(self):
        app = self.server.app
        try:
            pre, self._prechecked = self._prechecked, None
            route, n, key, want_digest = pre or self._upload_precheck()
        except (HttpError, CliError):
            # Body not consumed: the connection cannot be reused.
            self.close_connection = True
            raise
        try:
            app.budget.acquire(n)
        except HttpError:
            self.close_connection = True
            raise
        tmp_path = None
        try:
            fd, tmp_path = tempfile.mkstemp(prefix="up-", dir=app.upload_dir)
            hasher = hashlib.sha256()
            remaining = n
            # A daemon shutdown cuts off a body still being received (nothing is stored yet).
            if not self.server.body_receiving(self.connection):
                os.close(fd)
                self.close_connection = True
                raise HttpError(503, "shutting_down", "the service is shutting down; retry shortly")
            try:
                with os.fdopen(fd, "wb") as fh:
                    while remaining > 0:
                        try:
                            chunk = self.rfile.read(min(CHUNK, remaining))
                        except (TimeoutError, OSError):
                            chunk = b""
                        if not chunk:
                            self.close_connection = True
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
                # cut off by a daemon shutdown after the body arrived: the put must not start
                self.close_connection = True
                raise HttpError(503, "shutting_down", "the service is shutting down; retry shortly")
            got = hasher.hexdigest()
            if want_digest and got != want_digest:
                raise HttpError(400, "digest_mismatch", "body does not match X-Content-SHA256")
            args = [route[0], route[1], tmp_path] + ([key] if key else [])
            result = app.cli.run("put", *args)
            if isinstance(result.get("sha256"), str) and result["sha256"].lower() != got:
                raise HttpError(500, "verification_failed", "core stored different content")
            if isinstance(result.get("size"), int) and result["size"] != n:
                raise HttpError(500, "verification_failed", "core stored a different size")
            self.send_json(200 if result.get("replayed") else 201, result)
        finally:
            if tmp_path:
                try:
                    os.unlink(tmp_path)
                except FileNotFoundError:
                    pass
            app.budget.release(n)

    def _get(self):
        path = self.path.split("?", 1)[0]
        if path == "/v1/health":
            self.send_json(200, {"ok": True})
            return
        m = LIST_RE.match(path)
        if m:
            self.send_json(200, self.server.app.cli.run("list", m.group(1)))
            return
        route = parse_file_route(self.path)
        if route is None:
            raise HttpError(404, "not_found")
        app = self.server.app
        # Reserve the largest file this listener serves; the CLI is killed if
        # its staged output grows past that while it runs.
        cap = int(self.server.listener_cfg["max_upload_bytes"])
        app.budget.acquire(cap)
        work = None
        try:
            work = tempfile.mkdtemp(prefix="dl-", dir=app.download_dir)
            out = os.path.join(work, "out")
            result = app.cli.run("get", route[0], route[1], out, watch_dir=work, watch_limit=cap)
            fh = _open_verified(out, result)
            with fh:
                size = os.fstat(fh.fileno()).st_size
                headers = {
                    "Content-Disposition": "attachment",
                    "ETag": '"%s"' % result.get("sha256", ""),
                    "X-Content-SHA256": str(result.get("sha256", "")),
                }
                if result.get("generation") is not None:
                    headers["X-OKDisk-Generation"] = str(result["generation"])
                if result.get("degraded"):
                    headers["X-OKDisk-Degraded"] = "1"
                if result.get("latest_unknown"):
                    headers["X-OKDisk-Latest-Unknown"] = "1"
                self.send_response(200)
                merged = self.security_headers()
                merged.update(headers)
                merged["Content-Type"] = "application/octet-stream"
                merged["Content-Length"] = str(size)
                for k, v in merged.items():
                    self.send_header(k, v)
                self.end_headers()
                remaining = size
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


def _open_verified(path: str, result: dict):
    """Open the CLI's output file and re-verify it against the CLI's report
    before a single byte is sent. Raises HttpError on any mismatch."""
    try:
        fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW)
    except OSError:
        raise HttpError(500, "verification_failed", "core produced no output file")
    fh = os.fdopen(fd, "rb")
    try:
        st = os.fstat(fd)
        import stat as _stat
        if not _stat.S_ISREG(st.st_mode):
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
