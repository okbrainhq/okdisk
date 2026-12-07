"""User data API (separate, disabled-by-default listener).

Plain HTTP on the configured address (loopback or a LAN IP); there is no TLS and no
authentication. Routes are listed in ``files.py`` (dirs, browse, folders, files). The admin API
and the bin (deleted items) are never routed here.

Browsers are not clients: requests carrying an ``Origin`` header or a cross-site/same-site
``Sec-Fetch-Site`` are refused, CORS preflights get 405 without any ``Access-Control-Allow-*``
header, and JSON bodies must be ``application/json``. On a loopback listener the ``Host`` must be
loopback; ``allowed_hosts`` restricts it further on any address.
"""

from __future__ import annotations

from .cli import CliError
from .files import (  # noqa: F401  (re-exported for callers of earlier versions)
    FilesApi,
    TransferBudget,
    cli_http_error,
    open_verified as _open_verified,
)
from .httpbase import BaseHandler, HttpError, is_loopback


class UserApiHandler(FilesApi, BaseHandler):
    """Handler bound to a specific listener; ``self.server.app`` is the Service."""

    files_prefix = ""

    def security_headers(self) -> dict:
        h = super().security_headers()
        h["Cross-Origin-Resource-Policy"] = "same-origin"  # no cross-site embedding of file bytes
        return h

    def transfer_limit(self) -> int:
        return int(self.server.listener_cfg["max_upload_bytes"])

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

    def setup(self):
        super().setup()
        # Connections accepted under an older listener configuration are retired.
        self._generation = self.server.connection_generation()

    def connection_check(self):
        if self.server.retired or self._generation != self.server.generation:
            raise HttpError(503, "listener_reconfigured", "listener settings changed; reconnect")

    def expect_100_precheck(self):
        try:
            self._gate()
            self._prechecked = self.upload_precheck()
        except CliError as exc:
            raise cli_http_error(exc)

    # ---- dispatch -----------------------------------------------------
    def _dispatch(self):
        try:
            self._gate()
            self.files_dispatch()
        except HttpError as err:
            self._close_if_body()
            self.send_http_error(err)
        except CliError as exc:
            self._close_if_body()
            self.send_http_error(cli_http_error(exc))

    def _close_if_body(self):
        if self.command in ("PUT", "POST", "PATCH") or (self.content_length() or 0) > 0:
            self.close_connection = True  # the body may be unread

    do_GET = _dispatch
    do_PUT = _dispatch
    do_POST = _dispatch
    do_PATCH = _dispatch
    do_DELETE = _dispatch
