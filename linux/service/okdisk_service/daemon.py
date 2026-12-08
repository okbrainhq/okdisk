"""okdiskd entry point."""

from __future__ import annotations

import argparse
import logging
import os
import signal
import sys
import threading
import time

from .admin import AdminServer
from .app import Service, ServiceSetupError
from .cli import Cli


def parse_args(argv=None):
    p = argparse.ArgumentParser(prog="okdiskd", description="OKDisk daemon (admin site + user API)")
    p.add_argument("--state", required=True, help="core state directory passed to okdiskctl --state")
    p.add_argument("--cli", default="build/okdiskctl", help="path to the okdiskctl binary")
    p.add_argument("--service-dir", help="service config/temp dir (default: <state>.service)")
    p.add_argument("--admin-port", type=int, default=8770, help="admin port on 127.0.0.1 (default 8770)")
    p.add_argument("--cli-timeout", type=float, default=3600.0, help="max seconds per okdiskctl call")
    p.add_argument("--max-transfers", type=int, default=8, help="concurrent user uploads/downloads")
    p.add_argument("--max-temp-bytes", type=int, default=8 << 30, help="aggregate transfer staging budget")
    p.add_argument("--disk-reserve", type=int, default=256 << 20, help="free bytes to keep on the temp fs")
    # Accepted (and ignored) so that service units from earlier versions keep starting:
    # there is no admin login any more.
    p.add_argument("--print-login-url", action="store_true", help=argparse.SUPPRESS)
    p.add_argument("--shutdown-grace", type=float, default=30.0,
                   help="on SIGTERM/SIGINT, seconds to let in-flight requests and a running job finish "
                        "(a second signal skips the wait)")
    p.add_argument("--log-level", default="INFO")
    return p.parse_args(argv)


STOP_POLL = 0.2  # seconds; bounds how long a received stop signal can go unnoticed


def install_signal_handlers(signals: list) -> None:
    """SIGTERM/SIGINT only append to ``signals``: no locks are taken in the handler (an
    Event.set() there can deadlock against the interrupted main thread), and the main thread
    polls the list instead of blocking without a timeout, so a signal is never left unserved."""
    def _record(signum, _frame):
        signals.append(signum)

    signal.signal(signal.SIGTERM, _record)
    signal.signal(signal.SIGINT, _record)


def drain(admin, app, grace: float, signals: list, log) -> bool:
    """Graceful stop: refuse new work, let in-flight requests and a running job finish (bounded
    by ``grace``; a further signal cuts it short), then close. Returns True if nothing was left
    running. Abandoned okdiskctl children keep running to completion on their own; the core is
    crash-safe either way, but their acknowledgement is lost."""
    app.jobs.close()
    admin.begin_drain()
    admin.shutdown()
    admin.server_close()
    servers = [admin] + app.listener.drain() + app.share.drain()
    deadline = time.monotonic() + max(0.0, grace)
    drained = False
    while True:
        busy = sum(s.active_requests() for s in servers)
        job = app.jobs.running()
        if busy == 0 and job is None:
            drained = True
            break
        # signals[0] started the shutdown; any further one (even within the same poll) cuts it short
        if len(signals) > 1 or time.monotonic() >= deadline:
            log.warning("shutdown: abandoning %d in-flight request(s)%s", busy,
                        f" and running job {job}" if job else "")
            break
        time.sleep(0.05)
    app.close()
    return drained


def main(argv=None, signals: list | None = None) -> int:
    # Handlers first: an early SIGTERM must lead to an orderly exit, not the default kill.
    signals = signals if signals is not None else []
    install_signal_handlers(signals)
    args = parse_args(argv)
    logging.basicConfig(level=args.log_level.upper(), format="%(asctime)s %(name)s %(levelname)s %(message)s")
    log = logging.getLogger("okdisk.daemon")
    os.umask(0o077)
    state = os.path.abspath(args.state)
    service_dir = os.path.abspath(args.service_dir or state.rstrip("/") + ".service")
    cli = Cli(args.cli, state, timeout=args.cli_timeout)
    if not cli.available():
        log.warning("okdiskctl not found/executable at %s (build it with `make build`)", cli.binary)
    try:
        app = Service(cli=cli, service_dir=service_dir, admin_port=args.admin_port,
                      max_transfers=args.max_transfers, max_temp_bytes=args.max_temp_bytes,
                      disk_reserve=args.disk_reserve)
    except ServiceSetupError as exc:
        print(f"okdiskd: {exc}", file=sys.stderr)
        return 2
    try:
        admin = AdminServer(app, args.admin_port)
    except OSError as exc:
        print(f"okdiskd: cannot bind admin listener 127.0.0.1:{args.admin_port}: {exc}", file=sys.stderr)
        app.close()
        return 1
    if not signals:
        app.listener.start_from_config()
        app.share.start_from_config()
    thread = threading.Thread(target=admin.serve_forever, kwargs={"poll_interval": 0.2}, daemon=True)
    thread.start()
    log.info("admin site: http://127.0.0.1:%d/ (loopback only)", admin.port)
    print(f"okdiskd: admin site http://127.0.0.1:{admin.port}/", flush=True)
    if args.print_login_url:
        log.warning("--print-login-url is obsolete and ignored")
    if app.config.notice():
        log.warning("%s", app.config.notice())
    lst = app.listener.status()
    if lst["running"]:
        log.info("user API listening on http://%s:%s", lst["host"], lst["port"])
    elif lst["error"]:
        log.error("user API listener error: %s", lst["error"])
    shr = app.share.status()
    if shr["running"]:
        log.info("network share (WebDAV) listening on http://%s:%s/ (%s)", shr["host"], shr["port"],
                 "read-write" if shr["writable"] else "read-only")
    elif shr["error"]:
        log.error("network share error: %s", shr["error"])
    while not signals:
        time.sleep(STOP_POLL)
    log.info("shutting down (signal %d); draining for up to %.0fs", signals[0], args.shutdown_grace)
    if drain(admin, app, args.shutdown_grace, signals, log):
        log.info("shutdown complete")
        return 0
    # Work was abandoned: daemon threads may still be running. Flush and leave without interpreter
    # finalization, which can deadlock or abort on locks held by those threads.
    logging.shutdown()
    sys.stdout.flush()
    os._exit(1)
