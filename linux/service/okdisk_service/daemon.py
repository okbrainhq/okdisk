"""okdiskd entry point."""

from __future__ import annotations

import argparse
import logging
import os
import signal
import sys
import threading

from .admin import AdminServer
from .app import Service, ServiceSetupError
from .cli import Cli


def parse_args(argv=None):
    p = argparse.ArgumentParser(prog="okdiskd", description="OKDisk Linux daemon (admin site + user API)")
    p.add_argument("--state", required=True, help="core state directory passed to okdiskctl --state")
    p.add_argument("--cli", default="build/okdiskctl", help="path to the okdiskctl binary")
    p.add_argument("--service-dir", help="service config/temp dir (default: <state>.service)")
    p.add_argument("--admin-port", type=int, default=8770, help="admin port on 127.0.0.1 (default 8770)")
    p.add_argument("--cli-timeout", type=float, default=3600.0, help="max seconds per okdiskctl call")
    p.add_argument("--max-transfers", type=int, default=8, help="concurrent user uploads/downloads")
    p.add_argument("--max-temp-bytes", type=int, default=8 << 30, help="aggregate upload temp budget")
    p.add_argument("--disk-reserve", type=int, default=256 << 20, help="free bytes to keep on the temp fs")
    p.add_argument("--print-login-url", action="store_true",
                   help="print a one-click login URL (contains the admin token) to stdout")
    p.add_argument("--log-level", default="INFO")
    return p.parse_args(argv)


def main(argv=None) -> int:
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
    app.listener.start_from_config()

    stop = threading.Event()

    def _stop(*_):
        stop.set()

    signal.signal(signal.SIGTERM, _stop)
    signal.signal(signal.SIGINT, _stop)
    thread = threading.Thread(target=admin.serve_forever, kwargs={"poll_interval": 0.2}, daemon=True)
    thread.start()
    log.info("admin site: http://127.0.0.1:%d/  (admin token in %s)", admin.port, app.config.token_path)
    print(f"okdiskd: admin site http://127.0.0.1:{admin.port}/ ; token file {app.config.token_path}", flush=True)
    if args.print_login_url:
        print(f"okdiskd: log in at http://127.0.0.1:{admin.port}/#token={app.config.admin_token}", flush=True)
    lst = app.listener.status()
    if lst["running"]:
        log.info("user API listening on %s:%s (tls=%s)", lst["host"], lst["port"], lst["tls"])
    elif lst["error"]:
        log.error("user API listener error: %s", lst["error"])
    stop.wait()
    log.info("shutting down")
    admin.shutdown()
    admin.server_close()
    app.close()
    return 0
