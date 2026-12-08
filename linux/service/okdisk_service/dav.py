"""The network share: a WebDAV server (vendored WsgiDAV) in front of the OKDisk CLI.

Why WebDAV and not SMB: macOS only serves SMB as a system-wide daemon running as root over a real
filesystem tree, and this service has neither root nor a POSIX tree to export. WebDAV is the
mountable protocol that macOS Finder, Linux gvfs (``dav://``) and davfs2 all speak natively.

Why a library: the rules that clients are unforgiving about (chunked upload bodies,
``Expect: 100-continue``, keep-alive, byte ranges, locks, dead properties, ``If`` headers) are
protocol work, not OKDisk work. WsgiDAV implements those on top of cheroot, so this module only
maps DAV paths onto ``dir -> collection``, ``folder -> collection`` and ``file`` resources. The
provider surface used here is small, so the same rules can back a native implementation later.

The share is plain HTTP without a login, exactly like the user API. Writes need the share's
``writable`` setting; whole dirs can never be deleted or renamed, and deletes go to the bin.
"""

from __future__ import annotations

from contextlib import ExitStack
import email.utils
import hashlib
import ipaddress
import logging
import mimetypes
import os
import re
import shutil
import sys
import tempfile
import threading

from .cli import CliError
from .files import MAX_FILE_BYTES, SHA256_RE, cli_http_error, open_verified
from .httpbase import HttpError

# Third-party WebDAV stack, vendored so the daemon keeps working without pip at run time.
_VENDOR = os.path.join(os.path.dirname(os.path.dirname(os.path.abspath(__file__))), "vendor")
if os.path.isdir(_VENDOR) and _VENDOR not in sys.path:
    sys.path.insert(0, _VENDOR)

from wsgidav.dav_error import (  # noqa: E402
    DAVError, HTTP_BAD_REQUEST, HTTP_CONFLICT, HTTP_FORBIDDEN, HTTP_NOT_FOUND,
)
from wsgidav.dav_provider import DAVCollection, DAVNonCollection, DAVProvider  # noqa: E402

log = logging.getLogger("okdisk.share")

CACHE_KEY = "okdisk.dav.cache"
RANGE_KEY = "okdisk.dav.response_range"
SINGLE_RANGE = re.compile(r"bytes=(?:[0-9]+-[0-9]*|-[0-9]+)", re.I)
CONTENT_RANGE = re.compile(r"bytes ([0-9]+)-([0-9]+)/([0-9]+)")
COLLECTION_KINDS = ("root", "dir", "folder")
MAX_THREADS = 16


def _child_path(path: str, name: str) -> str:
    if not path or path == "/":
        return "/" + name
    return path.rstrip("/") + "/" + name


def _segments(path: str) -> list:
    """Split a decoded DAV path into checked names (never '', '.' or '..')."""
    if path in ("", "/"):
        return []
    parts = path.strip("/").split("/")
    for part in parts:
        if part in ("", ".", "..") or "\\" in part or "\x00" in part:
            raise DAVError(HTTP_BAD_REQUEST, context_info="invalid path")
        if any(ord(c) < 0x20 or ord(c) == 0x7F for c in part):
            raise DAVError(HTTP_BAD_REQUEST, context_info="control characters in path")
        if len(part.encode("utf-8")) > 255:
            raise DAVError(HTTP_BAD_REQUEST, context_info="path segment too long")
    return parts


def _mtime(info: dict):
    attrs = info.get("attrs")
    if not isinstance(attrs, dict):
        return None
    stamp = attrs.get("mtime")
    if isinstance(stamp, dict) and isinstance(stamp.get("seconds"), (int, float)):
        return float(stamp["seconds"])
    return None


def _parse_time(value) -> float | None:
    if not value:
        return None
    text = str(value).strip()
    try:
        parsed = email.utils.parsedate_to_datetime(text)
    except (TypeError, ValueError):
        parsed = None
    if parsed is not None:
        return parsed.timestamp()
    try:
        return float(text)
    except ValueError:
        return None


class _Cache:
    """Per-request cache: one ``status`` and one ``browse`` per directory, not per resource."""

    def __init__(self):
        self.dirs = None
        self.listings: dict = {}
        self.resolved: dict = {}

    def invalidate(self) -> None:
        self.dirs = None
        self.listings.clear()
        self.resolved.clear()


def _cache(environ: dict) -> _Cache:
    cache = environ.get(CACHE_KEY)
    if cache is None:
        cache = environ[CACHE_KEY] = _Cache()
    return cache


class _ReadStream:
    """A verified temp file that releases its transfer budget and temp dir on close."""

    def __init__(self, handle, cleanup, base: int):
        self._fh = handle
        self._cleanup = cleanup
        self._base = base

    def read(self, size=-1):
        return self._fh.read(size)

    def seek(self, offset, whence=os.SEEK_SET):
        # WsgiDAV seeks in representation coordinates, not staged-file coordinates.
        if whence == os.SEEK_SET:
            offset -= self._base
        return self._base + self._fh.seek(offset, whence)

    def tell(self):
        return self._base + self._fh.tell()

    def close(self) -> None:
        self._cleanup.close()


class _Upload:
    """Body of a PUT: bytes land in the temp dir and are committed as one new version."""

    def __init__(self, resource):
        self.resource = resource
        self.app = resource.provider.app
        self.limit = resource.provider.transfer_limit()
        declared = resource.environ.get("CONTENT_LENGTH") or ""
        try:
            declared = int(declared)
        except (TypeError, ValueError):
            declared = 0
        self.reserved = min(max(declared, 0), self.limit)
        self.app.budget.acquire(self.reserved)
        self.written = 0
        self.digest = hashlib.sha256()
        self.path = None
        fd, self.path = tempfile.mkstemp(prefix="dav-", dir=self.app.upload_dir)
        self.fh = os.fdopen(fd, "wb")
        self.settled = False

    def write(self, data) -> None:
        if not isinstance(data, (bytes, bytearray, memoryview)):
            data = bytes(data)
        self.written += len(data)
        if self.written > self.limit:
            raise DAVError(413, context_info=f"upload limit is {self.limit} bytes")
        if not self.reserved:
            self.app.budget.check(len(data))  # chunked bodies have no declared size
        self.digest.update(data)
        self.fh.write(data)

    def writelines(self, stream) -> None:
        for chunk in stream:
            self.write(chunk)

    def close(self) -> None:
        if self.fh is not None:
            self.fh.flush()
            os.fsync(self.fh.fileno())
            self.fh.close()
            self.fh = None

    def commit(self) -> None:
        res = self.resource
        result = res.provider.run("put", res.info["dir_id"], res.info["path"], self.path)
        _cache(res.environ).invalidate()
        digests = result.get("sha256")
        if isinstance(digests, str) and digests.lower() != self.digest.hexdigest():
            raise DAVError(500, context_info="stored content differs from the uploaded content")
        res.info.update({"sha": digests if isinstance(digests, str) else self.digest.hexdigest(),
                         "size": self.written, "pending": False})

    def settle(self) -> None:
        if self.settled:
            return
        self.settled = True
        try:
            if self.fh is not None:
                self.close()
        finally:
            if self.path:
                try:
                    os.unlink(self.path)
                except OSError:
                    pass
            self.app.budget.release(self.reserved)


class OkdiskProvider(DAVProvider):
    """Maps DAV paths onto dirs, folders and files through ``okdiskctl``."""

    def __init__(self, app, writable: bool):
        super().__init__()
        self.app = app
        self.writable = bool(writable)

    def custom_request_handler(self, environ, start_response, default_handler):
        if (environ["REQUEST_METHOD"] != "GET" or
                not SINGLE_RANGE.fullmatch(environ.get("HTTP_RANGE", "").strip())):
            return default_handler(environ, start_response)

        # RequestServer evaluates If/If-Range, resolves offsets and calls start_response
        # *before* get_content. Observe its decision, don't implement a second HTTP parser.
        # ErrorPrinter doesn't forward these headers to the client until the first yield.
        def record_range(status, headers, exc_info=None):
            if status.startswith("206 "):
                match = CONTENT_RANGE.fullmatch(dict(headers).get("Content-Range", ""))
                if match:
                    start, end, size = map(int, match.groups())
                    if 0 <= start <= end < size:
                        environ[RANGE_KEY] = (start, end, size)
            return start_response(status, headers, exc_info)

        return default_handler(environ, record_range)

    # ---- read-only switch -------------------------------------------------
    def is_readonly(self) -> bool:
        return not self.writable

    # ---- CLI plumbing -----------------------------------------------------
    def run(self, *args) -> dict:
        try:
            return self.app.cli.run(*args)
        except CliError as exc:
            err = cli_http_error(exc)
            raise DAVError(err.status, context_info=err.message)

    def transfer_limit(self) -> int:
        return min(int(self.app.config.listener()["max_upload_bytes"]), MAX_FILE_BYTES)

    def dirs(self, cache: _Cache) -> dict:
        if cache.dirs is None:
            found = {}
            for entry in self.run("status").get("dirs") or []:
                if (isinstance(entry, dict) and isinstance(entry.get("name"), str)
                        and isinstance(entry.get("id"), str)):
                    found.setdefault(entry["name"], entry)
            cache.dirs = found
        return cache.dirs

    def listing(self, cache: _Cache, dir_id: str, parent: str) -> dict:
        key = (dir_id, parent)
        if key not in cache.listings:
            result = self.run("browse", dir_id, *([parent] if parent else []))
            children = {}
            for child in result.get("entries") or []:
                if isinstance(child, dict) and isinstance(child.get("name"), str):
                    children.setdefault(child["name"], child)
            cache.listings[key] = children
        return cache.listings[key]

    # ---- path resolution --------------------------------------------------
    def resolve(self, path: str, cache: _Cache):
        key = path or "/"
        if key in cache.resolved:
            return cache.resolved[key]
        info = self._resolve(key, cache)
        cache.resolved[key] = info
        return info

    def _resolve(self, path: str, cache: _Cache):
        parts = _segments(path)
        if not parts:
            return {"kind": "root", "name": "OKDisk", "path": "", "segments": []}
        entry = self.dirs(cache).get(parts[0])
        if entry is None:
            return None
        info = {"kind": "dir", "name": parts[0], "dir_id": entry["id"], "path": "",
                "segments": parts, "gen": entry.get("generation"), "attrs": {}}
        if len(parts) == 1:
            return info
        parent = "/".join(parts[1:-1])
        candidate = self.listing(cache, entry["id"], parent).get(parts[-1])
        if candidate is None:
            return None
        kind = "folder" if candidate.get("kind") == "folder" else "file"
        return {"kind": kind, "name": parts[-1], "dir_id": entry["id"],
                "path": candidate.get("path") or "/".join(parts[1:]),
                "segments": parts, "size": candidate.get("size"),
                "sha": candidate.get("sha256"), "gen": candidate.get("generation"),
                "attrs": candidate.get("attrs") if isinstance(candidate.get("attrs"), dict) else {}}

    def get_resource_inst(self, path: str, environ: dict):
        cache = _cache(environ)
        info = self.resolve(path, cache)
        if info is None and environ.get("REQUEST_METHOD") == "LOCK":
            # RFC 4918 lock-null: a client may lock a name it is about to create.
            info = self._pending_file(path, cache)
        if info is None:
            return None
        if info["kind"] in COLLECTION_KINDS:
            return OkdiskCollection(path or "/", environ, info)
        return OkdiskFile(path, environ, info)

    def _pending_file(self, path: str, cache: _Cache):
        parts = _segments(path)
        if len(parts) < 2:
            return None
        entry = self.dirs(cache).get(parts[0])
        if entry is None:
            return None
        parent = "/".join(parts[1:-1])
        if parent:
            try:
                self.listing(cache, entry["id"], parent)
            except DAVError:
                return None
        return {"kind": "file", "name": parts[-1], "dir_id": entry["id"],
                "path": "/".join(parts[1:]), "segments": parts, "size": 0, "sha": None,
                "gen": None, "attrs": {}, "pending": True}

    def exists(self, path: str, environ: dict) -> bool:
        return self.resolve(path, _cache(environ)) is not None

    def copy_file(self, info: dict, dest: str) -> None:
        """Server-side COPY: read the verified bytes back, then store them at the new path."""
        app = self.app
        workdir = tempfile.mkdtemp(prefix="dav-", dir=app.download_dir)
        out = os.path.join(workdir, "content")
        try:
            result = self.run("get", info["dir_id"], info["path"], out)
            with open_verified(out, result):
                pass
            self.run("put", info["dir_id"], dest, out)
        finally:
            shutil.rmtree(workdir, ignore_errors=True)


class _Meta:
    """Live properties shared by both resource kinds."""

    info: dict

    def get_display_name(self) -> str:
        return self.info.get("name") or "OKDisk"

    def get_etag(self):
        if self.info["kind"] == "file":
            return self.info.get("sha") or None
        gen = self.info.get("gen")
        return str(gen) if isinstance(gen, int) else None

    def support_etag(self) -> bool:
        return self.get_etag() is not None

    def get_last_modified(self):
        return _mtime(self.info)

    def support_modified(self) -> bool:
        return _mtime(self.info) is not None

    def get_creation_date(self):
        return _mtime(self.info)

    def set_last_modified(self, dest_path, time_stamp, *, dry_run):
        seconds = _parse_time(time_stamp)
        if seconds is None:
            return False
        if dry_run:
            return True
        kind = "file" if self.info["kind"] == "file" else "folder"
        self.provider.run("setattrs", self.info["dir_id"], self.info["path"], kind,
                          f"-1:-1:{int(seconds * 1_000_000_000)}", "")
        attrs = dict(self.info.get("attrs") or {})
        attrs["mtime"] = {"seconds": int(seconds), "nanoseconds": 0}
        self.info["attrs"] = attrs
        _cache(self.environ).invalidate()
        return True



class OkdiskCollection(_Meta, DAVCollection):
    def __init__(self, path: str, environ: dict, info: dict):
        DAVCollection.__init__(self, path, environ)
        self.info = info

    # ---- metadata ---------------------------------------------------------
    def get_content_length(self):
        return None

    def get_content_type(self):
        return None

    # ---- members ----------------------------------------------------------
    def _parent(self) -> str:
        return "" if self.info["kind"] in ("root", "dir") else self.info["path"]

    def get_member_names(self):
        cache = _cache(self.environ)
        if self.info["kind"] == "root":
            return sorted(self.provider.dirs(cache))
        return list(self.provider.listing(cache, self.info["dir_id"], self._parent()))

    def get_member(self, name):
        return self.provider.get_resource_inst(_child_path(self.path, name), self.environ)

    def create_collection(self, name):
        if self.info["kind"] == "root":
            raise DAVError(HTTP_FORBIDDEN, context_info="directories are created in the admin UI")
        path = "/".join(filter(None, [self.info["path"], name]))
        self.provider.run("folder-create", self.info["dir_id"], path)
        _cache(self.environ).invalidate()
        return self.provider.get_resource_inst(_child_path(self.path, name), self.environ)

    def create_empty_resource(self, name):
        # Nothing exists until the PUT body is committed, so a new file is a pending resource.
        path = "/".join(filter(None, [self.info["path"], name]))
        info = {"kind": "file", "name": name, "dir_id": self.info["dir_id"], "path": path,
                "segments": self.info["segments"] + [name], "size": 0, "sha": None,
                "gen": None, "attrs": {}, "pending": True}
        return OkdiskFile(_child_path(self.path, name), self.environ, info)

    # ---- deletes and moves ------------------------------------------------
    def delete(self):
        if self.info["kind"] in ("root", "dir"):
            raise DAVError(HTTP_FORBIDDEN, context_info="a whole directory cannot be deleted through the share")
        self.provider.run("folder-delete", self.info["dir_id"], self.info["path"])
        _cache(self.environ).invalidate()

    def support_recursive_delete(self) -> bool:
        return True

    def support_recursive_move(self, dest_path) -> bool:
        return True

    def handle_move(self, dest_path):
        self._move_to(dest_path)
        return True

    def move_recursive(self, dest_path):
        self._move_to(dest_path)

    def copy_move_single(self, dest_path, *, is_move):
        if is_move:
            return self._move_to(dest_path)
        raise DAVError(501, context_info="collections are copied member by member")

    def _move_to(self, dest_path):
        if self.info["kind"] in ("root", "dir"):
            raise DAVError(HTTP_FORBIDDEN, context_info="a whole directory cannot be renamed through the share")
        parts = _segments(dest_path)
        if not parts or parts[0] != self.info["segments"][0]:
            raise DAVError(HTTP_CONFLICT, context_info="the destination must stay inside the same directory")
        if len(parts) < 2:
            raise DAVError(HTTP_CONFLICT, context_info="the destination needs a path inside the directory")
        self.provider.run("move", self.info["dir_id"], self.info["path"], "/".join(parts[1:]))
        self.info["path"] = "/".join(parts[1:])
        self.info["segments"] = parts
        _cache(self.environ).invalidate()


class OkdiskFile(_Meta, DAVNonCollection):
    def __init__(self, path: str, environ: dict, info: dict):
        DAVNonCollection.__init__(self, path, environ)
        self.info = info
        self._upload = None

    # ---- metadata ---------------------------------------------------------
    def get_content_length(self):
        return int(self.info.get("size") or 0)

    def get_content_type(self):
        guessed = mimetypes.guess_type(self.info.get("name") or "")[0]
        return guessed or "application/octet-stream"

    def support_ranges(self) -> bool:
        return True

    def support_recursive_move(self, dest_path) -> bool:
        return False  # a file is moved with copy_move_single

    # ---- reading ----------------------------------------------------------
    def _stage_content(self, work: str, cap: int):
        out = os.path.join(work, "content")
        args = (self.info["dir_id"], self.info["path"], out)
        watch = {"watch_dir": work, "watch_limit": cap}
        run = self.provider.app.cli.run
        interval = self.environ.get(RANGE_KEY)
        if interval is not None:
            start, end, _ = interval
            try:
                report = run("get-range", *args, str(start), str(end), self.get_etag() or "", str(cap), **watch)
            except CliError as exc:
                if exc.code != "unknown_command":
                    raise
                interval = None  # older core: stage and seek in a verified whole file
        if interval is None:
            report = run("get", *args, **watch)

        # Never send different bytes under headers built from the earlier browse snapshot.
        if report.get("range_status") == "full":  # core rejected our snapshot/interval
            raise DAVError(HTTP_CONFLICT, context_info="file changed during download; retry")
        size, sha = report.get("size"), report.get("sha256")
        if type(size) is not int or not isinstance(sha, str) or not SHA256_RE.fullmatch(sha):
            raise DAVError(500, context_info="invalid core object metadata")
        if (size != self.get_content_length() or sha != self.get_etag() or
                (self.info.get("gen") is not None and report.get("generation") != self.info["gen"])):
            raise DAVError(HTTP_CONFLICT, context_info="file changed during download; retry")
        if interval is None:
            return open_verified(out, report), 0
        if ((report.get("range_start"), report.get("range_end"), size) != interval or
                report.get("range_verification") not in ("blocks-v1", "whole-sha256")):
            raise DAVError(500, context_info="core returned different range metadata")
        return open_verified(out, {"sha256": report.get("slice_sha256"), "size": end - start + 1}), start

    def get_content(self):
        if self.info.get("pending"):
            raise DAVError(HTTP_NOT_FOUND, context_info="the file does not exist yet")
        app = self.provider.app
        cap = self.provider.transfer_limit()
        if self.get_content_length() > cap:
            raise DAVError(507, context_info="file exceeds the download limit")
        try:
            with ExitStack() as cleanup:
                # Like the files API, reserve/watch the transfer cap, not just the slice:
                # a core without an index may also write a verified sidecar under RLIMIT_FSIZE.
                app.budget.acquire(cap)
                cleanup.callback(app.budget.release, cap)
                work = cleanup.enter_context(tempfile.TemporaryDirectory(prefix="dav-", dir=app.download_dir))
                handle, base = self._stage_content(work, cap)
                cleanup.enter_context(handle)
                return _ReadStream(handle, cleanup.pop_all(), base)
        except CliError as exc:
            err = cli_http_error(exc)
            raise DAVError(err.status, context_info=err.message)
        except HttpError as exc:
            raise DAVError(exc.status, context_info=exc.message)

    # ---- writing ----------------------------------------------------------
    def begin_write(self, *, content_type=None):
        if not self.provider.writable:
            raise DAVError(HTTP_FORBIDDEN, context_info="the share is read-only")
        self._upload = _Upload(self)
        return self._upload

    def end_write(self, *, with_errors):
        upload, self._upload = self._upload, None
        if upload is None:
            return
        try:
            if not with_errors:
                upload.commit()
        finally:
            upload.settle()

    # ---- copy and move ----------------------------------------------------
    def handle_move(self, dest_path):
        self.copy_move_single(dest_path, is_move=True)
        return True

    def delete(self):
        self.provider.run("delete", self.info["dir_id"], self.info["path"])
        _cache(self.environ).invalidate()

    def copy_move_single(self, dest_path, *, is_move):
        parts = _segments(dest_path)
        if not parts or parts[0] != self.info["segments"][0]:
            raise DAVError(HTTP_CONFLICT, context_info="the destination must stay inside the same directory")
        if len(parts) < 2:
            raise DAVError(HTTP_CONFLICT, context_info="the destination needs a path inside the directory")
        dest = "/".join(parts[1:])
        if is_move:
            self.provider.run("move", self.info["dir_id"], self.info["path"], dest)
            self.info["path"] = dest
            self.info["segments"] = parts
        else:
            self.provider.copy_file(self.info, dest)
        _cache(self.environ).invalidate()


class _CountedApp:
    """WSGI wrapper: browser/host guards, in-flight counting and the drain switch."""

    def __init__(self, wsgi_app, loopback_only: bool = False):
        self.wsgi_app = wsgi_app
        self.lock = threading.Lock()
        self.active = 0
        self.draining = False
        self.loopback_only = loopback_only

    def __call__(self, environ, start_response):
        # Same browser guard as the user API: a web page must not drive the share.
        origin = environ.get("HTTP_ORIGIN")
        site = environ.get("HTTP_SEC_FETCH_SITE")
        if origin is not None or (site is not None and site not in ("none", "same-origin")):
            start_response("403 Forbidden", [("Content-Type", "text/plain; charset=utf-8")])
            yield b"browsers are not allowed to use the network share\n"
            return
        if self.loopback_only:
            name, _sep, _port = (environ.get("HTTP_HOST") or "localhost").partition(":")
            try:
                allowed = ipaddress.ip_address(name.strip("[]")).is_loopback
            except ValueError:
                allowed = name == "localhost"
            if not allowed:
                start_response("421 Misdirected Request", [("Content-Type", "text/plain; charset=utf-8")])
                yield b"this share only answers on loopback\n"
                return
        with self.lock:
            draining = self.draining
            if not draining:
                self.active += 1
        if draining:
            start_response("503 Service Unavailable",
                           [("Content-Type", "text/plain; charset=utf-8"),
                            ("Retry-After", "1"), ("Connection", "close")])
            yield b"shutting down\n"
            return
        try:
            # WSGI may perform the mutation during iteration, not the call.
            yield from self.wsgi_app(environ, start_response)
        finally:
            with self.lock:
                self.active -= 1

    def active_requests(self) -> int:
        with self.lock:
            return self.active

    def drain_if_idle(self) -> bool:
        with self.lock:
            if self.active:
                return False
            self.draining = True
            return True

    def begin_drain(self) -> None:
        with self.lock:
            self.draining = True


class DavServer:
    """One bound WebDAV listener; ``start()`` binds (raising OSError) before it serves."""

    def __init__(self, app, cfg: dict):
        self.app = app
        self.cfg = dict(cfg)
        self.provider = None
        self.wsgi = None
        self._server = None
        self._thread = None

    @property
    def address(self) -> tuple:
        return (self.cfg["host"], int(self.cfg["port"]))

    def active_requests(self) -> int:
        return self.wsgi.active_requests() if self.wsgi is not None else 0

    def begin_drain(self) -> None:
        if self.wsgi is not None:
            self.wsgi.begin_drain()

    def drain_if_idle(self) -> bool:
        return self.wsgi.drain_if_idle()

    def start(self) -> None:
        from cheroot import wsgi
        from wsgidav.wsgidav_app import WsgiDAVApp

        provider = OkdiskProvider(self.app, self.cfg["writable"])
        config = {
            "provider_mapping": {"/": provider},
            "http_authenticator": {"accept_basic": False, "accept_digest": False,
                                   "default_to_digest": False},
            "simple_dc": {"user_mapping": {"*": True}},  # no login, exactly like the user API
            "verbose": 0,
            "logging": {"enable_loggers": []},
            "property_manager": True,
            "lock_storage": True,
            "dir_browser": {"enable": False},
            "mutable_live_props": ["{DAV:}getlastmodified"],
        }
        counted = _CountedApp(WsgiDAVApp(config),
                               loopback_only=ipaddress.ip_address(self.cfg["host"]).is_loopback)
        server = wsgi.Server(self.address, counted, numthreads=MAX_THREADS,
                             server_name="OKDisk", timeout=300, shutdown_timeout=5)
        try:
            server.prepare()  # binds the socket here, so a failure leaves the old share running
        except Exception:
            sock = getattr(server, "socket", None)
            if sock is not None:
                try:
                    sock.close()
                except OSError:
                    pass
            raise
        thread = threading.Thread(target=server.serve, name="okdisk-dav", daemon=True)
        try:
            thread.start()
        except RuntimeError:
            server.stop()
            raise
        self.provider, self.wsgi, self._server, self._thread = provider, counted, server, thread

    def failure(self) -> str | None:
        if self._thread is None or not self._thread.is_alive():
            return "Python WebDAV serving thread stopped"
        return None

    def set_writable(self, writable: bool) -> None:
        if self.provider is not None:
            self.provider.writable = bool(writable)
        self.cfg["writable"] = bool(writable)

    def stop(self) -> None:
        server, self._server = self._server, None
        if server is None:
            return
        try:
            server.stop()
        except Exception:  # pragma: no cover - a stuck socket must not block shutdown
            log.warning("network share did not stop cleanly", exc_info=True)
        finally:
            self._thread = None
