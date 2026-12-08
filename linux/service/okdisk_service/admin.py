"""Admin site + admin JSON API, bound to 127.0.0.1 only. There is no login.

Security model:
  * Listener is loopback-only (127.0.0.1); there is no option to change that. Any local user
    or process that can connect to 127.0.0.1:<admin-port> has full admin access (including
    enabling the user API listener). Reach it remotely only through an SSH tunnel.
  * Host header must be 127.0.0.1:<port> or localhost:<port> (DNS-rebinding guard).
  * Browser CSRF guard: every ``/api/``, ``/admin/bin`` and ``/admin/files/`` request (reads
    too) must carry the non-secret header ``X-OKDisk-Admin: 1``. Browsers cannot attach a custom
    header cross-origin without a CORS preflight, and preflights are refused (no
    ``Access-Control-Allow-*`` header is ever sent). The one exception is a file download
    (``GET /admin/files/v1/dirs/<dir>/files/<path>``), which a plain link may fetch: it has no side
    effects and the Host/Origin/Sec-Fetch-Site checks still apply. JSON request bodies must be
    ``application/json``; a foreign ``Origin`` or a ``Sec-Fetch-Site`` other than
    same-origin/none is refused.
  * File management mirrors the user API at ``/admin/files/v1/...`` (see ``files.py``) with the
    same semantics, and works while the user listener is off. The bin (deleted dirs, folders and
    files) is admin-only: ``GET /admin/bin`` and ``POST /admin/bin/restore {"id"}``.
"""

from __future__ import annotations

import os
import re
import secrets
from datetime import datetime, timezone

from .cli import CliError, check_arg
from .files import FilesApi, cli_http_error, resolve
from .httpbase import BaseHandler, BoundedServer, HttpError
from .jobs import BusyError
from .listener import ListenerError

STATIC_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "static")
STATIC_FILES = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/static/browser.js": ("browser.js", "text/javascript; charset=utf-8"),
    "/static/app.js": ("app.js", "text/javascript; charset=utf-8"),
    "/static/app.css": ("app.css", "text/css; charset=utf-8"),
}
ADMIN_HEADER = "X-OKDisk-Admin"  # non-secret; its presence proves a non-simple (preflighted) request
CANDIDATE_RE = re.compile(r"^cand-[0-9TZ-]+-[0-9a-f]{8}\.db$")
ID_RE = re.compile(r"^[0-9a-f]{32}$")  # core dir/store/plan ids: 32 lowercase hex
BIN_ID_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:\-]{0,127}$")  # core bin item ids
FILES_PREFIX = "/admin/files"

CSP = ("default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "
       "img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")


class AdminServer(BoundedServer):
    def __init__(self, app, port: int):
        super().__init__(("127.0.0.1", port), AdminHandler, max_connections=32, conn_timeout=60)
        self.app = app
        self.port = self.server_address[1]
        app.admin_port = self.port
        app.listener.admin_port = self.port
        app.share.admin_port = self.port


def _req_str(body: dict, key: str) -> str:
    val = body.get(key)
    if not isinstance(val, str) or not val:
        raise HttpError(400, "invalid_argument", f"{key} is required")
    return val


def _req_id(body: dict, key: str) -> str:
    val = _req_str(body, key)
    if not ID_RE.match(val):
        raise HttpError(400, "invalid_argument", f"{key} must be a 32-character lowercase hex id")
    return val


class AdminHandler(FilesApi, BaseHandler):
    files_prefix = FILES_PREFIX

    def transfer_limit(self) -> int:
        # The listener's per-file limit applies here too (also while the listener is off).
        return int(self.server.app.config.listener()["max_upload_bytes"])

    def security_headers(self) -> dict:
        h = super().security_headers()
        h["Content-Security-Policy"] = CSP
        h["Cross-Origin-Opener-Policy"] = "same-origin"
        h["Cross-Origin-Resource-Policy"] = "same-origin"
        return h

    # ---- guards -------------------------------------------------------
    def _check_host_origin(self):
        port = str(self.server.port)
        name, hport = self.host_header()
        if name not in ("127.0.0.1", "localhost") or hport != port:
            raise HttpError(421, "bad_host", "admin site must be addressed as 127.0.0.1 or localhost")
        origin = self.headers.get("Origin")
        if origin is not None and origin not in (f"http://127.0.0.1:{port}", f"http://localhost:{port}"):
            raise HttpError(403, "origin_not_allowed")
        site = self.headers.get("Sec-Fetch-Site")
        if site is not None and site not in ("same-origin", "none"):
            raise HttpError(403, "cross_site_request")

    def _check_admin_header(self):
        if (self.headers.get(ADMIN_HEADER) or "").strip() != "1":
            raise HttpError(403, "admin_header_required",
                            f"API requests must send the header '{ADMIN_HEADER}: 1'")

    def _is_download(self) -> bool:
        if self.command != "GET":
            return False
        rel = self.files_rel()
        try:
            return rel is not None and (resolve(rel) or ("",))[0] == "file"
        except HttpError:
            return False

    def expect_100_precheck(self):
        self._check_host_origin()
        self._check_admin_header()
        if self.files_rel() is None:
            raise HttpError(417, "expectation_failed")
        try:
            self._prechecked = self.upload_precheck()
        except CliError as exc:
            raise cli_http_error(exc)

    # ---- dispatch -----------------------------------------------------
    def _dispatch(self):
        try:
            self._check_host_origin()
            path = self.path.split("?", 1)[0]
            if self.command == "GET" and path in STATIC_FILES:
                return self._static(path)
            if path.startswith(FILES_PREFIX + "/"):
                if not self._is_download():
                    self._check_admin_header()
                try:
                    return self.files_dispatch()
                except CliError as exc:
                    raise cli_http_error(exc)
            if path in ("/admin/bin", "/admin/bin/"):
                self._check_admin_header()
                return self.bin_list()
            if path == "/admin/bin/restore":
                self._check_admin_header()
                return self.bin_restore()
            if not path.startswith("/api/"):
                raise HttpError(404, "not_found")
            self._check_admin_header()
            body = self.read_json_body() if self.command in ("POST", "PUT") else {}
            route = ROUTES.get((self.command, path))
            if route is not None:
                return route(self, body)
            for (method, prefix), fn in PREFIX_ROUTES.items():
                if method == self.command and path.startswith(prefix) and len(path) > len(prefix):
                    return fn(self, path[len(prefix):], body)
            raise HttpError(404, "not_found")
        except HttpError as err:
            self.close_connection = True  # request body may be unread
            self.send_http_error(err)
        except CliError as exc:
            err = HttpError(exc.http_status, exc.code, str(exc))
            self.send_http_error(err, {"cli": exc.payload})
        except BusyError as exc:
            self.send_http_error(HttpError(409, "busy", "another maintenance operation is running"),
                                 {"running_job": str(exc)})
        except ListenerError as exc:
            self.send_http_error(HttpError(400, exc.code, exc.message))

    do_GET = _dispatch
    do_POST = _dispatch
    do_PUT = _dispatch
    do_PATCH = _dispatch
    do_DELETE = _dispatch

    def _static(self, path: str):
        name, ctype = STATIC_FILES[path]
        with open(os.path.join(STATIC_DIR, name), "rb") as fh:
            self.send_bytes(200, fh.read(), ctype)

    # ---- API handlers -------------------------------------------------
    def api_status(self, body):
        app = self.server.app
        out = {
            "service": {
                "cli": app.cli.binary,
                "cli_available": app.cli.available(),
                "state": app.cli.state,
                "service_dir": app.service_dir,
                "listener": app.listener.status(),
                "share": app.share.status(),
                "notice": app.config.notice(),
                "running_job": app.jobs.running(),
            }
        }
        try:
            out["core"] = app.cli.run("status", timeout=60)
        except CliError as exc:
            out["core_error"] = exc.payload
        self.send_json(200, out)

    def api_register(self, body):
        path = _req_str(body, "path")
        if not os.path.isabs(path):
            raise HttpError(400, "invalid_argument", "store path must be absolute")
        check_arg(path, "path")
        self.send_json(200, self.server.app.cli.run("register", path))

    def api_mkdir(self, body):
        name = check_arg(_req_str(body, "name"), "name")
        replicas = body.get("replicas")
        if not isinstance(replicas, int) or isinstance(replicas, bool) or not 1 <= replicas <= 64:
            raise HttpError(400, "invalid_argument", "replicas must be an integer 1-64")
        self.send_json(200, self.server.app.cli.run("mkdir", name, str(replicas)))

    def _job(self, kind: str, params: dict, *argv: str, on_done=None):
        cli = self.server.app.cli
        job = self.server.app.jobs.submit(kind, params, lambda: cli.run(*argv), on_done)
        self.send_json(202, job)

    def api_check(self, body):
        self._job("check", {}, "check")

    def api_repair(self, body):
        d = _req_id(body, "dir")
        self._job("repair", {"dir": d}, "repair", d)

    def api_rebalance(self, body):
        d = _req_id(body, "dir")
        old = _req_str(body, "old_store")
        new = _req_str(body, "new_store")
        for v in (old, new):
            if not ID_RE.match(v):
                raise HttpError(400, "invalid_argument", "invalid store id")
        if old == new:
            raise HttpError(400, "invalid_argument", "old and new store must differ")
        self._job("rebalance", {"dir": d, "old_store": old, "new_store": new}, "rebalance", d, old, new)

    def api_cleanup_plan(self, body):
        self._job("cleanup-plan", {}, "cleanup-plan")

    def api_cleanup_apply(self, body):
        plan = _req_id(body, "plan_id")
        if body.get("confirm") is not True:
            raise HttpError(400, "confirmation_required", "set confirm: true to apply a cleanup plan")
        self._job("cleanup-apply", {"plan_id": plan}, "cleanup-apply", plan)

    # -- recovery (candidate DB rebuild / promote) --
    def api_rebuild(self, body):
        paths = body.get("store_paths")
        if not isinstance(paths, list) or not paths or len(paths) > 64:
            raise HttpError(400, "invalid_argument", "store_paths must be a non-empty list")
        for p in paths:
            if not isinstance(p, str) or not os.path.isabs(p):
                raise HttpError(400, "invalid_argument", "store paths must be absolute")
            check_arg(p, "store path")
        stamp = datetime.now(timezone.utc).strftime("%Y%m%dT%H%M%SZ")
        name = f"cand-{stamp}-{secrets.token_hex(4)}.db"
        cand = os.path.join(self.server.app.candidates_dir, name)
        self._job("rebuild", {"candidate": name, "store_paths": paths}, "rebuild", cand, *paths)

    def _candidate_path(self, name) -> str:
        if not isinstance(name, str) or not CANDIDATE_RE.match(name):
            raise HttpError(400, "invalid_argument", "invalid candidate name")
        path = os.path.join(self.server.app.candidates_dir, name)
        if not os.path.isfile(path):
            raise HttpError(404, "not_found", "candidate not found")
        return path

    def api_candidates(self, body):
        d = self.server.app.candidates_dir
        items = []
        for name in sorted(os.listdir(d), reverse=True):
            if CANDIDATE_RE.match(name):
                st = os.stat(os.path.join(d, name))
                items.append({"name": name, "size": st.st_size,
                              "modified": datetime.fromtimestamp(st.st_mtime, timezone.utc).isoformat()})
        self.send_json(200, {"candidates": items})

    def api_promote(self, body):
        path = self._candidate_path(body.get("candidate"))
        if body.get("confirm") != "PROMOTE":
            raise HttpError(400, "confirmation_required", 'type "PROMOTE" to confirm')
        self._job("promote", {"candidate": os.path.basename(path)}, "promote", path)

    def api_discard(self, body):
        path = self._candidate_path(body.get("candidate"))
        os.unlink(path)
        self.send_json(200, {"ok": True})

    # -- jobs --
    def api_jobs(self, body):
        self.send_json(200, {"jobs": self.server.app.jobs.list(), "running": self.server.app.jobs.running()})

    def api_job(self, job_id, body):
        job = self.server.app.jobs.get(job_id)
        if job is None:
            raise HttpError(404, "not_found")
        self.send_json(200, job)

    # -- bin (admin-only: deleted dirs, folders and files) --
    def bin_list(self):
        if self.command != "GET":
            raise HttpError(405, "method_not_allowed", headers={"Allow": "GET"})
        try:
            res = self.server.app.cli.run("trash-list", timeout=120)
        except CliError as exc:
            raise cli_http_error(exc)
        items = res.get("items")
        if not isinstance(items, list):
            raise HttpError(500, "cli_bad_output", "core trash-list did not return items")
        self.send_json(200, {"items": [i for i in items if isinstance(i, dict)]})

    def bin_restore(self):
        if self.command != "POST":
            raise HttpError(405, "method_not_allowed", headers={"Allow": "POST"})
        item = _req_str(self.read_json_body(), "id")
        if not BIN_ID_RE.match(item):
            raise HttpError(400, "invalid_argument", "invalid bin item id")
        try:
            self.send_json(200, self.server.app.cli.run("trash-restore", item))
        except CliError as exc:
            raise cli_http_error(exc)

    # -- user listener (plain HTTP, no authentication) --
    def _listener_view(self, status: dict) -> dict:
        app = self.server.app
        return {"config": app.config.listener(), "status": status, "notice": app.config.notice(),
                "migration_error": app.config.migration_error}

    def api_listener_get(self, body):
        self.send_json(200, self._listener_view(self.server.app.listener.status()))

    def api_listener_put(self, body):
        self.send_json(200, self._listener_view(self.server.app.listener.apply(body)))

    # -- network share (WebDAV, plain HTTP, no authentication) --
    def _share_view(self, status: dict) -> dict:
        app = self.server.app
        return {"config": app.config.share(), "status": status}

    def api_share_get(self, body):
        self.send_json(200, self._share_view(self.server.app.share.status()))

    def api_share_put(self, body):
        self.send_json(200, self._share_view(self.server.app.share.apply(body)))


ROUTES = {
    ("GET", "/api/status"): AdminHandler.api_status,
    ("POST", "/api/stores"): AdminHandler.api_register,
    ("POST", "/api/dirs"): AdminHandler.api_mkdir,
    ("POST", "/api/check"): AdminHandler.api_check,
    ("POST", "/api/repair"): AdminHandler.api_repair,
    ("POST", "/api/rebalance"): AdminHandler.api_rebalance,
    ("POST", "/api/cleanup/plan"): AdminHandler.api_cleanup_plan,
    ("POST", "/api/cleanup/apply"): AdminHandler.api_cleanup_apply,
    ("POST", "/api/recovery/rebuild"): AdminHandler.api_rebuild,
    ("GET", "/api/recovery/candidates"): AdminHandler.api_candidates,
    ("POST", "/api/recovery/promote"): AdminHandler.api_promote,
    ("POST", "/api/recovery/discard"): AdminHandler.api_discard,
    ("GET", "/api/jobs"): AdminHandler.api_jobs,
    ("GET", "/api/listener"): AdminHandler.api_listener_get,
    ("PUT", "/api/listener"): AdminHandler.api_listener_put,
    ("GET", "/api/share"): AdminHandler.api_share_get,
    ("PUT", "/api/share"): AdminHandler.api_share_put,
}
PREFIX_ROUTES = {
    ("GET", "/api/jobs/"): AdminHandler.api_job,
}
