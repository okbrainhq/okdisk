"""Private real-core fixture and DAV wire helpers for the native DAV harness."""

import argparse
from contextlib import contextmanager
from dataclasses import dataclass
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import socket
import subprocess
import sys
import time
from urllib.parse import quote, unquote, urlsplit
import wave
import xml.etree.ElementTree as ET

ROOT = Path(__file__).resolve().parents[2]
HOST = "127.0.0.1"
MIB = 1 << 20
DIR = "dav-smoke"
FOLDER = "Browse & seek"
NESTED = "nested"
ESCAPED = '100% & <\u96ea> #?.txt'
MEDIA = "indexed.wav"
PAYLOAD = b"fixture bytes: readonly\x00\xff\n"
MTIME = 1700000000
# Deliberately unaligned and crossing the 64 KiB verification block boundary.
CROSS_START, CROSS_END = (5 << 20) + 65536 - 113, (5 << 20) + 65536 + 3982
DAV = "{DAV:}"
ALLPROP = b'<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'


def check(condition, message):
    if not condition:
        raise AssertionError(message)


def target(*segments, collection=False):
    return "/" + "/".join(quote(part, safe="") for part in segments) + ("/" if collection else "")


DIR_URL = target(DIR, collection=True)
FOLDER_URL = target(DIR, FOLDER, collection=True)
ESCAPED_URL = target(DIR, FOLDER, ESCAPED)
MEDIA_URL = target(DIR, FOLDER, MEDIA)
NESTED_URL = target(DIR, FOLDER, NESTED, collection=True)


def common_args(description, default_backend):
    parser = argparse.ArgumentParser(description=description)
    parser.add_argument("--backend", choices=("python", "native", "both"), default=default_backend)
    parser.add_argument("--cli", type=Path, default=ROOT / "build" / "okdiskctl")
    parser.add_argument("--native", type=Path, default=ROOT / "build" / "okdisk-dav")
    parser.add_argument("--entries", type=int, default=48, help="small files; three other children are added")
    parser.add_argument("--media-mib", type=int, default=32, help="WAV size, including header (32–96 MiB)")
    return parser


def backends(parser, args):
    if not 16 <= args.entries <= 512 or not 32 <= args.media_mib <= 96:
        parser.error("need 16–512 --entries and 32–96 --media-mib")
    names = ("python", "native") if args.backend == "both" else (args.backend,)
    for path in (args.cli, args.native) if "native" in names else (args.cli,):
        if not path.is_file() or not os.access(path, os.X_OK):
            parser.error(f"missing executable: {path} (use --backend python for the standalone baseline)")
    return names


class Fixture:
    def __init__(self, root, cli, entries, media_mib):
        self.root = root.resolve()
        self.state = self.root / "state"
        self.cli = cli.resolve()
        self.media = self.root / MEDIA
        self.size = media_mib * MIB
        self.names = {f"entry-{n:04d}.txt" for n in range(entries)}
        stores = [self.root / f"replica-{n}" for n in range(2)]
        for store in stores:
            store.mkdir()
            self.core("register", store)
        directory = self.core("mkdir", DIR, "2")
        self.dir_id = directory["id"]
        check(directory["replicas"] == 2 and len(directory["stores"]) == 2, directory)
        self.core("folder-create", self.dir_id, f"{FOLDER}/{NESTED}")
        src = self.root / "small.src"
        src.write_bytes(PAYLOAD)
        for name in sorted(self.names | {f"{NESTED}/grandchild.txt"}):
            self.core("put", self.dir_id, f"{FOLDER}/{name}", src)
        self.core("create-with-attrs", self.dir_id, f"{FOLDER}/{ESCAPED}", src,
                  f"-1:-1:{MTIME * 10**9}")

        # Deterministic non-sparse PCM; blocks differ across offsets (unlike repeating a pattern).
        with wave.open(str(self.media), "wb") as wav:
            wav.setparams((2, 2, 48000, 0, "NONE", "not compressed"))
            remaining = self.size - 44
            for n in range(media_mib):
                part = min(remaining, MIB)
                wav.writeframesraw(hashlib.shake_256(f"okdisk-dav-v1:{n}".encode()).digest(part))
                remaining -= part
        self.sha = self.core("put", self.dir_id, f"{FOLDER}/{MEDIA}", self.media)["sha256"]
        check(self.media.stat().st_size == self.size, "invalid WAV fixture size")
        for store in stores:
            obj = store / "objects" / self.sha[:2] / self.sha
            check(obj.stat().st_size == self.size, f"missing replica: {obj}")
        trees = list(self.state.glob(f"range-v1/*/{self.sha[:2]}/{self.sha}.tree"))
        check(len(trees) == 1 and trees[0].stat().st_size and trees[0].with_suffix(".root").stat().st_size,
              "fixture is missing a complete range index")
        out = self.root / "range-probe"
        # The core command guards logical object size, not the published slice size.
        probe = self.core("get-range", self.dir_id, f"{FOLDER}/{MEDIA}", out,
                          CROSS_START, CROSS_END, self.sha, self.size)
        expected = self.span(CROSS_START, CROSS_END)
        check(probe["range_verification"] == "blocks-v1" and out.read_bytes() == expected,
              f"fixture range verification failed: {probe}")
        self.core_probe = {k: probe[k] for k in ("range_verification", "object_bytes_read", "range_index_bytes_read")}
        self.core_probe["staged_bytes"] = out.stat().st_size
        out.unlink()
        self.folder_listing = {
            unquote(FOLDER_URL): True, unquote(NESTED_URL): True,
            unquote(ESCAPED_URL): False, unquote(MEDIA_URL): False,
            **{unquote(target(DIR, FOLDER, name)): False for name in self.names},
        }

    def core(self, *args):
        cmd = [str(self.cli), "--state", str(self.state), *map(str, args)]
        proc = subprocess.run(cmd, capture_output=True, timeout=60, check=False)
        check(proc.returncode == 0, f"{cmd}: rc={proc.returncode}, {proc.stdout!r}, {proc.stderr!r}")
        return json.loads(proc.stdout)

    def span(self, first, last):
        with self.media.open("rb") as file:
            file.seek(first)
            return file.read(last - first + 1)


def free_ports(count):
    # Hold each reservation until all are allocated; release just before launching the server.
    sockets = []
    try:
        for _ in range(count):
            sock = socket.socket()
            sockets.append(sock)
            sock.bind((HOST, 0))
        return [sock.getsockname()[1] for sock in sockets]
    finally:
        for sock in sockets:
            sock.close()


def connection(port, timeout=30):
    return http.client.HTTPConnection(HOST, port, timeout=timeout)


@contextmanager
def server(fixture, backend, native, label=None, cli_override=None, max_bytes=None):
    work = fixture.root / (label or backend)
    work.mkdir()
    scratch = work / "tmp"
    scratch.mkdir()
    env = {**os.environ, "TMPDIR": str(scratch)}
    if backend == "python":
        # Pin legacy daemons too; current daemons use the saved engine below.
        env["OKDISK_DAV_BACKEND"] = "python"
        port, admin = free_ports(2)
        service = work / "service"
        service.mkdir(mode=0o700)
        (service / ".okdisk-service").write_text("okdiskd service directory\n", encoding="utf-8")
        (service / "service.json").write_text(json.dumps({
            "version": 2, "user_listener": {"enabled": False},
            "share": {"enabled": True, "host": HOST, "port": port, "writable": False, "backend": "python"},
        }), encoding="utf-8")
        cmd = [sys.executable, "-IB", str(ROOT / "linux/service/okdiskd.py"),
               "--state", str(fixture.state), "--cli", str(cli_override or fixture.cli),
               "--service-dir", str(service), "--admin-port", str(admin), "--disk-reserve", "0",
               "--cli-timeout", "30"]
    else:
        port, = free_ports(1)
        cmd = [str(native.resolve()), "--state", str(fixture.state), "--host", HOST, "--port", str(port)]
        if max_bytes is not None:
            cmd += ["--max-bytes", str(max_bytes)]
    log = work / "server.log"
    with log.open("wb") as output, subprocess.Popen(
        cmd, cwd=work, env=env, stdin=subprocess.DEVNULL,
        stdout=output, stderr=subprocess.STDOUT,
    ) as proc:
        try:
            deadline = time.monotonic() + 10
            while True:
                conn = connection(port, timeout=0.5)
                try:
                    probe = request(conn, "OPTIONS", "/")
                    if probe.status in (200, 204) and probe.header("DAV"):
                        break
                    raise RuntimeError(f"unexpected DAV readiness response: {probe}")
                except OSError as exc:
                    if proc.poll() is not None or time.monotonic() >= deadline:
                        raise RuntimeError(f"{backend} not ready: {cmd}") from exc
                    time.sleep(0.05)
                finally:
                    conn.close()
            yield port
        except Exception:
            with log.open("rb") as reader:
                reader.seek(max(0, log.stat().st_size - 6000))
                print(f"{backend} server log:\n" + reader.read().decode(errors="replace"), file=sys.stderr)
            raise
        finally:
            if proc.poll() is None:
                proc.terminate()
                try:
                    proc.wait(timeout=10)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()


@dataclass
class Reply:
    response: http.client.HTTPResponse
    body: bytes
    first_ms: float
    total_ms: float

    @property
    def status(self):
        return self.response.status

    def header(self, name):
        return self.response.getheader(name)


def request(conn, method, path, body=None, headers=None, limit=4 * MIB):
    """Measure client-side time through the first decoded body byte and complete read."""
    started = time.perf_counter_ns()
    conn.request(method, path, body=body, headers=headers or {})
    response = conn.getresponse()
    first = response.read(1)
    first_ns = time.perf_counter_ns()
    rest = response.read(limit)  # one byte beyond the limit, including `first`
    done = time.perf_counter_ns()
    check(len(first) + len(rest) <= limit, f"{method} {path}: body exceeded {limit} bytes")
    if method != "HEAD" and not response.chunked and response.getheader("Content-Length") is not None:
        if response.status not in (204, 304):
            check(int(response.getheader("Content-Length")) == len(first) + len(rest),
                  f"{method} {path}: response Content-Length mismatch")
    return Reply(response, first + rest, (first_ns - started) / 1e6, (done - started) / 1e6)


def propfind(conn, path, depth="1", body=ALLPROP):
    return request(conn, "PROPFIND", path, body, {"Depth": depth, "Content-Type": "application/xml; charset=utf-8"})


def expect(reply, *codes):
    check(reply.status in codes, f"expected {codes}, got {reply.status}: {reply.body[:800]!r}")
    return reply


def multistatus(reply):
    expect(reply, 207)
    xml = ET.fromstring(reply.body)
    check(xml.tag == DAV + "multistatus", f"wrong XML root {xml.tag}")
    resources = {}
    for response in xml.findall(DAV + "response"):
        hrefs = response.findall(DAV + "href")
        check(len(hrefs) == 1 and hrefs[0].text, "DAV response has no unique href")
        url = urlsplit(hrefs[0].text)
        check(url.path.startswith("/") and not url.query and not url.fragment
              and url.path.isascii() and not re.search(r'%(?![0-9A-Fa-f]{2})|[\x00-\x20<>"]', url.path),
              f"invalid escaped href: {hrefs[0].text!r}")
        path = unquote(url.path, errors="strict")
        check(path not in resources, f"duplicate DAV href: {path!r}")
        props = {}
        for propstat in response.findall(DAV + "propstat"):
            status = (propstat.findtext(DAV + "status") or "").split()
            box = propstat.find(DAV + "prop")
            check(len(status) >= 2 and status[0].startswith("HTTP/") and box is not None,
                  f"malformed propstat for {path}")
            for prop in box:
                check(prop.tag not in props, f"duplicate property {prop.tag} at {path}")
                props[prop.tag] = (int(status[1]), prop)
        check(props, f"no properties for {path}")
        resources[path] = props
    return resources


def listing(reply, expected):
    resources = multistatus(reply)
    check(resources.keys() == expected.keys(),
          f"DAV href mismatch: missing {expected.keys() - resources.keys()}, unexpected {resources.keys() - expected.keys()}")
    for path, collection in expected.items():
        code, element = resources[path][DAV + "resourcetype"]
        check(code == 200 and (element.find(DAV + "collection") is not None) == collection,
              f"wrong resourcetype for {path!r}")
    return resources


def verify_range(reply, fixture, first, last, expected=None):
    expect(reply, 206)
    if expected is None:
        expected = fixture.span(first, last)
    check(reply.header("Content-Range") == f"bytes {first}-{last}/{fixture.size}",
          f"wrong Content-Range: {reply.header('Content-Range')!r}")
    check(reply.header("Content-Length") == str(len(expected)), "wrong range Content-Length")
    check(reply.body == expected, f"wrong range bytes: {first}-{last} (received {len(reply.body)})")
