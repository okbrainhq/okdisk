"""Admin site + admin JSON API, bound to 127.0.0.1 only.

Security model:
  * Listener is loopback-only (127.0.0.1); there is no option to change that.
  * Host header must be 127.0.0.1:<port> or localhost:<port> (DNS-rebinding guard).
  * Login exchanges the admin token (``SERVICE_DIR/admin.token``, 0600) for an
    HttpOnly, SameSite=Strict session cookie and a per-session CSRF token.
  * Every state-changing request needs the session cookie, a matching
    ``X-CSRF-Token`` header, ``Content-Type: application/json`` bodies, and a
    same-origin ``Origin`` / ``Sec-Fetch-Site`` when the browser sends them.
"""

from __future__ import annotations

import hmac
import os
import re
import secrets
import threading
import time
from datetime import datetime, timezone

from .cli import CliError, check_arg
from .httpbase import BaseHandler, BoundedServer, HttpError
from .jobs import BusyError
from .listener import ListenerError

STATIC_DIR = os.path.join(os.path.dirname(os.path.abspath(__file__)), "static")
STATIC_FILES = {
    "/": ("index.html", "text/html; charset=utf-8"),
    "/static/app.js": ("app.js", "text/javascript; charset=utf-8"),
    "/static/app.css": ("app.css", "text/css; charset=utf-8"),
}
SESSION_COOKIE = "okdisk_admin"
SESSION_TTL = 12 * 3600
CANDIDATE_RE = re.compile(r"^cand-[0-9TZ-]+-[0-9a-f]{8}\.db$")
ID_RE = re.compile(r"^[0-9a-f]{32}$")  # core dir/store/plan ids: 32 lowercase hex

CSP = ("default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; "
       "img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'")


class Sessions:
    def __init__(self):
        self._lock = threading.Lock()
        self._sessions: dict[str, dict] = {}

    def create(self) -> tuple[str, str]:
        sid, csrf = secrets.token_urlsafe(32), secrets.token_urlsafe(32)
        with self._lock:
            now = time.time()
            self._sessions = {k: v for k, v in self._sessions.items() if v["expires"] > now}
            self._sessions[sid] = {"csrf": csrf, "expires": now + SESSION_TTL}
        return sid, csrf

    def get(self, sid: str | None) -> dict | None:
        if not sid:
            return None
        with self._lock:
            sess = self._sessions.get(sid)
            if not sess or sess["expires"] < time.time():
                self._sessions.pop(sid, None)
                return None
            sess["expires"] = time.time() + SESSION_TTL
            return dict(sess)

    def delete(self, sid: str | None):
        with self._lock:
            self._sessions.pop(sid or "", None)


class AdminServer(BoundedServer):
    def __init__(self, app, port: int):
        super().__init__(("127.0.0.1", port), AdminHandler, max_connections=32, conn_timeout=60)
        self.app = app
        self.sessions = Sessions()
        self.port = self.server_address[1]
        app.admin_port = self.port
        app.listener.admin_port = self.port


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


class AdminHandler(BaseHandler):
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

    def _cookie_sid(self) -> str | None:
        raw = self.headers.get("Cookie") or ""
        for part in raw.split(";"):
            k, _, v = part.strip().partition("=")
            if k == SESSION_COOKIE:
                return v
        return None

    def _require_session(self, mutating: bool) -> dict:
        sess = self.server.sessions.get(self._cookie_sid())
        if sess is None:
            raise HttpError(401, "unauthorized", "log in first")
        if mutating:
            sent = self.headers.get("X-CSRF-Token") or ""
            if not hmac.compare_digest(sent.encode(), sess["csrf"].encode()):
                raise HttpError(403, "csrf_failed", "missing or invalid CSRF token")
        return sess

    # ---- dispatch -----------------------------------------------------
    def _dispatch(self):
        try:
            self._check_host_origin()
            path = self.path.split("?", 1)[0]
            if self.command == "GET" and path in STATIC_FILES:
                return self._static(path)
            if not path.startswith("/api/"):
                raise HttpError(404, "not_found")
            if path == "/api/login" and self.command == "POST":
                return self._login()
            if path == "/api/session" and self.command == "GET":
                sess = self.server.sessions.get(self._cookie_sid())
                return self.send_json(200, {"authenticated": sess is not None,
                                            "csrf": sess["csrf"] if sess else None})
            mutating = self.command != "GET"
            self._require_session(mutating)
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
    do_DELETE = _dispatch

    def _static(self, path: str):
        name, ctype = STATIC_FILES[path]
        with open(os.path.join(STATIC_DIR, name), "rb") as fh:
            self.send_bytes(200, fh.read(), ctype)

    def _login(self):
        body = self.read_json_body()
        token = body.get("token")
        expected = self.server.app.config.admin_token
        if not isinstance(token, str) or not hmac.compare_digest(token.strip().encode(), expected.encode()):
            time.sleep(0.5)  # slow down guessing
            raise HttpError(401, "unauthorized", "invalid admin token")
        old = self._cookie_sid()
        self.server.sessions.delete(old)
        sid, csrf = self.server.sessions.create()
        cookie = f"{SESSION_COOKIE}={sid}; HttpOnly; SameSite=Strict; Path=/; Max-Age={SESSION_TTL}"
        self.send_json(200, {"authenticated": True, "csrf": csrf}, {"Set-Cookie": cookie})

    # ---- API handlers -------------------------------------------------
    def api_logout(self, body):
        self.server.sessions.delete(self._cookie_sid())
        self.send_json(200, {"ok": True}, {"Set-Cookie": f"{SESSION_COOKIE}=; HttpOnly; SameSite=Strict; Path=/; Max-Age=0"})

    def api_status(self, body):
        app = self.server.app
        out = {
            "service": {
                "cli": app.cli.binary,
                "cli_available": app.cli.available(),
                "state": app.cli.state,
                "service_dir": app.service_dir,
                "listener": app.listener.status(),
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

    # -- user listener + tokens --
    def api_listener_get(self, body):
        app = self.server.app
        self.send_json(200, {"config": app.config.listener(), "status": app.listener.status()})

    def api_listener_put(self, body):
        app = self.server.app
        status = app.listener.apply(body)
        self.send_json(200, {"config": app.config.listener(), "status": status})

    def api_tokens(self, body):
        self.send_json(200, {"tokens": self.server.app.config.list_tokens()})

    def api_token_create(self, body):
        name = _req_str(body, "name")
        if len(name) > 64 or any(ord(c) < 0x20 for c in name):
            raise HttpError(400, "invalid_argument", "invalid token name")
        record, token = self.server.app.config.create_token(name)
        self.send_json(201, {"token": token, **record})

    def api_token_delete(self, token_id, body):
        if not self.server.app.config.revoke_token(token_id):
            raise HttpError(404, "not_found")
        self.send_json(200, {"ok": True})


ROUTES = {
    ("POST", "/api/logout"): AdminHandler.api_logout,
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
    ("GET", "/api/tokens"): AdminHandler.api_tokens,
    ("POST", "/api/tokens"): AdminHandler.api_token_create,
}
PREFIX_ROUTES = {
    ("GET", "/api/jobs/"): AdminHandler.api_job,
    ("DELETE", "/api/tokens/"): AdminHandler.api_token_delete,
}
