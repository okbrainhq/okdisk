"""Shared HTTP server/handler plumbing (stdlib only)."""

from __future__ import annotations

import ipaddress
import json
import logging
import socket
import ssl
import threading
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

log = logging.getLogger("okdisk.http")

MAX_JSON_BODY = 64 * 1024


class HttpError(Exception):
    def __init__(self, status: int, code: str, message: str | None = None, headers: dict | None = None):
        super().__init__(message or code)
        self.status = status
        self.code = code
        self.message = message or code
        self.headers = headers or {}


class BoundedServer(ThreadingHTTPServer):
    """Threading HTTP server with a connection cap, socket timeouts and
    per-connection TLS handshakes performed in the worker thread (so a slow
    client cannot stall ``accept``)."""

    daemon_threads = True
    allow_reuse_address = True
    request_queue_size = 64

    def __init__(self, address, handler, *, ssl_context: ssl.SSLContext | None = None,
                 max_connections: int = 64, conn_timeout: float = 60.0):
        host = address[0]
        try:
            if ipaddress.ip_address(host).version == 6:
                self.address_family = socket.AF_INET6
        except ValueError:
            pass
        self.ssl_context = ssl_context
        self.conn_timeout = conn_timeout
        self.generation = 0     # bumped on reconfiguration; older connections are retired
        self.retired = False    # set when the listener is stopped
        self.config_lock = threading.Lock()
        # Graceful shutdown: requests whose request line has been read are counted until their
        # response is written; once draining, further requests are refused with 503.
        self._req_lock = threading.Lock()
        self._active_requests = 0
        self._receiving: set = set()  # connections currently reading an upload body
        self.draining = False
        self._conn_local = threading.local()
        self._conn_slots = threading.BoundedSemaphore(max_connections)
        super().__init__(address, handler, bind_and_activate=False)
        try:
            if self.address_family == socket.AF_INET6:
                self.socket.setsockopt(socket.IPPROTO_IPV6, socket.IPV6_V6ONLY, 1)
            self.server_bind()
            self.server_activate()
        except BaseException:
            self.server_close()
            raise

    def server_bind(self):
        # Skip HTTPServer.server_bind's getfqdn() (slow DNS lookups).
        import socketserver
        socketserver.TCPServer.server_bind(self)
        host, port = self.server_address[:2]
        self.server_name = host
        self.server_port = port

    def process_request(self, request, client_address):
        if not self._conn_slots.acquire(blocking=False):
            # Over the connection cap: drop it rather than queue unbounded threads.
            try:
                request.close()
            except OSError:
                pass
            return
        try:
            super().process_request(request, client_address)
        except BaseException:
            self._conn_slots.release()
            raise

    def process_request_thread(self, request, client_address):
        try:
            super().process_request_thread(request, client_address)
        finally:
            self._conn_slots.release()

    def reconfigure(self, ssl_context, **attrs) -> None:
        """Atomically swap TLS context/attributes and retire older connections."""
        with self.config_lock:
            self.ssl_context = ssl_context
            for k, v in attrs.items():
                setattr(self, k, v)
            self.generation += 1

    def request_begin(self) -> bool:
        """Count a request in flight. Returns False if the server is draining (refuse it)."""
        with self._req_lock:
            self._active_requests += 1
            return not self.draining

    def request_end(self) -> None:
        with self._req_lock:
            self._active_requests -= 1

    def begin_drain(self) -> None:
        """Refuse every request not yet admitted; in-flight ones run to completion, except that
        uploads still receiving their body are cut off (nothing has been stored for them yet)."""
        with self._req_lock:
            self.draining = True
            # Under the lock: a handler either finished its body first (body_received() returned
            # True, so its put runs and is awaited) or is cut here and will never start the put.
            for sock in self._receiving:
                try:
                    if isinstance(sock, ssl.SSLSocket):
                        # A TLS record cut mid-read leaves the session unusable, so no 503 can
                        # follow: close both directions (the client sees a dropped, unapplied upload).
                        socket.socket.shutdown(sock, socket.SHUT_RDWR)
                    else:
                        # Plain HTTP: the read sees EOF at once and the handler still writes a 503.
                        sock.shutdown(socket.SHUT_RD)
                except OSError:
                    pass
            self._receiving.clear()

    def body_receiving(self, sock) -> bool:
        """Mark ``sock`` as reading an upload body. Returns False (refuse) if already draining."""
        with self._req_lock:
            if self.draining:
                return False
            self._receiving.add(sock)
            return True

    def body_received(self, sock) -> bool:
        """The body is complete (or failed). Returns True if the upload may proceed; False if a
        drain cut it off first, in which case nothing may be stored."""
        with self._req_lock:
            if sock in self._receiving:
                self._receiving.discard(sock)
                return True
            return False

    def active_requests(self) -> int:
        with self._req_lock:
            return self._active_requests

    def connection_generation(self) -> int:
        """Generation under which the current thread's connection was accepted."""
        return getattr(self._conn_local, "generation", -1)

    def finish_request(self, request, client_address):
        request.settimeout(self.conn_timeout)
        with self.config_lock:
            ctx, self._conn_local.generation = self.ssl_context, self.generation
        if ctx is not None:
            try:
                tls = ctx.wrap_socket(request, server_side=True)
            except (ssl.SSLError, OSError) as exc:
                log.info("TLS handshake failed from %s: %s", client_address[0], exc)
                return
            try:
                self.RequestHandlerClass(tls, client_address, self)
            finally:
                try:
                    tls.close()
                except OSError:
                    pass
            return
        self.RequestHandlerClass(request, client_address, self)

    def handle_error(self, request, client_address):
        log.exception("unhandled error serving %s", client_address[0])


class BaseHandler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "okdiskd"
    sys_version = ""

    extra_headers: dict = {}

    def handle(self):
        try:
            super().handle()
        except (BrokenPipeError, ConnectionResetError, TimeoutError, ssl.SSLError) as exc:
            # Client went away / stalled; nothing useful to send.
            log.debug("connection from %s ended: %s", self.client_address[0], exc)
            self.close_connection = True

    # ---- in-flight accounting (graceful shutdown) ----
    def handle_one_request(self):
        self._counted = False
        try:
            super().handle_one_request()
        finally:
            if self._counted:
                self._counted = False
                self.server.request_end()

    def _refuse_if_draining(self) -> bool:
        if self._admitted:
            return False
        self.close_connection = True
        self.send_http_error(HttpError(503, "shutting_down", "the service is shutting down; retry shortly",
                                       {"Retry-After": "5"}))
        return True

    # ---- request framing (checked before dispatch and before 100 Continue) ----
    def parse_request(self):
        self._framing_ok = False
        # Only reached once a request line was read: an idle keep-alive connection is not "in flight".
        if not self._counted:
            self._admitted = self.server.request_begin()
            self._counted = True
        if not super().parse_request():
            return False
        if self._refuse_if_draining():
            return False
        return self._check_framing()

    def handle_expect_100(self):
        if self._refuse_if_draining():
            return False
        if not self._check_framing():
            return False
        try:
            self.expect_100_precheck()
        except HttpError as err:
            self.close_connection = True
            self.send_http_error(err)
            return False
        return super().handle_expect_100()

    def expect_100_precheck(self) -> None:
        """Hook: raise HttpError to refuse a body before 100 Continue."""
        raise HttpError(417, "expectation_failed")

    def connection_check(self) -> None:
        """Hook: raise HttpError if this connection may no longer be used."""

    def _check_framing(self) -> bool:
        if self._framing_ok:
            return True
        try:
            self.connection_check()
            if self.headers.get_all("Transfer-Encoding"):
                raise HttpError(411, "length_required", "Transfer-Encoding is not accepted; send Content-Length")
            lengths = self.headers.get_all("Content-Length") or []
            if len(lengths) > 1:
                raise HttpError(400, "invalid_content_length", "duplicate Content-Length")
            if lengths:
                raw = lengths[0].strip()
                if not raw.isdigit() or len(raw) > 15:
                    raise HttpError(400, "invalid_content_length")
                if int(raw) > 0 and self.command in ("GET", "HEAD", "DELETE", "OPTIONS"):
                    raise HttpError(400, "unexpected_body", f"{self.command} must not carry a body")
        except HttpError as err:
            self.close_connection = True
            self.send_http_error(err)
            return False
        self._framing_ok = True
        return True

    def do_OPTIONS(self):
        # CORS preflights are never granted: no Access-Control-Allow-* header is ever sent, so a
        # browser refuses every cross-origin request that needs one (custom headers, JSON
        # bodies, PUT/DELETE).
        self.send_http_error(HttpError(405, "method_not_allowed", "OPTIONS / CORS is not supported",
                                       {"Allow": "GET, POST, PUT, DELETE"}))

    def content_length(self) -> int | None:
        raw = self.headers.get("Content-Length")
        return int(raw) if raw is not None else None

    def log_message(self, fmt, *args):  # route through logging; headers are never logged
        log.info("%s %s", self.client_address[0], fmt % args)

    def version_string(self):
        return self.server_version

    def security_headers(self) -> dict:
        return {
            "X-Content-Type-Options": "nosniff",
            "Cache-Control": "no-store",
            "Referrer-Policy": "no-referrer",
            "X-Frame-Options": "DENY",
        }

    def send_bytes(self, status: int, body: bytes, content_type: str, headers: dict | None = None):
        self.send_response(status)
        merged = self.security_headers()
        merged.update(self.extra_headers)
        merged.update(headers or {})
        merged["Content-Type"] = content_type
        merged["Content-Length"] = str(len(body))
        for k, v in merged.items():
            self.send_header(k, v)
        if self.close_connection:
            self.send_header("Connection", "close")
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    def send_json(self, status: int, obj, headers: dict | None = None):
        body = json.dumps(obj, sort_keys=True).encode("utf-8")
        self.send_bytes(status, body, "application/json; charset=utf-8", headers)

    def send_http_error(self, err: HttpError, extra: dict | None = None):
        payload = {"error": err.code}
        if err.message and err.message != err.code:
            payload["message"] = err.message
        detail = getattr(err, "extra", None)
        if detail:
            payload.update(detail)
        if extra:
            payload.update(extra)
        headers = dict(err.headers)
        if err.status == 503 and not getattr(err, "no_retry", False):
            headers.setdefault("Retry-After", "30")
        self.send_json(err.status, payload, headers)

    def read_json_body(self, limit: int = MAX_JSON_BODY) -> dict:
        ctype = (self.headers.get("Content-Type") or "").split(";")[0].strip().lower()
        n = self.content_length()
        if n is None:
            if self.command in ("POST", "PUT"):
                self.close_connection = True
                raise HttpError(411, "length_required")
            return {}
        if n > limit:
            self.close_connection = True
            raise HttpError(413, "too_large", f"JSON body limit is {limit} bytes")
        raw = self.rfile.read(n) if n else b""
        if len(raw) != n:
            self.close_connection = True
            raise HttpError(400, "incomplete_body")
        if n == 0:
            return {}
        if ctype != "application/json":
            raise HttpError(415, "unsupported_media_type", "Content-Type must be application/json")
        try:
            obj = json.loads(raw.decode("utf-8"))
        except (ValueError, UnicodeDecodeError):
            raise HttpError(400, "invalid_json")
        if not isinstance(obj, dict):
            raise HttpError(400, "invalid_json", "expected a JSON object")
        return obj

    def host_header(self) -> tuple[str, str]:
        """Return (hostname_lowercase, port_str) from the Host header."""
        host = (self.headers.get("Host") or "").strip().lower()
        if host.startswith("["):
            end = host.find("]")
            name, rest = host[: end + 1], host[end + 1:]
            port = rest[1:] if rest.startswith(":") else ""
            return name, port
        if ":" in host:
            name, port = host.rsplit(":", 1)
            return name, port
        return host, ""


def is_loopback(host: str) -> bool:
    try:
        return ipaddress.ip_address(host).is_loopback
    except ValueError:
        return host == "localhost"
