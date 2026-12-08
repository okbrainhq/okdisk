"""Managed DAV control peer for service_test.py; never opened on non-test state."""

import argparse
import json
import os
from pathlib import Path
import socket
import time

p = argparse.ArgumentParser()
p.add_argument("--state", type=Path, required=True)
p.add_argument("--ctl", required=True)
p.add_argument("--max-bytes", type=int, required=True)
p.add_argument("--listen-fd", type=int, required=True)
p.add_argument("--control-fd", type=int, required=True)
p.add_argument("--writable", action="store_true")
a = p.parse_args()
with socket.socket(fileno=a.listen_fd) as listener, socket.socket(fileno=a.control_fd) as control:
    listener.setblocking(False)
    try:
        conn, _ = listener.accept()
    except BlockingIOError:  # no clients yet; a non-listening FD raises a different error
        pass
    else:
        conn.close()
    host, port, *_ = listener.getsockname()
    prefix = a.state / str(port)
    mode = prefix.with_suffix(".mode").read_text() if prefix.with_suffix(".mode").exists() else ""

    def record(value):
        with prefix.with_suffix(".log").open("a") as log:
            print(json.dumps(value), file=log)

    record(dict(pid=os.getpid(), state=str(a.state), ctl=a.ctl, max_bytes=a.max_bytes,
                tmpdir=os.environ["TMPDIR"], host=host, writable=a.writable))
    if mode == "exit":
        raise SystemExit(27)
    if mode == "bad-ready":
        control.sendall(b"?")
        control.recv(1)
        raise SystemExit(0)
    if mode == "no-ready":
        # Simulate a child waiting on unavailable resources at startup.
        control.recv(1)
        raise SystemExit(0)
    control.sendall(b"!")
    while command := control.recv(1):
        record(command.decode())
        if command == b"D":
            if mode == "eof-drain":
                continue
            listener.close()
        elif mode == "no-ack":
            continue
        control.sendall(b"=")
    record("EOF")
    if mode == "slow-drain":
        while not prefix.with_suffix(".release").exists():
            time.sleep(0.01)
