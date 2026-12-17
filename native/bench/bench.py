#!/usr/bin/env python3
"""Self-contained loopback & split-network benchmark and verifier for OkDisk daemons.

Compares the real Go daemon (okdiskd) and native C daemon (okdisk-native) using
the same okdiskctl binary, separate deterministic scratch R=2 shares launched
via --state / --service-dir / --cli / --admin-port 0 + PUT /api/share, and
measuring both WebDAV (/Share/...) and okdisk:// (/_okdisk/v1/ with marker +
X-OKDisk-API: 1 header).

Supports three modes:
  --mode local  : single-host loopback mode (default, backward-compatible)
  --mode server : host daemons on an explicit private IPv4 + 2 ports with strict
                  /32 share ACL, loopback-only admin, bounded timeout & cleanup
  --mode client : remote benchmark & validation client (same script on Ubuntu)
                  against supplied --host / --go-port / --native-port

Zero external dependencies (Python 3.9+ standard library only). No external
internet connections, no user data, isolated scratch directories cleaned on exit.
"""

import argparse
import atexit
from concurrent.futures import ThreadPoolExecutor
from dataclasses import dataclass
import datetime
import email.utils
import hashlib
import http.client
import ipaddress
import json
import math
import os
import platform
import re
import secrets
import shutil
import signal
import socket
import statistics
import struct
import subprocess
import sys
import tempfile
import threading
import time
from typing import Any, Callable, Dict, List, Optional, Sequence, Tuple
import urllib.parse
import xml.etree.ElementTree as ET


SCHEMA_VERSION = 1
SHARE_NAME = "Share"
BENCH_SCRIPT_SHARE = "BenchClient"
BENCH_SCRIPT_NAME = "bench.py"
LIBRARY_ID = "0123456789abcdef0123456789abcdef"
LIBRARY_ROLE = "previews"
PRIVATE_IPV4_NETS = (
    ipaddress.IPv4Network("10.0.0.0/8"),
    ipaddress.IPv4Network("172.16.0.0/12"),
    ipaddress.IPv4Network("192.168.0.0/16"),
    ipaddress.IPv4Network("169.254.0.0/16"),
    ipaddress.IPv4Network("100.64.0.0/10"),
    ipaddress.IPv4Network("127.0.0.1/32"),
)
MARKER_OBJ = {
    "format": "okphotos-root",
    "version": 1,
    "library_id": LIBRARY_ID,
    "role": LIBRARY_ROLE,
}
MARKER_BYTES = json.dumps(MARKER_OBJ, separators=(",", ":")).encode("utf-8")
PROPFIND_ALLPROP_BODY = b'<D:propfind xmlns:D="DAV:"><D:allprop/></D:propfind>'
DAV_NS = "DAV:"

ADMIN_URL_RE = re.compile(
    r"^okdisk[a-z-]*: admin site (http://127\.0\.0\.1:([1-9][0-9]*))/$"
)

ALL_OPERATIONS = [
    # WebDAV (/Share/...)
    "dav_propfind_listing",
    "dav_get_small_4k",
    "dav_get_range_4k",
    "dav_get_large_32m",
    "dav_put_create_64k",
    "dav_put_overwrite_64k",
    "dav_put_overwrite_large",
    # okdisk:// direct API (/_okdisk/v1/)
    "direct_stat",
    "direct_walk_listing",
    "direct_file_small_4k",
    "direct_file_large_32m",
    "direct_put_64k",
    "direct_replace_overwrite_64k",
    "direct_replace_overwrite_large",
]

WRITE_OPS = (
    "dav_put_create_64k",
    "dav_put_overwrite_64k",
    "dav_put_overwrite_large",
    "direct_put_64k",
    "direct_replace_overwrite_64k",
    "direct_replace_overwrite_large",
)


class BenchmarkError(RuntimeError):
    """Fatal setup, runtime, or verification failure."""


class VerificationError(BenchmarkError):
    """Raised immediately on any status, header, data, range, or metadata mismatch."""


def repo_root() -> str:
    here = os.path.realpath(__file__)
    # <repo>/native/bench/bench.py -> <repo>
    return os.path.dirname(os.path.dirname(os.path.dirname(here)))


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def sha256_file(path: str) -> Tuple[str, int]:
    h = hashlib.sha256()
    total = 0
    with open(path, "rb") as f:
        while True:
            chunk = f.read(1 << 20)
            if not chunk:
                break
            h.update(chunk)
            total += len(chunk)
    return h.hexdigest(), total


def make_deterministic_bytes(size: int, seed: int) -> bytes:
    """Fast deterministic payload where every 4 KiB page carries its exact offset tag."""
    if size <= 0:
        return b""
    page = 4096
    # Deterministic non-trivial 4 KiB base block
    base = bytes(((i * 73 + (i >> 5) * 19 + seed * 31) & 0xFF) for i in range(page))
    reps = (size + page - 1) // page
    buf = bytearray((base * reps)[:size])
    # Stamp (seed, page_index) at the start of every 4 KiB page so offset/block bugs cannot hide
    for off in range(0, size, page):
        rem = size - off
        if rem >= 16:
            struct.pack_into(">QQ", buf, off, seed & 0xFFFFFFFFFFFFFFFF, off // page)
        elif rem >= 8:
            struct.pack_into(">Q", buf, off, ((seed & 0xFFFFFFFF) << 32) | (off // page))
    return bytes(buf)


def generate_run_nonce() -> str:
    """Generate a fresh 128-bit hex nonce shared across both daemons for one client/local run."""
    return secrets.token_hex(16)


def decode_run_nonce(run_nonce: str) -> bytes:
    text = (run_nonce or "").strip().lower()
    if len(text) != 32:
        raise BenchmarkError(f"run_nonce must be 32 hex chars (16 bytes), got {run_nonce!r}")
    try:
        raw = bytes.fromhex(text)
    except ValueError as exc:
        raise BenchmarkError(f"run_nonce is not valid hex: {run_nonce!r}") from exc
    if len(raw) != 16:
        raise BenchmarkError(f"run_nonce must decode to 16 bytes, got {len(raw)}")
    return raw


def make_mutable_payload(size: int, seed: int) -> bytearray:
    return bytearray(make_deterministic_bytes(size, seed))


def stamp_unique_payload(
    buf: bytearray, run_nonce_bytes: bytes, worker_id: int, seq: int
) -> None:
    """Stamp a unique 32-byte (run_nonce, worker_id, seq) header in-place for a fresh SHA-256."""
    if len(run_nonce_bytes) != 16:
        raise BenchmarkError(f"run_nonce_bytes must be 16 bytes, got {len(run_nonce_bytes)}")
    if len(buf) >= 32:
        buf[0:16] = run_nonce_bytes
        struct.pack_into(
            ">QQ", buf, 16, worker_id & 0xFFFFFFFFFFFFFFFF, seq & 0xFFFFFFFFFFFFFFFF
        )
    elif len(buf) >= 16:
        buf[0:8] = run_nonce_bytes[:8]
        struct.pack_into(
            ">Q", buf, 8, ((worker_id & 0xFFFF) << 48) | (seq & 0xFFFFFFFFFFFF)
        )


def make_run_bytes(size: int, seed: int, run_nonce_bytes: bytes, seq: int) -> bytes:
    """Create a deterministic payload stamped with the per-run nonce so repeated runs never replay hashes."""
    buf = make_mutable_payload(size, seed)
    stamp_unique_payload(buf, run_nonce_bytes, 0xFFFF_0000 | (seed & 0xFFFF), seq)
    return bytes(buf)


def validate_private_ipv4(raw: str, flag_name: str) -> str:
    """Validate an explicit private/loopback IPv4 literal (rejects wildcard/public/CIDR)."""
    text = (raw or "").strip()
    if not text:
        raise BenchmarkError(f"{flag_name} is required and must be an explicit private IPv4 address")
    if "/" in text:
        raise BenchmarkError(f"{flag_name} must be a bare IPv4 address without CIDR prefix: {raw!r}")
    try:
        addr = ipaddress.ip_address(text)
    except ValueError as exc:
        raise BenchmarkError(f"{flag_name} must be a valid IPv4 literal (not hostname): {raw!r}") from exc
    if not isinstance(addr, ipaddress.IPv4Address):
        raise BenchmarkError(f"{flag_name} must be an IPv4 address literal (IPv6 not supported): {raw!r}")
    if addr.is_unspecified:
        raise BenchmarkError(
            f"{flag_name} cannot be wildcard {addr} (0.0.0.0 is forbidden); specify an explicit private IPv4"
        )
    if addr.is_multicast or not any(addr in net for net in PRIVATE_IPV4_NETS):
        raise BenchmarkError(
            f"{flag_name} must be a private LAN IPv4 (10/8, 172.16/12, 192.168/16, 169.254/16, 100.64/10) "
            f"or 127.0.0.1 for loopback testing; got {addr}"
        )
    return str(addr)


def validate_client_cidr32(raw: str, flag_name: str) -> Tuple[str, str]:
    """Validate an explicit single-host client IPv4 or /32 CIDR; returns (ip, 'ip/32')."""
    text = (raw or "").strip()
    if not text:
        raise BenchmarkError(f"{flag_name} is required and must specify a single client IPv4 (or /32)")
    if text == "*":
        raise BenchmarkError(f"{flag_name} cannot be wildcard '*'; specify an explicit client IPv4/32")
    if "/" in text:
        ip_part, prefix_part = text.split("/", 1)
        if prefix_part != "32":
            raise BenchmarkError(
                f"{flag_name} must be a strict /32 host allowance (got /{prefix_part} in {raw!r})"
            )
    else:
        ip_part = text
    ip_str = validate_private_ipv4(ip_part, flag_name)
    return ip_str, f"{ip_str}/32"


def free_port_on_ip(host: str = "127.0.0.1") -> int:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    try:
        s.bind((host, 0))
        return int(s.getsockname()[1])
    finally:
        s.close()


def free_loopback_port() -> int:
    return free_port_on_ip("127.0.0.1")


def assert_port_closed(port: int, host: str = "127.0.0.1", wait_s: float = 0.0) -> None:
    deadline = time.monotonic() + max(0.0, wait_s)
    while True:
        s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
        s.settimeout(0.5)
        try:
            rc = s.connect_ex((host, port))
        finally:
            s.close()
        if rc != 0:
            return
        if time.monotonic() >= deadline:
            raise BenchmarkError(
                f"port {host}:{port} is still accepting connections after shutdown/rebind"
            )
        time.sleep(0.05)


def resolve_executable(path: str, desc: str) -> str:
    if not path:
        raise BenchmarkError(f"{desc} path is empty")
    real = os.path.realpath(path)
    if not os.path.isfile(real):
        raise BenchmarkError(f"{desc} not found: {path} (resolved: {real})")
    if not os.access(real, os.X_OK):
        raise BenchmarkError(f"{desc} is not executable: {real}")
    return real


def sanitized_env(home_dir: str, tmp_dir: str, extra_no_proxy: Optional[str] = None) -> Dict[str, str]:
    no_proxy = "127.0.0.1,localhost"
    if extra_no_proxy and extra_no_proxy not in ("127.0.0.1", "localhost"):
        no_proxy = f"{no_proxy},{extra_no_proxy}"
    return {
        "PATH": os.environ.get("PATH", "/usr/bin:/bin:/usr/sbin:/sbin"),
        "HOME": home_dir,
        "TMPDIR": tmp_dir,
        "LC_ALL": "C",
        "LANG": "C",
        "NO_PROXY": no_proxy,
        "no_proxy": no_proxy,
        "HTTP_PROXY": "",
        "HTTPS_PROXY": "",
        "ALL_PROXY": "",
        "http_proxy": "",
        "https_proxy": "",
        "all_proxy": "",
    }


class NoDelayHTTPConnection(http.client.HTTPConnection):
    """HTTP/1.1 connection with TCP_NODELAY enabled to avoid loopback Nagle stalls."""

    def connect(self) -> None:
        super().connect()
        if self.sock is not None:
            self.sock.setsockopt(socket.IPPROTO_TCP, socket.TCP_NODELAY, 1)


@dataclass
class ConnStats:
    requests: int = 0
    connections_opened: int = 0
    reused_requests: int = 0
    reconnects: int = 0
    server_closed: int = 0

    def merge(self, other: "ConnStats") -> None:
        self.requests += other.requests
        self.connections_opened += other.connections_opened
        self.reused_requests += other.reused_requests
        self.reconnects += other.reconnects
        self.server_closed += other.server_closed

    def to_dict(self) -> Dict[str, Any]:
        reuse_rate = (self.reused_requests / self.requests) if self.requests > 0 else 0.0
        return {
            "requests": self.requests,
            "connections_opened": self.connections_opened,
            "reused_requests": self.reused_requests,
            "reconnects": self.reconnects,
            "server_closed": self.server_closed,
            "reuse_rate": round(reuse_rate, 4),
        }


class KeepAliveClient:
    """Realistic HTTP/1.1 client with default connection reuse."""

    def __init__(
        self,
        port: int,
        timeout: float = 120.0,
        keepalive: bool = True,
        host: str = "127.0.0.1",
    ) -> None:
        self.host = host
        self.port = port
        self.timeout = timeout
        self.keepalive = keepalive
        self._conn: Optional[NoDelayHTTPConnection] = None
        self._buf = bytearray(256 * 1024)
        self.stats = ConnStats()

    def close(self) -> None:
        if self._conn is not None:
            try:
                self._conn.close()
            except Exception:
                pass
            self._conn = None

    def reset_stats(self) -> None:
        self.stats = ConnStats()

    def _ensure_conn(self) -> Tuple[NoDelayHTTPConnection, bool]:
        if not self.keepalive:
            self.close()
        if self._conn is None or self._conn.sock is None:
            self._conn = NoDelayHTTPConnection(self.host, self.port, timeout=self.timeout)
            self._conn.connect()
            self.stats.connections_opened += 1
            return self._conn, False
        self.stats.reused_requests += 1
        return self._conn, True

    def request_full(
        self,
        method: str,
        path: str,
        body: Optional[bytes] = None,
        headers: Optional[Dict[str, str]] = None,
        stream_discard: bool = False,
        stream_hash: bool = False,
    ) -> Tuple[int, Dict[str, str], bytes, int, Optional[str]]:
        """Execute one HTTP/1.1 request.

        Returns (status, lowercase_headers, body_bytes_if_not_discarded, byte_count, sha256_or_none).
        """
        req_headers: Dict[str, str] = {"Host": f"{self.host}:{self.port}"}
        if not self.keepalive:
            req_headers["Connection"] = "close"
        if headers:
            req_headers.update(headers)
        if body is not None:
            req_headers.setdefault("Content-Length", str(len(body)))

        idempotent = method in ("GET", "HEAD", "PROPFIND", "OPTIONS")
        self.stats.requests += 1

        for attempt in range(2):
            conn, reused = self._ensure_conn()
            try:
                conn.request(method, path, body=body, headers=req_headers)
                resp = conn.getresponse()
            except (
                http.client.RemoteDisconnected,
                http.client.BadStatusLine,
                ConnectionResetError,
                BrokenPipeError,
            ) as exc:
                self.close()
                # Only transparently retry on an idle keep-alive socket close for safe requests
                if reused and attempt == 0 and idempotent:
                    self.stats.reused_requests -= 1
                    self.stats.reconnects += 1
                    continue
                raise BenchmarkError(
                    f"HTTP {method} {path} on {self.host}:{self.port} failed: {exc}"
                ) from exc

            res_hdrs = {k.lower(): v for k, v in resp.getheaders()}
            status = resp.status
            digest: Optional[str] = None

            if method == "HEAD" or status in (204, 304):
                raw = resp.read()
                nbytes = len(raw)
                out_bytes = raw if not stream_discard else b""
            elif stream_discard or stream_hash:
                hasher = hashlib.sha256() if stream_hash else None
                nbytes = 0
                mv = memoryview(self._buf)
                while True:
                    n = resp.readinto(self._buf)
                    if not n:
                        break
                    if hasher is not None:
                        hasher.update(mv[:n])
                    nbytes += n
                out_bytes = b""
                if hasher is not None:
                    digest = hasher.hexdigest()
            else:
                out_bytes = resp.read()
                nbytes = len(out_bytes)

            # Verify response did not truncate relative to Content-Length
            if method != "HEAD" and status not in (204, 304) and "content-length" in res_hdrs:
                expected_cl = int(res_hdrs["content-length"])
                if nbytes != expected_cl:
                    self.close()
                    raise VerificationError(
                        f"truncated response for {method} {path}: got {nbytes} bytes, "
                        f"Content-Length={expected_cl}"
                    )

            if resp.will_close or res_hdrs.get("connection", "").lower() == "close" or not self.keepalive:
                if resp.will_close or res_hdrs.get("connection", "").lower() == "close":
                    self.stats.server_closed += 1
                self.close()

            return status, res_hdrs, out_bytes, nbytes, digest

        raise BenchmarkError(f"HTTP {method} {path} exhausted retry attempts")


@dataclass
class FixtureSpec:
    share_name: str
    library_id: str
    library_role: str
    marker_bytes: bytes
    marker_sha: str
    meta_top_files: Dict[str, Tuple[int, str, int]]     # rel_path -> (size, sha, mtime)
    meta_all_files: Dict[str, Tuple[int, str, int]]     # all files under meta/
    meta_subfolders: List[str]
    small_rel: str
    small_bytes: bytes
    small_sha: str
    small_mtime: int
    large_rel: str
    large_size: int
    large_sha: str
    large_mtime: int
    large_file_path: str
    range_cases: List[Tuple[int, int, bytes]]           # (start, length, expected_slice)
    put_small_size: int
    put_large_size: int
    dav_ov_paths: List[str]
    dav_ov_large_paths: List[str]
    direct_replace_paths: List[str]
    direct_replace_large_paths: List[str]
    max_concurrency: int

    def direct_query(self, path: Optional[str] = None, identified: bool = True) -> str:
        params: List[Tuple[str, str]] = [("root", self.share_name)]
        if path is not None:
            params.append(("path", path))
        if identified:
            params.append(("library", self.library_id))
            params.append(("role", self.library_role))
        return urllib.parse.urlencode(params)


def preview_hex_path(prefix_dir: str, shard: str, idx: int) -> str:
    # Valid 64-hex preview path: previews/<2hex>/<64hex>.jpg where 64hex starts with <2hex>
    tail = hashlib.sha256(f"okdisk-bench-{prefix_dir}-{shard}-{idx}".encode()).hexdigest()[2:]
    return f"{prefix_dir}/{shard}/{shard}{tail}.jpg"


def generate_fixtures(
    fixture_dir: Optional[str],
    small_kib: int,
    large_mib: int,
    put_small_kib: int,
    put_large_mib: int,
    meta_files: int,
    max_concurrency: int,
) -> Tuple[FixtureSpec, Dict[str, Tuple[str, int]]]:
    """Generate deterministic fixture specs (and files on disk when fixture_dir is set)."""
    write_files = fixture_dir is not None
    if write_files:
        assert fixture_dir is not None
        os.makedirs(fixture_dir, mode=0o700, exist_ok=True)

    # rel_path -> (local_file_path, mtime_sec)
    seed_files: Dict[str, Tuple[str, int]] = {}
    meta_top_files: Dict[str, Tuple[int, str, int]] = {}
    meta_all_files: Dict[str, Tuple[int, str, int]] = {}
    meta_subfolders = [f"sub_{i}" for i in range(4)]

    # 1. Meta listing files (1 KiB each, deterministic mtime)
    meta_mtime = 1700000000
    for i in range(meta_files):
        name = f"item_{i:03d}.bin"
        rel = f"meta/{name}"
        data = make_deterministic_bytes(1024, 1000 + i)
        digest = sha256_bytes(data)
        if write_files:
            assert fixture_dir is not None
            local = os.path.join(fixture_dir, f"meta_{i:03d}.bin")
            with open(local, "wb") as f:
                f.write(data)
            seed_files[rel] = (local, meta_mtime)
        meta_top_files[rel] = (len(data), digest, meta_mtime)
        meta_all_files[rel] = (len(data), digest, meta_mtime)

    for s_idx, sub in enumerate(meta_subfolders):
        for j in range(4):
            rel = f"meta/{sub}/nested_{j:02d}.bin"
            data = make_deterministic_bytes(1024, 2000 + s_idx * 16 + j)
            digest = sha256_bytes(data)
            if write_files:
                assert fixture_dir is not None
                local = os.path.join(fixture_dir, f"meta_{sub}_{j:02d}.bin")
                with open(local, "wb") as f:
                    f.write(data)
                seed_files[rel] = (local, meta_mtime + s_idx + 1)
            meta_all_files[rel] = (len(data), digest, meta_mtime + s_idx + 1)

    # 2. Small file (default 4 KiB)
    small_rel = "small/small_4k.bin"
    small_mtime = 1700000100
    small_bytes = make_deterministic_bytes(small_kib * 1024, 3001)
    small_sha = sha256_bytes(small_bytes)
    if write_files:
        assert fixture_dir is not None
        small_local = os.path.join(fixture_dir, "small_4k.bin")
        with open(small_local, "wb") as f:
            f.write(small_bytes)
        seed_files[small_rel] = (small_local, small_mtime)

    # 3. Large streaming file (default 32 MiB)
    large_rel = "large/stream_32m.bin"
    large_mtime = 1700000200
    large_size = large_mib * 1024 * 1024
    large_bytes = make_deterministic_bytes(large_size, 4001)
    large_sha = sha256_bytes(large_bytes)
    large_local = ""
    if write_files:
        assert fixture_dir is not None
        large_local = os.path.join(fixture_dir, "stream_32m.bin")
        with open(large_local, "wb") as f:
            f.write(large_bytes)
        seed_files[large_rel] = (large_local, large_mtime)

    # Precompute 4 KiB range slices (including 64 KiB Merkle block boundary straddle!)
    range_len = 4096
    raw_offsets = [
        0,
        65536 - 113,                       # crosses 64 KiB Merkle leaf boundary
        (large_size // 4) + 17,            # unaligned quarter mark
        (large_size // 2) - 1024,          # middle
        (3 * large_size // 4) + 65536 - 7, # crosses another 64 KiB boundary
        large_size - range_len,            # exact tail 4 KiB
    ]
    range_cases: List[Tuple[int, int, bytes]] = []
    for off in raw_offsets:
        clamped = max(0, min(off, large_size - range_len))
        range_cases.append((clamped, range_len, large_bytes[clamped : clamped + range_len]))

    # Free large_bytes memory once slices & disk file are prepared
    del large_bytes

    # 4. Overwrite targets (disjoint per worker so c=4 never collides)
    put_small_size = put_small_kib * 1024
    put_large_size = put_large_mib * 1024 * 1024
    init_small_local = ""
    init_large_local = ""
    if write_files:
        assert fixture_dir is not None
        init_small_local = os.path.join(fixture_dir, "init_put_small.bin")
        with open(init_small_local, "wb") as f:
            f.write(make_deterministic_bytes(put_small_size, 5001))
        init_large_local = os.path.join(fixture_dir, "init_put_large.bin")
        with open(init_large_local, "wb") as f:
            f.write(make_deterministic_bytes(put_large_size, 6001))

    dav_ov_paths: List[str] = []
    dav_ov_large_paths: List[str] = []
    direct_replace_paths: List[str] = []
    direct_replace_large_paths: List[str] = []
    for w in range(max_concurrency):
        p1 = f"dav_put/ov_w{w}.bin"
        p2 = f"dav_put/ov_large_w{w}.bin"
        p3 = preview_hex_path("previews", "aa", w)
        p4 = preview_hex_path("previews", "bb", w)
        dav_ov_paths.append(p1)
        dav_ov_large_paths.append(p2)
        direct_replace_paths.append(p3)
        direct_replace_large_paths.append(p4)
        if write_files:
            seed_files[p1] = (init_small_local, 1700000300)
            seed_files[p2] = (init_large_local, 1700000300)
            seed_files[p3] = (init_small_local, 1700000300)
            seed_files[p4] = (init_large_local, 1700000300)

    spec = FixtureSpec(
        share_name=SHARE_NAME,
        library_id=LIBRARY_ID,
        library_role=LIBRARY_ROLE,
        marker_bytes=MARKER_BYTES,
        marker_sha=sha256_bytes(MARKER_BYTES),
        meta_top_files=meta_top_files,
        meta_all_files=meta_all_files,
        meta_subfolders=meta_subfolders,
        small_rel=small_rel,
        small_bytes=small_bytes,
        small_sha=small_sha,
        small_mtime=small_mtime,
        large_rel=large_rel,
        large_size=large_size,
        large_sha=large_sha,
        large_mtime=large_mtime,
        large_file_path=large_local,
        range_cases=range_cases,
        put_small_size=put_small_size,
        put_large_size=put_large_size,
        dav_ov_paths=dav_ov_paths,
        dav_ov_large_paths=dav_ov_large_paths,
        direct_replace_paths=direct_replace_paths,
        direct_replace_large_paths=direct_replace_large_paths,
        max_concurrency=max_concurrency,
    )
    return spec, seed_files


@dataclass
class TargetEndpoint:
    """Resolved share endpoint for verification and benchmarking (local or remote)."""

    label: str
    host: str
    port: int
    daemon: Optional["DaemonInstance"] = None


class DaemonInstance:
    """Isolated scratch R=2 share + real OkDisk daemon lifecycle."""

    def __init__(
        self,
        label: str,
        binary: str,
        cli_bin: str,
        root_dir: str,
        timeout: float,
        extra_no_proxy: Optional[str] = None,
    ) -> None:
        self.label = label
        self.binary = binary
        self.cli_bin = cli_bin
        self.root_dir = root_dir
        self.timeout = timeout

        self.stores_dir = os.path.join(root_dir, "stores")
        self.store1 = os.path.join(self.stores_dir, "s1")
        self.store2 = os.path.join(self.stores_dir, "s2")
        self.state_dir = os.path.join(root_dir, "state")
        self.service_dir = os.path.join(root_dir, "service")
        self.tmp_dir = os.path.join(root_dir, "tmp")
        self.home_dir = os.path.join(root_dir, "home")
        self.stdout_path = os.path.join(root_dir, "daemon.out")
        self.stderr_path = os.path.join(root_dir, "daemon.err")

        self.env = sanitized_env(self.home_dir, self.tmp_dir, extra_no_proxy=extra_no_proxy)
        self.proc: Optional[subprocess.Popen] = None
        self.stdout_fp: Optional[Any] = None
        self.stderr_fp: Optional[Any] = None
        self.admin_port: int = 0
        self.share_host: str = "127.0.0.1"
        self.share_port: int = 0
        self.dir_id: str = ""
        self.bench_script_dir_id: str = ""
        self.bench_script_sha: str = ""
        self.catalog_id: str = ""

    def endpoint(self) -> TargetEndpoint:
        return TargetEndpoint(
            label=self.label,
            host=self.share_host,
            port=self.share_port,
            daemon=self,
        )

    def run_cli(self, *args: str) -> Dict[str, Any]:
        cmd = [self.cli_bin, "--state", self.state_dir, *args]
        res = subprocess.run(
            cmd,
            env=self.env,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=120,
        )
        if res.returncode != 0:
            raise BenchmarkError(
                f"[{self.label}] okdiskctl {' '.join(args)} failed (rc={res.returncode}): "
                f"stdout={res.stdout.strip()} stderr={res.stderr.strip()}"
            )
        try:
            data = json.loads(res.stdout)
        except json.JSONDecodeError as exc:
            raise BenchmarkError(
                f"[{self.label}] okdiskctl {' '.join(args)} returned invalid JSON: {res.stdout[:400]}"
            ) from exc
        if not data.get("ok", False):
            raise BenchmarkError(
                f"[{self.label}] okdiskctl {' '.join(args)} returned ok=false: {data}"
            )
        return data

    def seed_r2_share(
        self,
        spec: FixtureSpec,
        seed_files: Dict[str, Tuple[str, int]],
        bench_script_path: Optional[str] = None,
    ) -> None:
        for d in (self.root_dir, self.stores_dir, self.store1, self.store2, self.tmp_dir, self.home_dir):
            os.makedirs(d, mode=0o700, exist_ok=True)

        self.run_cli("register", self.store1)
        self.run_cli("register", self.store2)
        mk = self.run_cli("mkdir", spec.share_name, "2")
        self.dir_id = str(mk.get("id") or mk.get("dir", {}).get("id") or "")
        if not self.dir_id:
            raise BenchmarkError(f"[{self.label}] mkdir {spec.share_name} 2 did not return id: {mk}")

        st = self.run_cli("status")
        self.catalog_id = str(st.get("catalog_id") or "")
        if not self.catalog_id:
            raise BenchmarkError(f"[{self.label}] status did not return catalog_id: {st}")

        folders = [
            "meta",
            *[f"meta/{sub}" for sub in spec.meta_subfolders],
            "small",
            "large",
            "dav_put",
            "direct_put",
            "previews",
            "previews/aa",
            "previews/bb",
        ]
        for folder in folders:
            self.run_cli("folder-create", self.dir_id, folder)

        for rel_path, (local_file, mtime_sec) in sorted(seed_files.items()):
            attrs = f"420:-1:{mtime_sec * 1_000_000_000}"
            self.run_cli("create-with-attrs", self.dir_id, rel_path, local_file, attrs)

        if bench_script_path:
            real_script = os.path.realpath(bench_script_path)
            mk_s = self.run_cli("mkdir", BENCH_SCRIPT_SHARE, "2")
            self.bench_script_dir_id = str(mk_s.get("id") or mk_s.get("dir", {}).get("id") or "")
            if not self.bench_script_dir_id:
                raise BenchmarkError(
                    f"[{self.label}] mkdir {BENCH_SCRIPT_SHARE} 2 did not return id: {mk_s}"
                )
            self.bench_script_sha, _ = sha256_file(real_script)
            attrs = f"420:-1:{1700000400 * 1_000_000_000}"
            self.run_cli(
                "create-with-attrs",
                self.bench_script_dir_id,
                BENCH_SCRIPT_NAME,
                real_script,
                attrs,
            )

    def start_and_enable_share(self, spec: FixtureSpec) -> None:
        self.stdout_fp = open(self.stdout_path, "wb")
        self.stderr_fp = open(self.stderr_path, "wb")
        cmd = [
            self.binary,
            "--state",
            self.state_dir,
            "--service-dir",
            self.service_dir,
            "--cli",
            self.cli_bin,
            "--admin-port",
            "0",
        ]
        self.proc = subprocess.Popen(
            cmd,
            stdout=self.stdout_fp,
            stderr=self.stderr_fp,
            env=self.env,
            stdin=subprocess.DEVNULL,
            start_new_session=True,
        )

        deadline = time.monotonic() + 25.0
        admin_port = 0
        while time.monotonic() < deadline:
            if self.proc.poll() is not None:
                raise BenchmarkError(
                    f"[{self.label}] daemon exited early (rc={self.proc.returncode}):\n"
                    f"{self.tail_stderr()}"
                )
            try:
                with open(self.stdout_path, "r", encoding="utf-8", errors="replace") as f:
                    for line in f:
                        m = ADMIN_URL_RE.match(line.strip())
                        if m:
                            admin_port = int(m.group(2))
                            break
            except OSError:
                pass
            if admin_port:
                break
            time.sleep(0.05)

        if not admin_port:
            raise BenchmarkError(
                f"[{self.label}] daemon did not print admin site URL within 25s:\n"
                f"stdout={self.tail_file(self.stdout_path)}\nstderr={self.tail_stderr()}"
            )
        self.admin_port = admin_port

        # Enable the real writable share listener via PUT /api/share (with retry on rare port race)
        admin_client = KeepAliveClient(self.admin_port, timeout=self.timeout, keepalive=False)
        try:
            last_err = ""
            for _ in range(5):
                candidate = free_loopback_port()
                payload = json.dumps(
                    {
                        "enabled": True,
                        "host": "127.0.0.1",
                        "port": candidate,
                        "writable": True,
                    }
                ).encode("utf-8")
                status, _, body, _, _ = admin_client.request_full(
                    "PUT",
                    "/api/share",
                    body=payload,
                    headers={
                        "X-OKDisk-Admin": "1",
                        "Content-Type": "application/json",
                    },
                )
                if status == 200:
                    resp_obj = json.loads(body.decode("utf-8"))
                    st_obj = resp_obj.get("status", {})
                    if (
                        st_obj.get("running") is True
                        and st_obj.get("writable") is True
                        and int(st_obj.get("port", 0)) == candidate
                    ):
                        self.share_host = "127.0.0.1"
                        self.share_port = candidate
                        break
                    raise BenchmarkError(
                        f"[{self.label}] PUT /api/share unexpected body: {resp_obj}"
                    )
                last_err = f"status={status} body={body.decode('utf-8', errors='replace')[:300]}"
            else:
                raise BenchmarkError(f"[{self.label}] failed to enable /api/share: {last_err}")
        finally:
            admin_client.close()

        # Initialize okdisk:// marker (.okphotos/root.json) via POST /_okdisk/v1/init?root=Share
        share_client = KeepAliveClient(
            self.share_port, host="127.0.0.1", timeout=self.timeout, keepalive=False
        )
        try:
            init_path = f"/_okdisk/v1/init?root={urllib.parse.quote(spec.share_name)}"
            status, hdrs, body, _, _ = share_client.request_full(
                "POST",
                init_path,
                body=spec.marker_bytes,
                headers={"X-OKDisk-API": "1"},
            )
            if status != 204 or hdrs.get("x-okdisk-api") != "1":
                raise BenchmarkError(
                    f"[{self.label}] POST {init_path} failed: status={status} "
                    f"hdrs={hdrs} body={body[:300]!r}"
                )
        finally:
            share_client.close()

    def warm_and_check_range_sidecars_loopback(self, spec: FixtureSpec) -> None:
        """Issue one loopback 4 KiB Range GET before LAN rebind and verify range-v1 sidecars exist."""
        start, length, exp_slice = spec.range_cases[0]
        end = start + length - 1
        share_client = KeepAliveClient(
            self.share_port, host="127.0.0.1", timeout=self.timeout, keepalive=False
        )
        try:
            url = f"/{spec.share_name}/{spec.large_rel}"
            st, _, body, _, _ = share_client.request_full(
                "GET", url, headers={"Range": f"bytes={start}-{end}"}
            )
            if st != 206 or body != exp_slice:
                raise VerificationError(
                    f"[{self.label}] loopback sidecar preflight failed on {url}: st={st} len={len(body)}"
                )
        finally:
            share_client.close()
        rpath, tpath = self.range_sidecar_paths(spec.large_sha)
        if not (os.path.isfile(rpath) and os.path.isfile(tpath)):
            raise VerificationError(
                f"[{self.label}] range-v1 sidecars missing after loopback preflight: "
                f"root={rpath} tree={tpath}"
            )

    def rebind_share_with_acl(self, host: str, port: int, allow_cidr: str) -> None:
        """Rebind the already-seeded share from loopback to explicit private IP + strict /32 ACL."""
        acl: List[Dict[str, str]] = [
            {
                "client": allow_cidr,
                "dir": self.dir_id,
                "access": "rw",
                "note": "bench-share",
            }
        ]
        if self.bench_script_dir_id:
            acl.append(
                {
                    "client": allow_cidr,
                    "dir": self.bench_script_dir_id,
                    "access": "ro",
                    "note": "bench-script",
                }
            )
        old_host, old_port = self.share_host, self.share_port
        admin_client = KeepAliveClient(
            self.admin_port, host="127.0.0.1", timeout=self.timeout, keepalive=False
        )
        try:
            payload = json.dumps(
                {
                    "enabled": True,
                    "host": host,
                    "port": port,
                    "writable": True,
                    "acl": acl,
                }
            ).encode("utf-8")
            status, _, body, _, _ = admin_client.request_full(
                "PUT",
                "/api/share",
                body=payload,
                headers={
                    "X-OKDisk-Admin": "1",
                    "Content-Type": "application/json",
                },
            )
            if status != 200:
                raise BenchmarkError(
                    f"[{self.label}] PUT /api/share rebind to {host}:{port} (acl={allow_cidr}) "
                    f"failed: status={status} body={body.decode('utf-8', errors='replace')[:400]}"
                )
            resp_obj = json.loads(body.decode("utf-8"))
            st_obj = resp_obj.get("status", {})
            if (
                st_obj.get("running") is not True
                or st_obj.get("host") != host
                or int(st_obj.get("port", 0)) != port
                or int(st_obj.get("acl_rules", 0)) != len(acl)
            ):
                raise BenchmarkError(
                    f"[{self.label}] PUT /api/share rebind unexpected status: {resp_obj}"
                )
        finally:
            admin_client.close()

        self.share_host = host
        self.share_port = port

        # Ensure the temporary loopback seeding port is closed once the old listener drains
        if (old_host, old_port) != (host, port) and old_port:
            assert_port_closed(old_port, host=old_host, wait_s=5.0)

        # If server bind IP differs from allowed client IP (real LAN), confirm local probe gets 403
        allow_ip = allow_cidr.split("/", 1)[0]
        if host != allow_ip:
            probe = KeepAliveClient(self.share_port, host=self.share_host, timeout=5.0, keepalive=False)
            try:
                st, _, _, _, _ = probe.request_full("GET", "/")
                if st != 403:
                    raise VerificationError(
                        f"[{self.label}] ACL self-check failed: local probe from {host} to "
                        f"{host}:{port} returned status={st}, expected 403 (only {allow_cidr} allowed)"
                    )
            finally:
                probe.close()

    def range_sidecar_paths(self, digest: str) -> Tuple[str, str]:
        d = os.path.join(self.state_dir, "range-v1", self.catalog_id, digest[:2])
        return os.path.join(d, f"{digest}.root"), os.path.join(d, f"{digest}.tree")

    def tail_file(self, path: str, lines: int = 30) -> str:
        try:
            with open(path, "r", encoding="utf-8", errors="replace") as f:
                content = f.read().splitlines()
            return "\n".join(content[-lines:])
        except OSError:
            return ""

    def tail_stderr(self, lines: int = 30) -> str:
        return self.tail_file(self.stderr_path, lines=lines)

    def stop(self, check_exit: bool = True) -> None:
        if self.proc is not None:
            rc: Optional[int] = self.proc.poll()
            if rc is None:
                try:
                    self.proc.send_signal(signal.SIGTERM)
                except OSError:
                    pass
                try:
                    rc = self.proc.wait(timeout=15.0)
                except subprocess.TimeoutExpired:
                    try:
                        self.proc.kill()
                    except OSError:
                        pass
                    rc = self.proc.wait(timeout=5.0)
            self.proc = None
            if self.stdout_fp is not None:
                try:
                    self.stdout_fp.close()
                except OSError:
                    pass
                self.stdout_fp = None
            if self.stderr_fp is not None:
                try:
                    self.stderr_fp.close()
                except OSError:
                    pass
                self.stderr_fp = None
            if check_exit and rc != 0:
                raise BenchmarkError(
                    f"[{self.label}] daemon exited with rc={rc}:\n{self.tail_stderr()}"
                )
            if check_exit:
                if self.share_port:
                    assert_port_closed(self.share_port, host=self.share_host, wait_s=2.0)
                if self.admin_port:
                    assert_port_closed(self.admin_port, host="127.0.0.1", wait_s=2.0)


def parse_propfind_xml(xml_bytes: bytes) -> Dict[str, Dict[str, Any]]:
    """Parse a DAV 207 Multi-Status XML body into {href: {is_dir, length, etag, has_mtime}}."""
    try:
        root = ET.fromstring(xml_bytes)
    except ET.ParseError as exc:
        raise VerificationError(f"invalid PROPFIND XML: {exc}") from exc

    tag_ms = f"{{{DAV_NS}}}multistatus"
    if root.tag != tag_ms:
        raise VerificationError(f"unexpected PROPFIND root tag {root.tag!r}, want {tag_ms!r}")

    entries: Dict[str, Dict[str, Any]] = {}
    for resp_el in root.findall(f"{{{DAV_NS}}}response"):
        href_el = resp_el.find(f"{{{DAV_NS}}}href")
        if href_el is None or not href_el.text:
            raise VerificationError("PROPFIND response missing <D:href>")
        href = href_el.text
        info: Dict[str, Any] = {
            "is_dir": False,
            "length": None,
            "etag": None,
            "has_mtime": False,
            "last_modified": None,
        }
        found_200 = False
        for ps in resp_el.findall(f"{{{DAV_NS}}}propstat"):
            st_el = ps.find(f"{{{DAV_NS}}}status")
            if st_el is None or not st_el.text:
                continue
            if " 200 " not in st_el.text:
                continue
            found_200 = True
            prop = ps.find(f"{{{DAV_NS}}}prop")
            if prop is None:
                continue
            rt = prop.find(f"{{{DAV_NS}}}resourcetype")
            if rt is not None and rt.find(f"{{{DAV_NS}}}collection") is not None:
                info["is_dir"] = True
            cl = prop.find(f"{{{DAV_NS}}}getcontentlength")
            if cl is not None and cl.text is not None:
                info["length"] = int(cl.text.strip())
            et = prop.find(f"{{{DAV_NS}}}getetag")
            if et is not None and et.text is not None:
                info["etag"] = et.text.strip()
            lm = prop.find(f"{{{DAV_NS}}}getlastmodified")
            if lm is not None and lm.text is not None:
                info["has_mtime"] = True
                info["last_modified"] = lm.text.strip()
        if not found_200:
            raise VerificationError(f"PROPFIND entry {href!r} has no 200 propstat")
        if href in entries:
            raise VerificationError(f"duplicate PROPFIND href {href!r}")
        entries[href] = info
    return entries


def verify_daemon(
    target: TargetEndpoint,
    spec: FixtureSpec,
    timeout: float,
    keepalive: bool,
    run_nonce: str,
) -> Dict[str, Any]:
    """Run exhaustive correctness verification on one target; fail loudly on any mismatch."""
    label = target.label
    run_nonce_bytes = decode_run_nonce(run_nonce)
    nonce_short = run_nonce[:8]
    client = KeepAliveClient(target.port, host=target.host, timeout=timeout, keepalive=keepalive)
    checks: List[str] = []

    def fail(msg: str) -> None:
        if target.daemon is not None:
            raise VerificationError(
                f"[{label}] {msg}\n--- daemon stderr tail ---\n{target.daemon.tail_stderr()}"
            )
        raise VerificationError(f"[{label} @ {target.host}:{target.port}] {msg}")

    def expect(cond: bool, msg: str) -> None:
        if not cond:
            fail(msg)

    try:
        # 1. WebDAV root PROPFIND: verify /Share/ is served at root (not /dav/Share/)
        st, hdrs, body, _, _ = client.request_full(
            "PROPFIND",
            "/",
            body=PROPFIND_ALLPROP_BODY,
            headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
        )
        expect(st == 207, f"PROPFIND /: status={st}, want 207")
        root_entries = parse_propfind_xml(body)
        expect(f"/{spec.share_name}/" in root_entries, f"PROPFIND / missing /{spec.share_name}/: {list(root_entries)}")
        expect(f"/dav/{spec.share_name}/" not in root_entries, f"PROPFIND / unexpectedly prefixed with /dav")
        checks.append("dav_propfind_root")

        # 2. WebDAV metadata/listing PROPFIND /Share/meta/
        st, hdrs, body, _, _ = client.request_full(
            "PROPFIND",
            f"/{spec.share_name}/meta/",
            body=PROPFIND_ALLPROP_BODY,
            headers={"Depth": "1", "Content-Type": "application/xml; charset=utf-8"},
        )
        expect(st == 207, f"PROPFIND /Share/meta/: status={st}, want 207")
        expect("xml" in hdrs.get("content-type", "").lower(), f"PROPFIND content-type={hdrs.get('content-type')!r}")
        meta_entries = parse_propfind_xml(body)
        expected_hrefs = {f"/{spec.share_name}/meta/"}
        for rel in spec.meta_top_files:
            expected_hrefs.add(f"/{spec.share_name}/{rel}")
        for sub in spec.meta_subfolders:
            expected_hrefs.add(f"/{spec.share_name}/meta/{sub}/")
        expect(
            set(meta_entries.keys()) == expected_hrefs,
            f"PROPFIND /Share/meta/ href mismatch: missing={expected_hrefs - set(meta_entries)} "
            f"extra={set(meta_entries) - expected_hrefs}",
        )
        expect(meta_entries[f"/{spec.share_name}/meta/"]["is_dir"] is True, "meta/ not marked collection")
        for rel, (exp_sz, exp_sha, _) in spec.meta_top_files.items():
            href = f"/{spec.share_name}/{rel}"
            e = meta_entries[href]
            expect(e["is_dir"] is False, f"{href} marked as dir")
            expect(e["length"] == exp_sz, f"{href} length={e['length']}, want {exp_sz}")
            expect(e["etag"] == f'"{exp_sha}"', f"{href} etag={e['etag']}, want \"{exp_sha}\"")
            expect(e["has_mtime"] is True, f"{href} missing getlastmodified")
        for sub in spec.meta_subfolders:
            href = f"/{spec.share_name}/meta/{sub}/"
            expect(meta_entries[href]["is_dir"] is True, f"{href} not marked collection")
        checks.append("dav_propfind_listing")

        # 3. WebDAV small file GET & HEAD
        small_url = f"/{spec.share_name}/{spec.small_rel}"
        st, hdrs, body, _, _ = client.request_full("GET", small_url)
        expect(st == 200, f"GET {small_url}: status={st}, want 200")
        expect(body == spec.small_bytes, f"GET {small_url}: payload mismatch (len={len(body)})")
        expect(hdrs.get("etag") == f'"{spec.small_sha}"', f"GET {small_url}: etag={hdrs.get('etag')!r}")
        expect(hdrs.get("accept-ranges") == "bytes", f"GET {small_url}: accept-ranges={hdrs.get('accept-ranges')!r}")
        want_lm = email.utils.formatdate(spec.small_mtime, usegmt=True)
        expect(hdrs.get("last-modified") == want_lm, f"GET {small_url}: last-modified={hdrs.get('last-modified')!r}, want {want_lm!r}")

        st, hdrs, body, _, _ = client.request_full("HEAD", small_url)
        expect(st == 200 and body == b"", f"HEAD {small_url}: status={st}, body_len={len(body)}")
        expect(hdrs.get("content-length") == str(len(spec.small_bytes)), f"HEAD {small_url}: cl={hdrs.get('content-length')!r}")
        expect(hdrs.get("etag") == f'"{spec.small_sha}"', f"HEAD {small_url}: etag={hdrs.get('etag')!r}")
        checks.append("dav_get_head_small")

        # 4. WebDAV 4 KiB Range reads on large file across block boundaries
        large_url = f"/{spec.share_name}/{spec.large_rel}"
        for start, length, exp_slice in spec.range_cases:
            end = start + length - 1
            rhdr = f"bytes={start}-{end}"
            st, hdrs, body, _, _ = client.request_full("GET", large_url, headers={"Range": rhdr})
            expect(st == 206, f"Range GET {large_url} ({rhdr}): status={st}, want 206")
            want_cr = f"bytes {start}-{end}/{spec.large_size}"
            expect(hdrs.get("content-range") == want_cr, f"Range {rhdr}: content-range={hdrs.get('content-range')!r}, want {want_cr!r}")
            expect(hdrs.get("content-length") == str(length), f"Range {rhdr}: content-length={hdrs.get('content-length')!r}")
            expect(hdrs.get("etag") == f'"{spec.large_sha}"', f"Range {rhdr}: etag={hdrs.get('etag')!r}")
            expect(body == exp_slice, f"Range {rhdr}: exact bytes mismatch (got sha={sha256_bytes(body)}, want sha={sha256_bytes(exp_slice)})")
        checks.append("dav_get_range_4k")

        # 5. WebDAV large streaming GET (32 MiB)
        st, hdrs, _, nbytes, digest = client.request_full("GET", large_url, stream_hash=True)
        expect(st == 200, f"GET {large_url}: status={st}, want 200")
        expect(nbytes == spec.large_size, f"GET {large_url}: nbytes={nbytes}, want {spec.large_size}")
        expect(digest == spec.large_sha, f"GET {large_url}: sha256={digest}, want {spec.large_sha}")
        expect(hdrs.get("etag") == f'"{spec.large_sha}"', f"GET {large_url}: etag={hdrs.get('etag')!r}")
        checks.append("dav_get_large_32m")

        # Verify range-v1 sidecars exist locally for large file when inspecting a local daemon
        if target.daemon is not None:
            rpath, tpath = target.daemon.range_sidecar_paths(spec.large_sha)
            expect(
                os.path.isfile(rpath) and os.path.isfile(tpath),
                f"range-v1 sidecars missing for large file: root={rpath} tree={tpath}",
            )
            checks.append("range_v1_sidecars_present")

        # 6. WebDAV PUT create (201), overwrite (204), large overwrite (204), and DELETE cleanup
        verify_dav_path = f"/{spec.share_name}/dav_put/verify_create_{nonce_short}.bin"
        v1 = make_run_bytes(spec.put_small_size, 7001, run_nonce_bytes, 1)
        v1_sha = sha256_bytes(v1)
        st, _, _, _, _ = client.request_full(
            "PUT", verify_dav_path, body=v1, headers={"X-OC-Mtime": "1705000000"}
        )
        expect(st == 201, f"PUT create {verify_dav_path}: status={st}, want 201")
        st, hdrs, body, _, _ = client.request_full("GET", verify_dav_path)
        expect(st == 200 and body == v1, f"GET after PUT create: status={st}, len={len(body)}")
        expect(hdrs.get("etag") == f'"{v1_sha}"', f"ETag after PUT create: {hdrs.get('etag')!r}")
        want_lm1 = email.utils.formatdate(1705000000, usegmt=True)
        expect(hdrs.get("last-modified") == want_lm1, f"Last-Modified after PUT create: {hdrs.get('last-modified')!r}, want {want_lm1!r}")

        v2 = make_run_bytes(spec.put_small_size, 7002, run_nonce_bytes, 2)
        v2_sha = sha256_bytes(v2)
        st, _, _, _, _ = client.request_full(
            "PUT", verify_dav_path, body=v2, headers={"X-OC-Mtime": "1710000000"}
        )
        expect(st == 204, f"PUT overwrite {verify_dav_path}: status={st}, want 204")
        st, hdrs, body, _, _ = client.request_full("GET", verify_dav_path)
        expect(st == 200 and body == v2, f"GET after PUT overwrite: status={st}, len={len(body)}")
        expect(hdrs.get("etag") == f'"{v2_sha}"', f"ETag after PUT overwrite: {hdrs.get('etag')!r}")
        want_lm2 = email.utils.formatdate(1710000000, usegmt=True)
        expect(hdrs.get("last-modified") == want_lm2, f"Last-Modified after PUT overwrite: {hdrs.get('last-modified')!r}, want {want_lm2!r}")

        st, _, _, _, _ = client.request_full("DELETE", verify_dav_path)
        expect(st == 204, f"DELETE {verify_dav_path}: status={st}, want 204")
        st, _, _, _, _ = client.request_full("GET", verify_dav_path)
        expect(st == 404, f"GET deleted {verify_dav_path}: status={st}, want 404")

        # Large WebDAV overwrite
        v_large = make_run_bytes(spec.put_large_size, 7003, run_nonce_bytes, 3)
        v_large_sha = sha256_bytes(v_large)
        dav_ov_large_url = f"/{spec.share_name}/{spec.dav_ov_large_paths[0]}"
        st, _, _, _, _ = client.request_full("PUT", dav_ov_large_url, body=v_large)
        expect(st == 204, f"PUT large overwrite {dav_ov_large_url}: status={st}, want 204")
        st, hdrs, _, nbytes, digest = client.request_full("GET", dav_ov_large_url, stream_hash=True)
        expect(
            st == 200
            and nbytes == len(v_large)
            and digest == v_large_sha
            and hdrs.get("etag") == f'"{v_large_sha}"',
            f"GET large overwrite mismatch: st={st} n={nbytes} etag={hdrs.get('etag')!r} sha={digest} want={v_large_sha}",
        )
        checks.append("dav_put_create_and_overwrite")

        # 7. okdisk:// direct API header + marker enforcement
        api_hdr = {"X-OKDisk-API": "1"}

        # Without X-OKDisk-API: 1, /_okdisk/v1/stat must NOT return X-OKDisk-API: 1 (treated as DAV -> 404)
        st, hdrs, _, _, _ = client.request_full("GET", f"/_okdisk/v1/stat?root={spec.share_name}")
        expect(st == 404 and hdrs.get("x-okdisk-api") is None, f"direct without header unexpectedly answered st={st} hdrs={hdrs}")

        # Wrong library id must fail closed with 503 offline
        bad_q = urllib.parse.urlencode(
            [("root", spec.share_name), ("path", spec.small_rel), ("library", "f" * 32), ("role", spec.library_role)]
        )
        st, hdrs, body, _, _ = client.request_full("GET", f"/_okdisk/v1/stat?{bad_q}", headers=api_hdr)
        expect(st == 503 and hdrs.get("x-okdisk-api") == "1", f"wrong library expected 503, got st={st} body={body!r}")
        expect(json.loads(body.decode("utf-8")).get("error") == "offline", f"wrong library error body={body!r}")

        # Unidentified marker inspection
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/stat?{spec.direct_query(None, identified=False)}", headers=api_hdr
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct root stat: st={st}")
        root_stat = json.loads(body.decode("utf-8"))
        expect(root_stat.get("dir") is True, f"direct root stat dir={root_stat}")

        st, hdrs, body, _, _ = client.request_full(
            "GET",
            f"/_okdisk/v1/file?{spec.direct_query('.okphotos/root.json', identified=False)}",
            headers=api_hdr,
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct marker file: st={st}")
        expect(body == spec.marker_bytes, "direct marker bytes mismatch")
        expect(hdrs.get("x-content-sha256") == spec.marker_sha, f"direct marker sha hdr={hdrs.get('x-content-sha256')!r}")
        checks.append("direct_marker_and_headers")

        # 8. okdisk:// stat & hash
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/stat?{spec.direct_query(spec.small_rel)}", headers=api_hdr
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct stat small: st={st}")
        small_stat = json.loads(body.decode("utf-8"))
        expect(
            small_stat == {"size": len(spec.small_bytes), "mtime": spec.small_mtime, "dir": False},
            f"direct stat small={small_stat}",
        )

        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/hash?{spec.direct_query(spec.small_rel)}", headers=api_hdr
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct hash small: st={st}")
        small_hash_json = json.loads(body.decode("utf-8"))
        expect(
            small_hash_json == {"size": len(spec.small_bytes), "sha256": spec.small_sha},
            f"direct hash small={small_hash_json}",
        )
        checks.append("direct_stat_and_hash")

        # 9. okdisk:// walk (recursive NDJSON listing of meta/)
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/walk?{spec.direct_query('meta')}", headers=api_hdr
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct walk meta: st={st}")
        lines = [json.loads(ln) for ln in body.decode("utf-8").splitlines() if ln.strip()]
        expect(len(lines) >= 1 and lines[-1] == {"done": True}, f"direct walk missing done:true tail: {lines[-2:]}")
        walk_map: Dict[str, Tuple[int, int]] = {}
        for row in lines[:-1]:
            p = row["path"]
            expect(p not in walk_map, f"duplicate walk path {p!r}")
            walk_map[p] = (int(row["size"]), int(row["mtime"]))
        expected_walk = {rel: (sz, mt) for rel, (sz, _, mt) in spec.meta_all_files.items()}
        expect(walk_map == expected_walk, f"direct walk mismatch: got {len(walk_map)} vs want {len(expected_walk)}")
        checks.append("direct_walk_listing")

        # 10. okdisk:// file (small 4 KiB & large 32 MiB)
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/file?{spec.direct_query(spec.small_rel)}", headers=api_hdr
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct file small: st={st}")
        expect(hdrs.get("x-content-sha256") == spec.small_sha, f"direct file small sha hdr={hdrs.get('x-content-sha256')!r}")
        expect(body == spec.small_bytes, "direct file small bytes mismatch")

        st, hdrs, _, nbytes, digest = client.request_full(
            "GET",
            f"/_okdisk/v1/file?{spec.direct_query(spec.large_rel)}",
            headers=api_hdr,
            stream_hash=True,
        )
        expect(st == 200 and hdrs.get("x-okdisk-api") == "1", f"direct file large: st={st}")
        expect(hdrs.get("x-content-sha256") == spec.large_sha, f"direct file large sha hdr={hdrs.get('x-content-sha256')!r}")
        expect(nbytes == spec.large_size and digest == spec.large_sha, f"direct file large mismatch: n={nbytes} sha={digest}")
        checks.append("direct_file_small_and_large")

        # 11. okdisk:// put (create-only), conflict check (409 exists), remove cleanup
        vput_rel = f"direct_put/verify_direct_put_{nonce_short}.bin"
        v3 = make_run_bytes(spec.put_small_size, 8001, run_nonce_bytes, 4)
        v3_sha = sha256_bytes(v3)
        st, hdrs, _, _, _ = client.request_full(
            "POST", f"/_okdisk/v1/put?{spec.direct_query(vput_rel)}", body=v3, headers=api_hdr
        )
        expect(st == 204 and hdrs.get("x-okdisk-api") == "1", f"direct put: st={st}")
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/file?{spec.direct_query(vput_rel)}", headers=api_hdr
        )
        expect(st == 200 and body == v3 and hdrs.get("x-content-sha256") == v3_sha, "direct put readback mismatch")
        # Duplicate put must return 409 exists
        st, hdrs, body, _, _ = client.request_full(
            "POST", f"/_okdisk/v1/put?{spec.direct_query(vput_rel)}", body=v3, headers=api_hdr
        )
        expect(st == 409 and json.loads(body.decode("utf-8")).get("error") == "exists", f"duplicate direct put expected 409 exists, got st={st} body={body!r}")
        # Clean up via direct remove
        st, hdrs, _, _, _ = client.request_full(
            "POST", f"/_okdisk/v1/remove?{spec.direct_query(vput_rel)}", headers=api_hdr
        )
        expect(st == 204 and hdrs.get("x-okdisk-api") == "1", f"direct remove: st={st}")
        st, _, _, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/stat?{spec.direct_query(vput_rel)}", headers=api_hdr
        )
        expect(st == 404, f"direct stat after remove expected 404, got {st}")
        checks.append("direct_put_and_remove")

        # 12. okdisk:// replace (small & large overwrite)
        rep_small = spec.direct_replace_paths[0]
        v4 = make_run_bytes(spec.put_small_size, 8002, run_nonce_bytes, 5)
        v4_sha = sha256_bytes(v4)
        st, hdrs, _, _, _ = client.request_full(
            "POST", f"/_okdisk/v1/replace?{spec.direct_query(rep_small)}", body=v4, headers=api_hdr
        )
        expect(st == 204 and hdrs.get("x-okdisk-api") == "1", f"direct replace small: st={st}")
        st, hdrs, body, _, _ = client.request_full(
            "GET", f"/_okdisk/v1/file?{spec.direct_query(rep_small)}", headers=api_hdr
        )
        expect(st == 200 and body == v4 and hdrs.get("x-content-sha256") == v4_sha, "direct replace small readback mismatch")

        rep_large = spec.direct_replace_large_paths[0]
        v5 = make_run_bytes(spec.put_large_size, 8003, run_nonce_bytes, 6)
        v5_sha = sha256_bytes(v5)
        st, hdrs, _, _, _ = client.request_full(
            "POST", f"/_okdisk/v1/replace?{spec.direct_query(rep_large)}", body=v5, headers=api_hdr
        )
        expect(st == 204 and hdrs.get("x-okdisk-api") == "1", f"direct replace large: st={st}")
        st, hdrs, _, nbytes, digest = client.request_full(
            "GET",
            f"/_okdisk/v1/file?{spec.direct_query(rep_large)}",
            headers=api_hdr,
            stream_hash=True,
        )
        expect(st == 200 and nbytes == len(v5) and digest == v5_sha and hdrs.get("x-content-sha256") == v5_sha, "direct replace large readback mismatch")
        checks.append("direct_replace_small_and_large")

        # 13. If the isolated BenchClient script share is present, verify SHA-256 & read-only ACL
        if f"/{BENCH_SCRIPT_SHARE}/" in root_entries:
            script_url = f"/{BENCH_SCRIPT_SHARE}/{BENCH_SCRIPT_NAME}"
            local_script_sha, local_script_size = sha256_file(os.path.realpath(__file__))
            st, _, _, nbytes, digest = client.request_full("GET", script_url, stream_hash=True)
            expect(
                st == 200 and nbytes == local_script_size and digest == local_script_sha,
                f"GET {script_url}: status={st} nbytes={nbytes} (want {local_script_size}) "
                f"sha={digest} (want {local_script_sha})",
            )
            st, _, _, _, _ = client.request_full(
                "PUT", f"/{BENCH_SCRIPT_SHARE}/ro_probe.txt", body=b"deny"
            )
            expect(
                st == 403,
                f"PUT /{BENCH_SCRIPT_SHARE}/ro_probe.txt expected 403 (read-only isolation), got {st}",
            )
            checks.append("bench_script_isolated_ro")

        return {
            "label": label,
            "checks": checks,
            "propfind_meta": meta_entries,
            "walk_meta": walk_map,
            "small_stat": small_stat,
            "conn_stats": client.stats.to_dict(),
        }
    finally:
        client.close()


def cross_check_verifications(v_a: Dict[str, Any], v_b: Dict[str, Any]) -> List[str]:
    """Compare normalized metadata snapshots between daemon A and daemon B."""
    cross: List[str] = []
    if v_a["propfind_meta"] != v_b["propfind_meta"]:
        raise VerificationError(
            f"PROPFIND /Share/meta/ differs between {v_a['label']} and {v_b['label']}"
        )
    cross.append("propfind_meta_parity")

    if v_a["walk_meta"] != v_b["walk_meta"]:
        raise VerificationError(
            f"/_okdisk/v1/walk meta differs between {v_a['label']} and {v_b['label']}"
        )
    cross.append("direct_walk_parity")

    if v_a["small_stat"] != v_b["small_stat"]:
        raise VerificationError(
            f"/_okdisk/v1/stat differs between {v_a['label']} and {v_b['label']}: "
            f"{v_a['small_stat']} vs {v_b['small_stat']}"
        )
    cross.append("direct_stat_parity")
    return cross


def percentile(sorted_vals: Sequence[float], pct: float) -> float:
    if not sorted_vals:
        return 0.0
    if len(sorted_vals) == 1:
        return float(sorted_vals[0])
    k = (len(sorted_vals) - 1) * (pct / 100.0)
    lo = int(math.floor(k))
    hi = int(math.ceil(k))
    if lo == hi:
        return float(sorted_vals[lo])
    frac = k - lo
    return float(sorted_vals[lo] * (1.0 - frac) + sorted_vals[hi] * frac)


def summarize_latencies(latencies_ms: Sequence[float]) -> Dict[str, float]:
    s = sorted(latencies_ms)
    return {
        "p50_ms": round(percentile(s, 50.0), 4),
        "p95_ms": round(percentile(s, 95.0), 4),
        "p99_ms": round(percentile(s, 99.0), 4),
        "mean_ms": round(statistics.fmean(s), 4) if s else 0.0,
        "min_ms": round(s[0], 4) if s else 0.0,
        "max_ms": round(s[-1], 4) if s else 0.0,
    }


@dataclass
class OpConfig:
    op_id: str
    protocol: str          # "webdav" or "okdisk"
    kind: str              # "meta", "small_read", "large_read", "small_write", "large_write"
    description: str
    transfer_bytes: int    # >0 for payload transfer ops (used for MiB/s)
    iters_c1: int
    iters_c4: int
    warmup_iters: int
    round_total_reqs: Optional[int] = None  # when set, split across concurrency via max(1, N // c)

    def iters_for_concurrency(self, concurrency: int) -> int:
        if self.round_total_reqs is not None:
            return max(1, self.round_total_reqs // concurrency)
        return self.iters_c1 if concurrency == 1 else self.iters_c4


def build_op_configs(spec: FixtureSpec, args: argparse.Namespace) -> Dict[str, OpConfig]:
    fast_c1 = args.fast_iters
    fast_c4 = args.fast_iters
    write_c1 = args.write_iters
    write_c4 = args.write_iters

    # Large-read / large-write traffic budget:
    # Default uses total-requests-per-round knobs (--large-read-reqs / --large-write-reqs)
    # so 32 MiB traffic stays bounded (~<=3 min/concurrency over 1 Gbps LAN).
    # Legacy --large-read-iters / --large-write-iters remain supported as overrides.
    if args.large_read_iters is not None:
        lr_c1 = args.large_read_iters
        lr_c4 = max(1, (args.large_read_iters + 1) // 2)
        lr_total: Optional[int] = None
    else:
        lr_c1 = args.large_read_reqs
        lr_c4 = max(1, args.large_read_reqs // 4)
        lr_total = args.large_read_reqs

    if args.large_write_iters is not None:
        lw_c1 = args.large_write_iters
        lw_c4 = max(1, args.large_write_iters // 2)
        lw_total: Optional[int] = None
    else:
        lw_c1 = args.large_write_reqs
        lw_c4 = max(1, args.large_write_reqs // 4)
        lw_total = args.large_write_reqs

    ops = [
        OpConfig(
            "dav_propfind_listing",
            "webdav",
            "meta",
            f"PROPFIND /{spec.share_name}/meta/ (Depth: 1)",
            0,
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "dav_get_small_4k",
            "webdav",
            "small_read",
            f"GET /{spec.share_name}/{spec.small_rel} ({len(spec.small_bytes)}B)",
            len(spec.small_bytes),
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "dav_get_range_4k",
            "webdav",
            "small_read",
            f"GET /{spec.share_name}/{spec.large_rel} (4KiB Range)",
            4096,
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "dav_get_large_32m",
            "webdav",
            "large_read",
            f"GET /{spec.share_name}/{spec.large_rel} ({spec.large_size // (1 << 20)}MiB stream)",
            spec.large_size,
            lr_c1,
            lr_c4,
            1,
            round_total_reqs=lr_total,
        ),
        OpConfig(
            "dav_put_create_64k",
            "webdav",
            "small_write",
            f"PUT /{spec.share_name}/dav_put/new_*.bin ({spec.put_small_size // 1024}KiB create)",
            spec.put_small_size,
            write_c1,
            write_c4,
            min(2, write_c1),
        ),
        OpConfig(
            "dav_put_overwrite_64k",
            "webdav",
            "small_write",
            f"PUT /{spec.share_name}/dav_put/ov_w*.bin ({spec.put_small_size // 1024}KiB overwrite)",
            spec.put_small_size,
            write_c1,
            write_c4,
            min(2, write_c1),
        ),
        OpConfig(
            "dav_put_overwrite_large",
            "webdav",
            "large_write",
            f"PUT /{spec.share_name}/dav_put/ov_large_w*.bin ({spec.put_large_size // (1 << 20)}MiB overwrite)",
            spec.put_large_size,
            lw_c1,
            lw_c4,
            1,
            round_total_reqs=lw_total,
        ),
        OpConfig(
            "direct_stat",
            "okdisk",
            "meta",
            f"GET /_okdisk/v1/stat?root={spec.share_name}&path={spec.small_rel}",
            0,
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "direct_walk_listing",
            "okdisk",
            "meta",
            f"GET /_okdisk/v1/walk?root={spec.share_name}&path=meta",
            0,
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "direct_file_small_4k",
            "okdisk",
            "small_read",
            f"GET /_okdisk/v1/file?root={spec.share_name}&path={spec.small_rel} ({len(spec.small_bytes)}B)",
            len(spec.small_bytes),
            fast_c1,
            fast_c4,
            min(4, fast_c1),
        ),
        OpConfig(
            "direct_file_large_32m",
            "okdisk",
            "large_read",
            f"GET /_okdisk/v1/file?root={spec.share_name}&path={spec.large_rel} ({spec.large_size // (1 << 20)}MiB stream)",
            spec.large_size,
            lr_c1,
            lr_c4,
            1,
            round_total_reqs=lr_total,
        ),
        OpConfig(
            "direct_put_64k",
            "okdisk",
            "small_write",
            f"POST /_okdisk/v1/put ({spec.put_small_size // 1024}KiB create)",
            spec.put_small_size,
            write_c1,
            write_c4,
            min(2, write_c1),
        ),
        OpConfig(
            "direct_replace_overwrite_64k",
            "okdisk",
            "small_write",
            f"POST /_okdisk/v1/replace ({spec.put_small_size // 1024}KiB overwrite)",
            spec.put_small_size,
            write_c1,
            write_c4,
            min(2, write_c1),
        ),
        OpConfig(
            "direct_replace_overwrite_large",
            "okdisk",
            "large_write",
            f"POST /_okdisk/v1/replace ({spec.put_large_size // (1 << 20)}MiB overwrite)",
            spec.put_large_size,
            lw_c1,
            lw_c4,
            1,
            round_total_reqs=lw_total,
        ),
    ]
    return {o.op_id: o for o in ops}


def estimate_transfer_mib(
    op_configs: Dict[str, OpConfig],
    selected_ops: Sequence[str],
    concurrencies: Sequence[int],
    rounds: int,
    warmup_rounds: int,
) -> Dict[str, float]:
    """Estimate total payload traffic (MiB) across BOTH targets (warmup + timed rounds) per concurrency."""
    out: Dict[str, float] = {}
    for c in concurrencies:
        total_bytes = 0
        for op_id in selected_ops:
            op = op_configs[op_id]
            if op.transfer_bytes <= 0:
                continue
            reqs_per_target = (warmup_rounds * c * op.warmup_iters) + (
                rounds * c * op.iters_for_concurrency(c)
            )
            total_bytes += 2 * reqs_per_target * op.transfer_bytes
        out[str(c)] = round(total_bytes / (1024.0 * 1024.0), 1)
    return out


class BenchRunner:
    """Executes warmup and paired alternating benchmark rounds on two isolated targets."""

    def __init__(
        self,
        target_a: TargetEndpoint,
        target_b: TargetEndpoint,
        spec: FixtureSpec,
        timeout: float,
        keepalive: bool,
        run_nonce: str,
    ) -> None:
        self.targets = {target_a.label: target_a, target_b.label: target_b}
        self.label_a = target_a.label
        self.label_b = target_b.label
        self.spec = spec
        self.timeout = timeout
        self.keepalive = keepalive
        self.run_nonce = run_nonce
        self.run_nonce_bytes = decode_run_nonce(run_nonce)
        self.run_nonce_short = run_nonce[:8]
        # Per-target per-worker monotonic counters: zero lock contention and identical
        # (run_nonce, worker_id, seq) payload sequences sent to both daemons.
        self._worker_seq: Dict[str, List[int]] = {
            self.label_a: [100000] * spec.max_concurrency,
            self.label_b: [100000] * spec.max_concurrency,
        }

        # Precompute static URLs & headers
        self.propfind_url = f"/{spec.share_name}/meta/"
        self.propfind_hdrs = {
            "Depth": "1",
            "Content-Type": "application/xml; charset=utf-8",
        }
        self.small_url = f"/{spec.share_name}/{spec.small_rel}"
        self.large_url = f"/{spec.share_name}/{spec.large_rel}"
        self.api_hdr = {"X-OKDisk-API": "1"}
        self.direct_stat_url = f"/_okdisk/v1/stat?{spec.direct_query(spec.small_rel)}"
        self.direct_walk_url = f"/_okdisk/v1/walk?{spec.direct_query('meta')}"
        self.direct_small_url = f"/_okdisk/v1/file?{spec.direct_query(spec.small_rel)}"
        self.direct_large_url = f"/_okdisk/v1/file?{spec.direct_query(spec.large_rel)}"

        # Preallocate per-worker write buffers so timed loops avoid large memory allocations
        self.small_write_bufs = [
            make_mutable_payload(spec.put_small_size, 9100 + w)
            for w in range(spec.max_concurrency)
        ]
        self.large_write_bufs = [
            make_mutable_payload(spec.put_large_size, 9200 + w)
            for w in range(spec.max_concurrency)
        ]

    def _next_seq(self, target_label: str, worker_id: int) -> int:
        seqs = self._worker_seq[target_label]
        seqs[worker_id] += 1
        return seqs[worker_id]

    def _run_one_op(
        self,
        target_label: str,
        client: KeepAliveClient,
        op_id: str,
        worker_id: int,
        iter_idx: int,
        created_paths: List[str],
    ) -> Tuple[int, Optional[Tuple[str, int, int, Optional[int], str]]]:
        """Execute a single timed request; validate status/size/headers loudly.

        Returns (bytes_transferred, write_meta_or_none) where write_meta is
        (rel_path, expected_size, seq, expected_mtime_or_none, buf_kind).
        """
        spec = self.spec
        if op_id == "dav_propfind_listing":
            st, _, _, nbytes, _ = client.request_full(
                "PROPFIND",
                self.propfind_url,
                body=PROPFIND_ALLPROP_BODY,
                headers=self.propfind_hdrs,
                stream_discard=True,
            )
            if st != 207 or nbytes == 0:
                raise VerificationError(f"{op_id}: status={st} nbytes={nbytes}")
            return nbytes, None

        if op_id == "dav_get_small_4k":
            st, _, _, nbytes, _ = client.request_full(
                "GET", self.small_url, stream_discard=True
            )
            if st != 200 or nbytes != len(spec.small_bytes):
                raise VerificationError(f"{op_id}: status={st} nbytes={nbytes}")
            return nbytes, None

        if op_id == "dav_get_range_4k":
            start, length, _ = spec.range_cases[(worker_id + iter_idx) % len(spec.range_cases)]
            end = start + length - 1
            st, hdrs, _, nbytes, _ = client.request_full(
                "GET",
                self.large_url,
                headers={"Range": f"bytes={start}-{end}"},
                stream_discard=True,
            )
            want_cr = f"bytes {start}-{end}/{spec.large_size}"
            if st != 206 or nbytes != length or hdrs.get("content-range") != want_cr:
                raise VerificationError(
                    f"{op_id}: status={st} nbytes={nbytes} cr={hdrs.get('content-range')!r}"
                )
            return nbytes, None

        if op_id == "dav_get_large_32m":
            st, _, _, nbytes, _ = client.request_full(
                "GET", self.large_url, stream_discard=True
            )
            if st != 200 or nbytes != spec.large_size:
                raise VerificationError(f"{op_id}: status={st} nbytes={nbytes}")
            return nbytes, None

        if op_id == "dav_put_create_64k":
            seq = self._next_seq(target_label, worker_id)
            buf = self.small_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = f"dav_put/new_{self.run_nonce_short}_w{worker_id}_{seq}.bin"
            url = f"/{spec.share_name}/{rel}"
            mtime = 1710000000 + (seq % 100000)
            st, _, _, _, _ = client.request_full(
                "PUT",
                url,
                body=buf,
                headers={"X-OC-Mtime": str(mtime)},
                stream_discard=True,
            )
            if st != 201:
                raise VerificationError(f"{op_id} ({url}): status={st}, want 201")
            created_paths.append(url)
            return len(buf), (rel, len(buf), seq, mtime, "small")

        if op_id == "dav_put_overwrite_64k":
            seq = self._next_seq(target_label, worker_id)
            buf = self.small_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = spec.dav_ov_paths[worker_id]
            url = f"/{spec.share_name}/{rel}"
            mtime = 1710000000 + (seq % 100000)
            st, _, _, _, _ = client.request_full(
                "PUT",
                url,
                body=buf,
                headers={"X-OC-Mtime": str(mtime)},
                stream_discard=True,
            )
            if st != 204:
                raise VerificationError(f"{op_id} ({url}): status={st}, want 204")
            return len(buf), (rel, len(buf), seq, mtime, "small")

        if op_id == "dav_put_overwrite_large":
            seq = self._next_seq(target_label, worker_id)
            buf = self.large_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = spec.dav_ov_large_paths[worker_id]
            url = f"/{spec.share_name}/{rel}"
            st, _, _, _, _ = client.request_full(
                "PUT",
                url,
                body=buf,
                stream_discard=True,
            )
            if st != 204:
                raise VerificationError(f"{op_id} ({url}): status={st}, want 204")
            return len(buf), (rel, len(buf), seq, None, "large")

        if op_id == "direct_stat":
            st, hdrs, _, nbytes, _ = client.request_full(
                "GET", self.direct_stat_url, headers=self.api_hdr, stream_discard=True
            )
            if st != 200 or hdrs.get("x-okdisk-api") != "1" or nbytes == 0:
                raise VerificationError(f"{op_id}: status={st} hdrs={hdrs} nbytes={nbytes}")
            return nbytes, None

        if op_id == "direct_walk_listing":
            st, hdrs, _, nbytes, _ = client.request_full(
                "GET", self.direct_walk_url, headers=self.api_hdr, stream_discard=True
            )
            if st != 200 or hdrs.get("x-okdisk-api") != "1" or nbytes == 0:
                raise VerificationError(f"{op_id}: status={st} hdrs={hdrs} nbytes={nbytes}")
            return nbytes, None

        if op_id == "direct_file_small_4k":
            st, hdrs, _, nbytes, _ = client.request_full(
                "GET", self.direct_small_url, headers=self.api_hdr, stream_discard=True
            )
            if (
                st != 200
                or hdrs.get("x-okdisk-api") != "1"
                or hdrs.get("x-content-sha256") != spec.small_sha
                or nbytes != len(spec.small_bytes)
            ):
                raise VerificationError(f"{op_id}: status={st} nbytes={nbytes} hdrs={hdrs}")
            return nbytes, None

        if op_id == "direct_file_large_32m":
            st, hdrs, _, nbytes, _ = client.request_full(
                "GET", self.direct_large_url, headers=self.api_hdr, stream_discard=True
            )
            if (
                st != 200
                or hdrs.get("x-okdisk-api") != "1"
                or hdrs.get("x-content-sha256") != spec.large_sha
                or nbytes != spec.large_size
            ):
                raise VerificationError(f"{op_id}: status={st} nbytes={nbytes} hdrs={hdrs}")
            return nbytes, None

        if op_id == "direct_put_64k":
            seq = self._next_seq(target_label, worker_id)
            buf = self.small_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = f"direct_put/new_{self.run_nonce_short}_w{worker_id}_{seq}.bin"
            url = f"/_okdisk/v1/put?{spec.direct_query(rel)}"
            st, hdrs, _, _, _ = client.request_full(
                "POST", url, body=buf, headers=self.api_hdr, stream_discard=True
            )
            if st != 204 or hdrs.get("x-okdisk-api") != "1":
                raise VerificationError(f"{op_id} ({rel}): status={st} hdrs={hdrs}")
            created_paths.append(rel)
            return len(buf), (rel, len(buf), seq, None, "small")

        if op_id == "direct_replace_overwrite_64k":
            seq = self._next_seq(target_label, worker_id)
            buf = self.small_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = spec.direct_replace_paths[worker_id]
            url = f"/_okdisk/v1/replace?{spec.direct_query(rel)}"
            st, hdrs, _, _, _ = client.request_full(
                "POST", url, body=buf, headers=self.api_hdr, stream_discard=True
            )
            if st != 204 or hdrs.get("x-okdisk-api") != "1":
                raise VerificationError(f"{op_id} ({rel}): status={st} hdrs={hdrs}")
            return len(buf), (rel, len(buf), seq, None, "small")

        if op_id == "direct_replace_overwrite_large":
            seq = self._next_seq(target_label, worker_id)
            buf = self.large_write_bufs[worker_id]
            stamp_unique_payload(buf, self.run_nonce_bytes, worker_id, seq)
            rel = spec.direct_replace_large_paths[worker_id]
            url = f"/_okdisk/v1/replace?{spec.direct_query(rel)}"
            st, hdrs, _, _, _ = client.request_full(
                "POST", url, body=buf, headers=self.api_hdr, stream_discard=True
            )
            if st != 204 or hdrs.get("x-okdisk-api") != "1":
                raise VerificationError(f"{op_id} ({rel}): status={st} hdrs={hdrs}")
            return len(buf), (rel, len(buf), seq, None, "large")

        raise BenchmarkError(f"unknown op_id: {op_id}")

    def _cleanup_created(
        self, target: TargetEndpoint, op_id: str, created_paths: List[str]
    ) -> None:
        if not created_paths:
            return
        client = KeepAliveClient(target.port, host=target.host, timeout=self.timeout, keepalive=True)
        try:
            if op_id == "dav_put_create_64k":
                for url in created_paths:
                    st, _, _, _, _ = client.request_full("DELETE", url, stream_discard=True)
                    if st != 204:
                        raise VerificationError(
                            f"[{target.label}] cleanup DELETE {url}: status={st}, want 204"
                        )
            elif op_id == "direct_put_64k":
                for rel in created_paths:
                    url = f"/_okdisk/v1/remove?{self.spec.direct_query(rel)}"
                    st, hdrs, _, _, _ = client.request_full(
                        "POST", url, headers=self.api_hdr, stream_discard=True
                    )
                    if st != 204 or hdrs.get("x-okdisk-api") != "1":
                        raise VerificationError(
                            f"[{target.label}] cleanup remove {rel}: status={st} hdrs={hdrs}"
                        )
        finally:
            client.close()

    def _run_round_on_target(
        self,
        target: TargetEndpoint,
        op: OpConfig,
        concurrency: int,
        iters_per_worker: int,
        cleanup_created: bool = True,
    ) -> Dict[str, Any]:
        clients = [
            KeepAliveClient(target.port, host=target.host, timeout=self.timeout, keepalive=self.keepalive)
            for _ in range(concurrency)
        ]
        barrier = threading.Barrier(concurrency)
        all_created: List[str] = []
        created_lock = threading.Lock()

        def worker(
            wid: int,
        ) -> Tuple[
            List[float],
            int,
            ConnStats,
            Optional[Tuple[str, int, int, Optional[int], str]],
        ]:
            c = clients[wid]
            lats: List[float] = []
            w_bytes = 0
            local_created: List[str] = []
            last_write: Optional[Tuple[str, int, int, Optional[int], str]] = None
            barrier.wait()
            for idx in range(iters_per_worker):
                t0 = time.perf_counter_ns()
                n, wmeta = self._run_one_op(target.label, c, op.op_id, wid, idx, local_created)
                t1 = time.perf_counter_ns()
                lats.append((t1 - t0) / 1_000_000.0)
                w_bytes += n
                if wmeta is not None:
                    last_write = wmeta
            if local_created:
                with created_lock:
                    all_created.extend(local_created)
            return lats, w_bytes, c.stats, last_write

        worker_last_writes: List[Tuple[int, Optional[Tuple[str, int, int, Optional[int], str]]]] = []
        try:
            wall_t0 = time.perf_counter()
            if concurrency == 1:
                lats, total_bytes, st, lw = worker(0)
                latencies_ms = lats
                merged_stats = st
                worker_last_writes.append((0, lw))
            else:
                latencies_ms = []
                total_bytes = 0
                merged_stats = ConnStats()
                with ThreadPoolExecutor(max_workers=concurrency) as pool:
                    futs = [(wid, pool.submit(worker, wid)) for wid in range(concurrency)]
                    for wid, fut in futs:
                        lats, wb, st, lw = fut.result()
                        latencies_ms.extend(lats)
                        total_bytes += wb
                        merged_stats.merge(st)
                        worker_last_writes.append((wid, lw))
            wall_elapsed_s = time.perf_counter() - wall_t0
        finally:
            for c in clients:
                c.close()

        # Untimed: capture exact expected SHA-256 of each worker's last sent payload before
        # any subsequent target run reuses the worker write buffers.
        expected_last_writes: Dict[str, Tuple[int, str, Optional[int]]] = {}
        for wid, lw in worker_last_writes:
            if lw is None:
                continue
            rel_path, exp_size, last_seq, exp_mtime, buf_kind = lw
            buf = self.small_write_bufs[wid] if buf_kind == "small" else self.large_write_bufs[wid]
            if len(buf) != exp_size:
                raise BenchmarkError(
                    f"[{target.label}] internal write buffer size mismatch for {rel_path}: "
                    f"len={len(buf)} vs expected={exp_size}"
                )
            if len(buf) >= 32:
                got_wid, got_seq = struct.unpack_from(">QQ", buf, 16)
                if bytes(buf[0:16]) != self.run_nonce_bytes or got_wid != wid or got_seq != last_seq:
                    raise BenchmarkError(
                        f"[{target.label}] internal write buffer header mismatch for {rel_path}"
                    )
            expected_last_writes[rel_path] = (exp_size, hashlib.sha256(buf).hexdigest(), exp_mtime)

        # Untimed cleanup of created files so directory size remains constant across rounds
        uncleaned_created: List[str] = []
        if all_created:
            if cleanup_created:
                self._cleanup_created(target, op.op_id, all_created)
            else:
                uncleaned_created = all_created

        ops_count = len(latencies_ms)
        ops_per_sec = ops_count / wall_elapsed_s if wall_elapsed_s > 0 else 0.0
        mib_per_sec = (
            (total_bytes / (1024.0 * 1024.0)) / wall_elapsed_s
            if (wall_elapsed_s > 0 and op.transfer_bytes > 0)
            else None
        )
        return {
            "ops_count": ops_count,
            "bytes_total": total_bytes,
            "elapsed_s": wall_elapsed_s,
            "ops_per_sec": ops_per_sec,
            "mib_per_sec": mib_per_sec,
            "latencies_ms": latencies_ms,
            "summary": summarize_latencies(latencies_ms),
            "conn_stats": merged_stats,
            "expected_last_writes": expected_last_writes,
            "uncleaned_created": uncleaned_created,
        }

    def _post_write_spot_check(
        self,
        target: TargetEndpoint,
        op_id: str,
        expected_last_writes: Dict[str, Tuple[int, str, Optional[int]]],
        expected_path_count: int,
    ) -> int:
        """Untimed integrity check comparing readback against the exact client-sent digest per path."""
        if op_id not in WRITE_OPS:
            return 0
        if not expected_last_writes or len(expected_last_writes) != expected_path_count:
            raise VerificationError(
                f"[{target.label}] post-write check {op_id}: tracked {len(expected_last_writes)} "
                f"paths, expected {expected_path_count}"
            )
        is_dav = op_id in (
            "dav_put_create_64k",
            "dav_put_overwrite_64k",
            "dav_put_overwrite_large",
        )
        client = KeepAliveClient(target.port, host=target.host, timeout=self.timeout, keepalive=True)
        try:
            checked = 0
            for rel_path, (exp_size, exp_sha, exp_mtime) in sorted(expected_last_writes.items()):
                if is_dav:
                    url = f"/{self.spec.share_name}/{rel_path}"
                    st, hdrs, _, nbytes, digest = client.request_full("GET", url, stream_hash=True)
                    if (
                        st != 200
                        or nbytes != exp_size
                        or digest != exp_sha
                        or hdrs.get("etag") != f'"{exp_sha}"'
                    ):
                        raise VerificationError(
                            f"[{target.label}] post-write check {op_id} ({rel_path}) failed: "
                            f"st={st} n={nbytes} (want {exp_size}) "
                            f"etag={hdrs.get('etag')!r} got_sha={digest} want_sha={exp_sha}"
                        )
                    if exp_mtime is not None:
                        want_lm = email.utils.formatdate(exp_mtime, usegmt=True)
                        if hdrs.get("last-modified") != want_lm:
                            raise VerificationError(
                                f"[{target.label}] post-write check {op_id} ({rel_path}) "
                                f"last-modified={hdrs.get('last-modified')!r}, want {want_lm!r}"
                            )
                else:
                    url = f"/_okdisk/v1/file?{self.spec.direct_query(rel_path)}"
                    st, hdrs, _, nbytes, digest = client.request_full(
                        "GET", url, headers=self.api_hdr, stream_hash=True
                    )
                    if (
                        st != 200
                        or hdrs.get("x-okdisk-api") != "1"
                        or nbytes != exp_size
                        or digest != exp_sha
                        or hdrs.get("x-content-sha256") != exp_sha
                    ):
                        raise VerificationError(
                            f"[{target.label}] post-write check {op_id} ({rel_path}) failed: "
                            f"st={st} api={hdrs.get('x-okdisk-api')!r} n={nbytes} (want {exp_size}) "
                            f"hdr_sha={hdrs.get('x-content-sha256')!r} got_sha={digest} want_sha={exp_sha}"
                        )
                checked += 1
            return checked
        finally:
            client.close()

    def benchmark_op(
        self,
        op: OpConfig,
        concurrency: int,
        rounds: int,
        warmup_rounds: int,
    ) -> Dict[str, Any]:
        iters = op.iters_for_concurrency(concurrency)
        w_iters = op.warmup_iters

        # Warmup (untimed) on both targets
        for _ in range(warmup_rounds):
            for lbl in (self.label_a, self.label_b):
                self._run_round_on_target(
                    self.targets[lbl], op, concurrency, w_iters, cleanup_created=True
                )

        # Paired alternating rounds (AB, BA, AB, BA, ...)
        round_records: List[Dict[str, Any]] = []
        pooled: Dict[str, Dict[str, Any]] = {
            self.label_a: {
                "latencies_ms": [],
                "elapsed_s": 0.0,
                "ops_count": 0,
                "bytes_total": 0,
                "round_ops_per_sec": [],
                "round_mib_per_sec": [],
                "round_p50_ms": [],
                "round_p95_ms": [],
                "conn_stats": ConnStats(),
            },
            self.label_b: {
                "latencies_ms": [],
                "elapsed_s": 0.0,
                "ops_count": 0,
                "bytes_total": 0,
                "round_ops_per_sec": [],
                "round_mib_per_sec": [],
                "round_p50_ms": [],
                "round_p95_ms": [],
                "conn_stats": ConnStats(),
            },
        }

        paired_throughput_ratios: List[float] = []
        paired_p50_ratios: List[float] = []
        paired_p95_ratios: List[float] = []
        last_round_created: Dict[str, List[str]] = {self.label_a: [], self.label_b: []}
        last_round_expected: Dict[str, Dict[str, Tuple[int, str, Optional[int]]]] = {}
        post_write_verified: Optional[Dict[str, int]] = None

        try:
            for r in range(rounds):
                is_last = r == (rounds - 1)
                order = (self.label_a, self.label_b) if (r % 2 == 0) else (self.label_b, self.label_a)
                r_out: Dict[str, Any] = {"round": r, "order": list(order)}
                per_label_res: Dict[str, Dict[str, Any]] = {}
                for lbl in order:
                    res = self._run_round_on_target(
                        self.targets[lbl],
                        op,
                        concurrency,
                        iters,
                        cleanup_created=(not is_last),
                    )
                    per_label_res[lbl] = res
                    if is_last:
                        last_round_created[lbl] = res["uncleaned_created"]
                        last_round_expected[lbl] = res["expected_last_writes"]
                    p = pooled[lbl]
                    p["latencies_ms"].extend(res["latencies_ms"])
                    p["elapsed_s"] += res["elapsed_s"]
                    p["ops_count"] += res["ops_count"]
                    p["bytes_total"] += res["bytes_total"]
                    p["round_ops_per_sec"].append(res["ops_per_sec"])
                    if res["mib_per_sec"] is not None:
                        p["round_mib_per_sec"].append(res["mib_per_sec"])
                    p["round_p50_ms"].append(res["summary"]["p50_ms"])
                    p["round_p95_ms"].append(res["summary"]["p95_ms"])
                    p["conn_stats"].merge(res["conn_stats"])

                    r_out[lbl] = {
                        "ops_count": res["ops_count"],
                        "bytes_total": res["bytes_total"],
                        "elapsed_s": round(res["elapsed_s"], 6),
                        "ops_per_sec": round(res["ops_per_sec"], 3),
                        "mib_per_sec": round(res["mib_per_sec"], 3) if res["mib_per_sec"] is not None else None,
                        "p50_ms": res["summary"]["p50_ms"],
                        "p95_ms": res["summary"]["p95_ms"],
                        "conn_stats": res["conn_stats"].to_dict(),
                    }

                ra = per_label_res[self.label_a]
                rb = per_label_res[self.label_b]
                if ra["ops_per_sec"] > 0:
                    paired_throughput_ratios.append(rb["ops_per_sec"] / ra["ops_per_sec"])
                if ra["summary"]["p50_ms"] > 0:
                    paired_p50_ratios.append(rb["summary"]["p50_ms"] / ra["summary"]["p50_ms"])
                if ra["summary"]["p95_ms"] > 0:
                    paired_p95_ratios.append(rb["summary"]["p95_ms"] / ra["summary"]["p95_ms"])
                round_records.append(r_out)

            # Shared-nonce symmetry invariant: both daemons must receive identical final write targets & digests
            if op.op_id in WRITE_OPS:
                if last_round_expected.get(self.label_a) != last_round_expected.get(self.label_b):
                    raise VerificationError(
                        f"internal shared-nonce write parity mismatch on {op.op_id} between "
                        f"{self.label_a} and {self.label_b}"
                    )
                post_write_verified = {}
                for lbl in (self.label_a, self.label_b):
                    post_write_verified[lbl] = self._post_write_spot_check(
                        self.targets[lbl],
                        op.op_id,
                        last_round_expected[lbl],
                        expected_path_count=concurrency,
                    )
        finally:
            cleanup_err: Optional[Exception] = None
            for lbl in (self.label_a, self.label_b):
                if last_round_created[lbl]:
                    try:
                        self._cleanup_created(self.targets[lbl], op.op_id, last_round_created[lbl])
                    except Exception as exc:
                        if cleanup_err is None:
                            cleanup_err = exc
                    finally:
                        last_round_created[lbl] = []
            if cleanup_err is not None and sys.exc_info()[0] is None:
                raise cleanup_err

        def finalize_target(lbl: str) -> Dict[str, Any]:
            p = pooled[lbl]
            lat = summarize_latencies(p["latencies_ms"])
            agg_ops_s = p["ops_count"] / p["elapsed_s"] if p["elapsed_s"] > 0 else 0.0
            agg_mib_s = (
                (p["bytes_total"] / (1024.0 * 1024.0)) / p["elapsed_s"]
                if (p["elapsed_s"] > 0 and op.transfer_bytes > 0)
                else None
            )
            return {
                "ops_count": p["ops_count"],
                "bytes_total": p["bytes_total"],
                "total_elapsed_s": round(p["elapsed_s"], 6),
                "ops_per_sec": round(agg_ops_s, 3),
                "round_ops_per_sec_median": round(statistics.median(p["round_ops_per_sec"]), 3),
                "mib_per_sec": round(agg_mib_s, 3) if agg_mib_s is not None else None,
                "round_mib_per_sec_median": (
                    round(statistics.median(p["round_mib_per_sec"]), 3)
                    if p["round_mib_per_sec"]
                    else None
                ),
                **lat,
                "round_p50_median_ms": round(statistics.median(p["round_p50_ms"]), 4),
                "round_p95_median_ms": round(statistics.median(p["round_p95_ms"]), 4),
                "conn_stats": p["conn_stats"].to_dict(),
            }

        ta = finalize_target(self.label_a)
        tb = finalize_target(self.label_b)

        def safe_ratio(num: Optional[float], den: Optional[float]) -> Optional[float]:
            if num is None or den is None or den == 0:
                return None
            return round(num / den, 4)

        comparison = {
            "ratio_basis": f"{self.label_b}_over_{self.label_a}",
            "latency_p50_ratio": safe_ratio(tb["p50_ms"], ta["p50_ms"]),
            "latency_p95_ratio": safe_ratio(tb["p95_ms"], ta["p95_ms"]),
            "throughput_ops_ratio": safe_ratio(tb["ops_per_sec"], ta["ops_per_sec"]),
            "throughput_mib_ratio": safe_ratio(tb["mib_per_sec"], ta["mib_per_sec"]),
            "paired_round_throughput_ratio_median": (
                round(statistics.median(paired_throughput_ratios), 4)
                if paired_throughput_ratios
                else None
            ),
            "paired_round_p50_ratio_median": (
                round(statistics.median(paired_p50_ratios), 4) if paired_p50_ratios else None
            ),
            "paired_round_p95_ratio_median": (
                round(statistics.median(paired_p95_ratios), 4) if paired_p95_ratios else None
            ),
        }

        return {
            "op_id": op.op_id,
            "protocol": op.protocol,
            "kind": op.kind,
            "description": op.description,
            "transfer_bytes": op.transfer_bytes,
            "concurrency": concurrency,
            "rounds": rounds,
            "warmup_rounds": warmup_rounds,
            "iters_per_worker_per_round": iters,
            "post_write_verified_paths": post_write_verified,
            "targets": {
                self.label_a: ta,
                self.label_b: tb,
            },
            "comparison": comparison,
            "round_records": round_records,
        }


def format_human_report(report: Dict[str, Any]) -> str:
    lines: List[str] = []
    mode = report["mode"]
    a_lbl = report["config"]["go_label"]
    b_lbl = report["config"]["native_label"]
    title = "OkDisk Remote Benchmark" if mode.startswith("client_") else "OkDisk Loopback Benchmark"
    lines.append(f"=== {title} ({mode}) ===")
    lines.append(
        f"Host: {report['host']['system']} {report['host']['release']} "
        f"({report['host']['machine']}, cpus={report['host']['cpu_count']})"
    )
    if report.get("run_nonce"):
        lines.append(f"Run nonce: {report['run_nonce']} (shared across {a_lbl} and {b_lbl})")
    if "binaries" in report:
        for key in (a_lbl, b_lbl, "cli"):
            b = report["binaries"][key]
            lines.append(f"  {key:8s}: {b['path']} ({b['size']} bytes, sha256={b['sha256'][:12]}...)")
    if "remote" in report:
        rem = report["remote"]
        lines.append(
            f"  remote  : host={rem['host']} {a_lbl}_port={rem['go_port']} {b_lbl}_port={rem['native_port']}"
        )

    ver = report["verification"]
    lines.append(
        f"Verification: PASSED "
        f"({a_lbl}={len(ver['targets'][a_lbl]['checks'])} checks, "
        f"{b_lbl}={len(ver['targets'][b_lbl]['checks'])} checks, "
        f"cross={len(ver['cross_checks'])} checks)"
    )

    if mode in ("verify_only", "client_verify_only"):
        return "\n".join(lines)

    est = report["config"].get("estimated_transfer_mib_by_concurrency")
    if est:
        est_str = ", ".join(f"c={k}: ~{v:.0f} MiB" for k, v in est.items())
        lines.append(f"Planned transfer (both targets, warmup+timed): {est_str}")

    for conc_str, ops_map in report["results"].items():
        lines.append("")
        lines.append(f"--- Concurrency = {conc_str} (paired alternating rounds = {report['config']['rounds']}) ---")
        header = (
            f"{'Operation':<30} "
            f"{a_lbl + ' p50/p95(ms)':>18} "
            f"{b_lbl + ' p50/p95(ms)':>18} "
            f"{'p50x':>7} {'p95x':>7} "
            f"{a_lbl + ' tput':>14} {b_lbl + ' tput':>14} {'tputx':>7}"
        )
        lines.append(header)
        lines.append("-" * len(header))
        for op_id, res in ops_map.items():
            ta = res["targets"][a_lbl]
            tb = res["targets"][b_lbl]
            cmp_ = res["comparison"]
            a_lat = f"{ta['p50_ms']:.2f}/{ta['p95_ms']:.2f}"
            b_lat = f"{tb['p50_ms']:.2f}/{tb['p95_ms']:.2f}"
            p50x = f"{cmp_['latency_p50_ratio']:.2f}x" if cmp_["latency_p50_ratio"] is not None else "n/a"
            p95x = f"{cmp_['latency_p95_ratio']:.2f}x" if cmp_["latency_p95_ratio"] is not None else "n/a"
            if ta["mib_per_sec"] is not None and tb["mib_per_sec"] is not None:
                a_tp = f"{ta['mib_per_sec']:.1f} MiB/s"
                b_tp = f"{tb['mib_per_sec']:.1f} MiB/s"
                tpx = f"{cmp_['throughput_mib_ratio']:.2f}x" if cmp_["throughput_mib_ratio"] is not None else "n/a"
            else:
                a_tp = f"{ta['ops_per_sec']:.1f} op/s"
                b_tp = f"{tb['ops_per_sec']:.1f} op/s"
                tpx = f"{cmp_['throughput_ops_ratio']:.2f}x" if cmp_["throughput_ops_ratio"] is not None else "n/a"
            lines.append(
                f"{op_id:<30} {a_lat:>18} {b_lat:>18} {p50x:>7} {p95x:>7} {a_tp:>14} {b_tp:>14} {tpx:>7}"
            )
    lines.append("")
    lines.append(
        f"Ratio legend: p50x/p95x = {b_lbl}/{a_lbl} (<1.00x means {b_lbl} lower latency); "
        f"tputx = {b_lbl}/{a_lbl} (>1.00x means {b_lbl} higher throughput)."
    )
    return "\n".join(lines)


def parse_args(argv: Optional[Sequence[str]] = None) -> argparse.Namespace:
    root = repo_root()
    p = argparse.ArgumentParser(
        description="Self-contained loopback & split-network benchmark/verifier for Go (okdiskd) vs C (okdisk-native) OkDisk daemons."
    )
    p.add_argument(
        "--mode",
        choices=("local", "server", "client"),
        default="local",
        help="Execution mode: local (single-host loopback, default), server (Mac host with ACL), or client (Ubuntu remote runner).",
    )
    p.add_argument(
        "--go-bin",
        default=os.environ.get("OKDISK_GO_BIN") or os.path.join(root, "build", "okdiskd"),
        help="Path to Go daemon binary (local/server modes; default: $OKDISK_GO_BIN or build/okdiskd)",
    )
    p.add_argument(
        "--native-bin",
        default=os.environ.get("OKDISK_NATIVE_BIN") or os.path.join(root, "build", "okdisk-native"),
        help="Path to native C daemon binary (local/server modes; default: $OKDISK_NATIVE_BIN or build/okdisk-native)",
    )
    p.add_argument(
        "--cli",
        default=os.environ.get("OKDISK_CLI") or os.path.join(root, "build", "okdiskctl"),
        help="Path to okdiskctl binary shared by both daemons (local/server modes; default: $OKDISK_CLI or build/okdiskctl)",
    )
    p.add_argument("--go-label", default="go", help="Label for first daemon (default: go)")
    p.add_argument("--native-label", default="native", help="Label for second daemon (default: native)")

    # Split server/client network arguments
    p.add_argument(
        "--bind-ip",
        default="",
        help="[server mode] Explicit private IPv4 to bind both shares on (NOT 0.0.0.0; 127.0.0.1 allowed for loopback smoke).",
    )
    p.add_argument(
        "--allow-client",
        default="",
        help="[server mode] Explicit single client IPv4 or IPv4/32 allowed via share ACL (strict /32 only).",
    )
    p.add_argument(
        "--host",
        default="",
        help="[client mode] Remote server private IPv4 address to benchmark.",
    )
    p.add_argument(
        "--go-port",
        type=int,
        default=0,
        help="[server/client mode] Share port for Go daemon (server: 0 auto-picks free port on --bind-ip; client: required).",
    )
    p.add_argument(
        "--native-port",
        type=int,
        default=0,
        help="[server/client mode] Share port for native daemon (server: 0 auto-picks free port on --bind-ip; client: required).",
    )
    p.add_argument(
        "--server-timeout",
        type=float,
        default=1800.0,
        help="[server mode] Bounded lifetime in seconds before automatic shutdown & cleanup (default: 1800, max: 86400).",
    )
    p.add_argument(
        "--stop-file",
        default="",
        help="[server mode] Optional file path whose creation triggers clean server shutdown.",
    )
    p.add_argument(
        "--server-info",
        default="",
        help="[server mode] Optional path to write atomic JSON readiness info once shares are listening.",
    )
    p.add_argument(
        "--no-serve-bench-script",
        action="store_true",
        help="[server mode] Do not expose isolated read-only /BenchClient/bench.py for client transfer.",
    )

    p.add_argument(
        "--verify-only",
        "--smoke",
        dest="verify_only",
        action="store_true",
        help="Run correctness verification and cross-daemon parity checks only (no timed rounds).",
    )
    p.add_argument(
        "--rounds",
        type=int,
        default=6,
        help="Paired alternating rounds per (operation, concurrency) (default: 6; min 6 unless --allow-short-rounds).",
    )
    p.add_argument(
        "--allow-short-rounds",
        action="store_true",
        help="Allow --rounds < 6 (for quick local harness debugging only).",
    )
    p.add_argument(
        "--warmup-rounds",
        type=int,
        default=1,
        help="Untimed warmup rounds per (operation, concurrency) before timed rounds (default: 1).",
    )
    p.add_argument(
        "--concurrency",
        default="1,4",
        help="Comma-separated concurrency levels to benchmark (default: 1,4).",
    )
    p.add_argument(
        "--ops",
        default="all",
        help=f"Comma-separated operations or 'all' (available: {','.join(ALL_OPERATIONS)}).",
    )
    p.add_argument("--small-kib", type=int, default=4, help="Small read fixture size in KiB (default: 4).")
    p.add_argument("--large-mib", type=int, default=32, help="Large streaming read fixture size in MiB (default: 32).")
    p.add_argument("--put-small-kib", type=int, default=64, help="Small PUT/overwrite payload size in KiB (default: 64).")
    p.add_argument("--put-large-mib", type=int, default=4, help="Large PUT/overwrite payload size in MiB (default: 4).")
    p.add_argument("--meta-files", type=int, default=64, help="Top-level files in /Share/meta/ (default: 64).")
    p.add_argument("--fast-iters", type=int, default=25, help="Iterations/worker/round for metadata & small reads (default: 25).")
    p.add_argument("--write-iters", type=int, default=8, help="Iterations/worker/round for small writes (default: 8).")
    p.add_argument(
        "--large-read-reqs",
        type=int,
        default=4,
        help="Total 32MiB GET/file requests per round per daemon across all workers (default: 4; c=1 -> 4/worker, c=4 -> 1/worker; keeps GbE runs <=~3 min/concurrency).",
    )
    p.add_argument(
        "--large-write-reqs",
        type=int,
        default=2,
        help="Total large overwrite requests per round per daemon across all workers (default: 2; c=1 -> 2/worker, c=4 -> 1/worker).",
    )
    p.add_argument(
        "--large-read-iters",
        type=int,
        default=None,
        help="Optional per-worker override for large streaming reads (overrides --large-read-reqs).",
    )
    p.add_argument(
        "--large-write-iters",
        type=int,
        default=None,
        help="Optional per-worker override for large overwrites (overrides --large-write-reqs).",
    )
    p.add_argument("--no-keepalive", action="store_true", help="Disable HTTP/1.1 connection reuse (default: reuse enabled).")
    p.add_argument("--timeout", type=float, default=120.0, help="Per-HTTP-request timeout in seconds (default: 120).")
    p.add_argument("--output", default="", help="Write machine-readable JSON results to this file path.")
    p.add_argument("--json-only", action="store_true", help="Print machine-readable JSON only to stdout.")
    p.add_argument("--scratch-dir", default="", help="Parent directory for isolated scratch workspace (default: system tmp).")
    p.add_argument("--keep-scratch", action="store_true", help="Keep scratch directory on exit for inspection.")
    return p.parse_args(argv)


def parse_concurrencies(raw: str) -> List[int]:
    concurrencies: List[int] = []
    for tok in raw.split(","):
        tok = tok.strip()
        if not tok:
            continue
        val = int(tok)
        if val < 1 or val > 8:
            raise BenchmarkError(f"concurrency {val} out of supported range 1..8 (matches --max-transfers 8)")
        if val not in concurrencies:
            concurrencies.append(val)
    if not concurrencies:
        raise BenchmarkError("--concurrency must specify at least one integer")
    return concurrencies


def parse_selected_ops(raw: str) -> List[str]:
    if raw.strip().lower() == "all":
        return list(ALL_OPERATIONS)
    selected_ops = [x.strip() for x in raw.split(",") if x.strip()]
    unknown = [x for x in selected_ops if x not in ALL_OPERATIONS]
    if unknown:
        raise BenchmarkError(f"unknown operation(s): {', '.join(unknown)}")
    if not selected_ops:
        raise BenchmarkError("--ops selected no operations")
    return selected_ops


def validate_port_arg(port: int, flag_name: str, allow_zero: bool) -> int:
    if allow_zero and port == 0:
        return 0
    if port < 1 or port > 65535:
        raise BenchmarkError(f"{flag_name} must be in 1..65535 (got {port})")
    return port


def emit_report(report: Dict[str, Any], args: argparse.Namespace) -> None:
    json_text = json.dumps(report, indent=2, sort_keys=False) + "\n"
    if args.output:
        out_dir = os.path.dirname(os.path.abspath(args.output))
        if out_dir:
            os.makedirs(out_dir, exist_ok=True)
        with open(args.output, "w", encoding="utf-8") as f:
            f.write(json_text)

    if args.json_only:
        sys.stdout.write(json_text)
    else:
        sys.stdout.write(format_human_report(report) + "\n")
        if args.output:
            sys.stdout.write(f"Machine-readable JSON written to: {os.path.abspath(args.output)}\n")


def run_server_mode(args: argparse.Namespace, concurrencies: List[int]) -> int:
    bind_ip = validate_private_ipv4(args.bind_ip, "--bind-ip")
    _, allow_cidr = validate_client_cidr32(args.allow_client, "--allow-client")

    if args.server_timeout <= 0 or args.server_timeout > 86400:
        raise BenchmarkError("--server-timeout must be between 1 and 86400 seconds")

    go_port = validate_port_arg(args.go_port, "--go-port", allow_zero=True)
    native_port = validate_port_arg(args.native_port, "--native-port", allow_zero=True)
    if go_port == 0:
        go_port = free_port_on_ip(bind_ip)
    if native_port == 0:
        for _ in range(10):
            cand = free_port_on_ip(bind_ip)
            if cand != go_port:
                native_port = cand
                break
        if native_port == 0:
            raise BenchmarkError("failed to pick a distinct free port for --native-port")
    if go_port == native_port:
        raise BenchmarkError(f"--go-port and --native-port must be distinct (both {go_port})")

    go_bin = resolve_executable(args.go_bin, f"--go-bin ({args.go_label})")
    native_bin = resolve_executable(args.native_bin, f"--native-bin ({args.native_label})")
    cli_bin = resolve_executable(args.cli, "--cli (okdiskctl)")

    go_sha, go_size = sha256_file(go_bin)
    native_sha, native_size = sha256_file(native_bin)
    cli_sha, cli_size = sha256_file(cli_bin)

    script_path = os.path.realpath(__file__)
    serve_script = not args.no_serve_bench_script
    script_sha, script_size = sha256_file(script_path)

    scratch_parent = os.path.realpath(args.scratch_dir) if args.scratch_dir else os.path.realpath(tempfile.gettempdir())
    os.makedirs(scratch_parent, mode=0o700, exist_ok=True)
    scratch_root = os.path.realpath(tempfile.mkdtemp(prefix="okdisk-bench-srv-", dir=scratch_parent))
    os.chmod(scratch_root, 0o700)

    daemons: List[DaemonInstance] = []
    cleaned = {"done": False}
    stop_event = threading.Event()
    stop_reason = {"value": ""}

    def cleanup(check_exit: bool = False) -> None:
        if cleaned["done"]:
            return
        cleaned["done"] = True
        stop_err: Optional[Exception] = None
        for d in daemons:
            try:
                d.stop(check_exit=check_exit)
            except Exception as exc:
                if stop_err is None:
                    stop_err = exc
        if not args.keep_scratch:
            shutil.rmtree(scratch_root, ignore_errors=True)
        else:
            sys.stderr.write(f"[bench-server] scratch directory kept: {scratch_root}\n")
        if stop_err is not None:
            raise stop_err

    atexit.register(cleanup, False)

    def handle_sig(signum: int, _frame: Any) -> None:
        stop_reason["value"] = f"signal:{signum}"
        stop_event.set()

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, handle_sig)

    try:
        # Always seed overwrite slots for up to max(max(concurrencies), 4) so remote clients can run c=1,4
        seed_max_c = max(max(concurrencies), 4)
        fixture_dir = os.path.join(scratch_root, "fixtures")
        spec, seed_files = generate_fixtures(
            fixture_dir=fixture_dir,
            small_kib=args.small_kib,
            large_mib=args.large_mib,
            put_small_kib=args.put_small_kib,
            put_large_mib=args.put_large_mib,
            meta_files=args.meta_files,
            max_concurrency=seed_max_c,
        )

        daemon_a = DaemonInstance(
            label=args.go_label,
            binary=go_bin,
            cli_bin=cli_bin,
            root_dir=os.path.join(scratch_root, "target_a"),
            timeout=args.timeout,
            extra_no_proxy=bind_ip,
        )
        daemon_b = DaemonInstance(
            label=args.native_label,
            binary=native_bin,
            cli_bin=cli_bin,
            root_dir=os.path.join(scratch_root, "target_b"),
            timeout=args.timeout,
            extra_no_proxy=bind_ip,
        )
        daemons.extend([daemon_a, daemon_b])

        # Phase 1: Seed locally on loopback first (zero LAN exposure during seeding/init)
        for d, target_port in ((daemon_a, go_port), (daemon_b, native_port)):
            d.seed_r2_share(spec, seed_files, bench_script_path=(script_path if serve_script else None))
            d.start_and_enable_share(spec)
            d.warm_and_check_range_sidecars_loopback(spec)
            # Phase 2: Rebind to explicit private IP + strict /32 share ACL; close temp loopback share
            d.rebind_share_with_acl(host=bind_ip, port=target_port, allow_cidr=allow_cidr)

        started_at = datetime.datetime.now(datetime.timezone.utc)
        deadline_mono = time.monotonic() + args.server_timeout
        expires_at = started_at + datetime.timedelta(seconds=args.server_timeout)

        info: Dict[str, Any] = {
            "schema_version": SCHEMA_VERSION,
            "mode": "server",
            "pid": os.getpid(),
            "started_utc": started_at.isoformat(),
            "expires_utc": expires_at.isoformat(),
            "server_timeout_s": args.server_timeout,
            "bind_ip": bind_ip,
            "allow_client_cidr": allow_cidr,
            "admin_host": "127.0.0.1",
            "share_name": spec.share_name,
            "seed_max_concurrency": seed_max_c,
            "targets": {
                args.go_label: {
                    "host": daemon_a.share_host,
                    "port": daemon_a.share_port,
                    "admin_port": daemon_a.admin_port,
                    "dir_id": daemon_a.dir_id,
                    "binary": {"path": go_bin, "size": go_size, "sha256": go_sha},
                },
                args.native_label: {
                    "host": daemon_b.share_host,
                    "port": daemon_b.share_port,
                    "admin_port": daemon_b.admin_port,
                    "dir_id": daemon_b.dir_id,
                    "binary": {"path": native_bin, "size": native_size, "sha256": native_sha},
                },
            },
            "cli": {"path": cli_bin, "size": cli_size, "sha256": cli_sha},
            "bench_script": {
                "served": serve_script,
                "url": (
                    f"http://{bind_ip}:{daemon_a.share_port}/{BENCH_SCRIPT_SHARE}/{BENCH_SCRIPT_NAME}"
                    if serve_script
                    else None
                ),
                "size": script_size,
                "sha256": script_sha,
            },
        }

        if args.server_info:
            info_abs = os.path.abspath(args.server_info)
            info_dir = os.path.dirname(info_abs)
            if info_dir:
                os.makedirs(info_dir, exist_ok=True)
            tmp_info = f"{info_abs}.tmp.{os.getpid()}"
            with open(tmp_info, "w", encoding="utf-8") as f:
                f.write(json.dumps(info, indent=2) + "\n")
            os.replace(tmp_info, info_abs)

        if args.json_only:
            sys.stdout.write(json.dumps(info, indent=2) + "\n")
            sys.stdout.flush()
        else:
            lines = [
                "=== OkDisk Split Benchmark Server READY ===",
                f"PID           : {os.getpid()}",
                f"Bind IP       : {bind_ip} (explicit private IPv4; admin loopback-only 127.0.0.1)",
                f"Share ACL     : ONLY {allow_cidr} (rw on {spec.share_name}"
                + (f", ro on {BENCH_SCRIPT_SHARE}" if serve_script else "")
                + ")",
                f"  {args.go_label:10s}: http://{bind_ip}:{daemon_a.share_port}/  (admin=127.0.0.1:{daemon_a.admin_port})",
                f"  {args.native_label:10s}: http://{bind_ip}:{daemon_b.share_port}/  (admin=127.0.0.1:{daemon_b.admin_port})",
                f"Auto-shutdown : {args.server_timeout:.0f}s (expires {expires_at.isoformat()})",
                f"Stop cleanly  : Ctrl+C or `kill -TERM {os.getpid()}`"
                + (f" or touch {args.stop_file}" if args.stop_file else ""),
            ]
            if serve_script:
                lines.extend(
                    [
                        "",
                        "1) Transfer bench.py to Ubuntu & verify SHA-256 out-of-band:",
                        f"   curl -fsS http://{bind_ip}:{daemon_a.share_port}/{BENCH_SCRIPT_SHARE}/{BENCH_SCRIPT_NAME} -o bench.py && \\",
                        f"   printf '{script_sha}  bench.py\\n' | sha256sum -c -",
                    ]
                )
            lines.extend(
                [
                    "",
                    "2) Run remote correctness smoke (--verify-only) from Ubuntu:",
                    f"   python3 -I bench.py --mode client --host {bind_ip} "
                    f"--go-port {daemon_a.share_port} --native-port {daemon_b.share_port} --verify-only",
                    "",
                    "3) Run remote timed benchmark from Ubuntu (<= ~3 min/concurrency on 1GbE):",
                    f"   python3 -I bench.py --mode client --host {bind_ip} "
                    f"--go-port {daemon_a.share_port} --native-port {daemon_b.share_port} "
                    f"--rounds 6 --concurrency 1,4 --large-read-reqs 4 --output okdisk-lan-results.json",
                    "",
                ]
            )
            sys.stdout.write("\n".join(lines) + "\n")
            sys.stdout.flush()

        # Bounded wait loop monitoring daemon liveness, stop signal, stop file, and timeout
        while not stop_event.is_set():
            for d in daemons:
                if d.proc is not None and d.proc.poll() is not None:
                    raise BenchmarkError(
                        f"[{d.label}] daemon exited unexpectedly while serving (rc={d.proc.returncode}):\n"
                        f"{d.tail_stderr()}"
                    )
            if args.stop_file and os.path.exists(args.stop_file):
                stop_reason["value"] = f"stop_file:{args.stop_file}"
                break
            remaining = deadline_mono - time.monotonic()
            if remaining <= 0:
                stop_reason["value"] = "timeout"
                break
            stop_event.wait(timeout=min(0.25, remaining))

        sys.stderr.write(f"[bench-server] shutting down ({stop_reason['value'] or 'stop'})...\n")
        cleanup(check_exit=True)
        sys.stderr.write("[bench-server] clean shutdown complete (daemons stopped, ports closed, scratch removed).\n")
        return 0
    except Exception:
        cleanup(check_exit=False)
        raise


def run_client_mode(
    args: argparse.Namespace,
    concurrencies: List[int],
    selected_ops: List[str],
) -> int:
    remote_host = validate_private_ipv4(args.host, "--host")
    go_port = validate_port_arg(args.go_port, "--go-port", allow_zero=False)
    native_port = validate_port_arg(args.native_port, "--native-port", allow_zero=False)
    if go_port == native_port:
        raise BenchmarkError(f"--go-port and --native-port must be distinct (both {go_port})")

    max_c = max(concurrencies)
    spec, _ = generate_fixtures(
        fixture_dir=None,
        small_kib=args.small_kib,
        large_mib=args.large_mib,
        put_small_kib=args.put_small_kib,
        put_large_mib=args.put_large_mib,
        meta_files=args.meta_files,
        max_concurrency=max_c,
    )

    target_a = TargetEndpoint(label=args.go_label, host=remote_host, port=go_port)
    target_b = TargetEndpoint(label=args.native_label, host=remote_host, port=native_port)

    keepalive = not args.no_keepalive
    run_nonce = generate_run_nonce()

    # Separate, exhaustive correctness verification phase against remote endpoints (fail loudly)
    ver_a = verify_daemon(target_a, spec, timeout=args.timeout, keepalive=keepalive, run_nonce=run_nonce)
    ver_b = verify_daemon(target_b, spec, timeout=args.timeout, keepalive=keepalive, run_nonce=run_nonce)
    cross_checks = cross_check_verifications(ver_a, ver_b)

    op_configs = build_op_configs(spec, args)
    est_mib = estimate_transfer_mib(op_configs, selected_ops, concurrencies, args.rounds, args.warmup_rounds)

    results_by_conc: Dict[str, Dict[str, Any]] = {}
    if not args.verify_only:
        runner = BenchRunner(
            target_a=target_a,
            target_b=target_b,
            spec=spec,
            timeout=args.timeout,
            keepalive=keepalive,
            run_nonce=run_nonce,
        )
        for c in concurrencies:
            c_key = str(c)
            results_by_conc[c_key] = {}
            for op_id in selected_ops:
                op_cfg = op_configs[op_id]
                results_by_conc[c_key][op_id] = runner.benchmark_op(
                    op=op_cfg,
                    concurrency=c,
                    rounds=args.rounds,
                    warmup_rounds=args.warmup_rounds,
                )

    report: Dict[str, Any] = {
        "schema_version": SCHEMA_VERSION,
        "mode": "client_verify_only" if args.verify_only else "client_benchmark",
        "timestamp_utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
        "run_nonce": run_nonce,
        "host": {
            "system": platform.system(),
            "release": platform.release(),
            "version": platform.version(),
            "machine": platform.machine(),
            "cpu_count": os.cpu_count(),
            "python_version": platform.python_version(),
        },
        "remote": {
            "host": remote_host,
            "go_port": go_port,
            "native_port": native_port,
        },
        "config": {
            "run_nonce": run_nonce,
            "go_label": args.go_label,
            "native_label": args.native_label,
            "share_name": spec.share_name,
            "replicas": 2,
            "library_id": spec.library_id,
            "library_role": spec.library_role,
            "keepalive": keepalive,
            "rounds": args.rounds,
            "warmup_rounds": args.warmup_rounds,
            "concurrencies": concurrencies,
            "ops": selected_ops,
            "small_kib": args.small_kib,
            "large_mib": args.large_mib,
            "put_small_kib": args.put_small_kib,
            "put_large_mib": args.put_large_mib,
            "meta_files": args.meta_files,
            "fast_iters": args.fast_iters,
            "write_iters": args.write_iters,
            "large_read_reqs": args.large_read_reqs,
            "large_write_reqs": args.large_write_reqs,
            "large_read_iters": args.large_read_iters,
            "large_write_iters": args.large_write_iters,
            "estimated_transfer_mib_by_concurrency": est_mib,
        },
        "verification": {
            "passed": True,
            "cross_checks": cross_checks,
            "targets": {
                args.go_label: {
                    "checks": ver_a["checks"],
                    "conn_stats": ver_a["conn_stats"],
                },
                args.native_label: {
                    "checks": ver_b["checks"],
                    "conn_stats": ver_b["conn_stats"],
                },
            },
        },
        "results": results_by_conc,
    }
    emit_report(report, args)
    return 0


def main(argv: Optional[Sequence[str]] = None) -> int:
    os.umask(0o077)
    args = parse_args(argv)

    if args.go_label == args.native_label:
        raise BenchmarkError("--go-label and --native-label must be distinct")
    if args.mode != "server":
        if not args.verify_only and args.rounds < 6 and not args.allow_short_rounds:
            raise BenchmarkError("--rounds must be >= 6 for paired alternating benchmarks (pass --allow-short-rounds to override)")
        if args.rounds < 1:
            raise BenchmarkError("--rounds must be >= 1")
        if args.warmup_rounds < 0:
            raise BenchmarkError("--warmup-rounds must be >= 0")
    if args.small_kib < 1 or args.large_mib < 1 or args.put_small_kib < 1 or args.put_large_mib < 1 or args.meta_files < 1:
        raise BenchmarkError("fixture sizes and --meta-files must be >= 1")
    if args.large_read_reqs < 1 or args.large_write_reqs < 1:
        raise BenchmarkError("--large-read-reqs and --large-write-reqs must be >= 1")
    if args.large_read_iters is not None and args.large_read_iters < 1:
        raise BenchmarkError("--large-read-iters must be >= 1")
    if args.large_write_iters is not None and args.large_write_iters < 1:
        raise BenchmarkError("--large-write-iters must be >= 1")

    concurrencies = parse_concurrencies(args.concurrency)
    selected_ops = parse_selected_ops(args.ops)

    if args.mode == "server":
        return run_server_mode(args, concurrencies)
    if args.mode == "client":
        return run_client_mode(args, concurrencies, selected_ops)

    # Default: single-host loopback mode (--mode local)
    go_bin = resolve_executable(args.go_bin, f"--go-bin ({args.go_label})")
    native_bin = resolve_executable(args.native_bin, f"--native-bin ({args.native_label})")
    cli_bin = resolve_executable(args.cli, "--cli (okdiskctl)")

    go_sha, go_size = sha256_file(go_bin)
    native_sha, native_size = sha256_file(native_bin)
    cli_sha, cli_size = sha256_file(cli_bin)

    scratch_parent = os.path.realpath(args.scratch_dir) if args.scratch_dir else os.path.realpath(tempfile.gettempdir())
    os.makedirs(scratch_parent, mode=0o700, exist_ok=True)
    scratch_root = os.path.realpath(tempfile.mkdtemp(prefix="okdisk-bench-", dir=scratch_parent))
    os.chmod(scratch_root, 0o700)

    daemons: List[DaemonInstance] = []
    cleaned = {"done": False}

    def cleanup(check_exit: bool = False) -> None:
        if cleaned["done"]:
            return
        cleaned["done"] = True
        stop_err: Optional[Exception] = None
        for d in daemons:
            try:
                d.stop(check_exit=check_exit)
            except Exception as exc:
                if stop_err is None:
                    stop_err = exc
        if not args.keep_scratch:
            shutil.rmtree(scratch_root, ignore_errors=True)
        else:
            sys.stderr.write(f"[bench] scratch directory kept: {scratch_root}\n")
        if stop_err is not None:
            raise stop_err

    atexit.register(cleanup, False)

    def handle_sig(signum: int, _frame: Any) -> None:
        cleanup(check_exit=False)
        raise SystemExit(128 + signum)

    for sig in (signal.SIGINT, signal.SIGTERM, signal.SIGHUP):
        signal.signal(sig, handle_sig)

    try:
        max_c = max(concurrencies)
        fixture_dir = os.path.join(scratch_root, "fixtures")
        spec, seed_files = generate_fixtures(
            fixture_dir=fixture_dir,
            small_kib=args.small_kib,
            large_mib=args.large_mib,
            put_small_kib=args.put_small_kib,
            put_large_mib=args.put_large_mib,
            meta_files=args.meta_files,
            max_concurrency=max_c,
        )

        daemon_a = DaemonInstance(
            label=args.go_label,
            binary=go_bin,
            cli_bin=cli_bin,
            root_dir=os.path.join(scratch_root, "target_a"),
            timeout=args.timeout,
        )
        daemon_b = DaemonInstance(
            label=args.native_label,
            binary=native_bin,
            cli_bin=cli_bin,
            root_dir=os.path.join(scratch_root, "target_b"),
            timeout=args.timeout,
        )
        daemons.extend([daemon_a, daemon_b])

        for d in daemons:
            d.seed_r2_share(spec, seed_files)
            d.start_and_enable_share(spec)

        keepalive = not args.no_keepalive
        run_nonce = generate_run_nonce()

        # Separate, exhaustive correctness verification phase (fail loudly)
        ver_a = verify_daemon(daemon_a.endpoint(), spec, timeout=args.timeout, keepalive=keepalive, run_nonce=run_nonce)
        ver_b = verify_daemon(daemon_b.endpoint(), spec, timeout=args.timeout, keepalive=keepalive, run_nonce=run_nonce)
        cross_checks = cross_check_verifications(ver_a, ver_b)

        op_configs = build_op_configs(spec, args)
        est_mib = estimate_transfer_mib(op_configs, selected_ops, concurrencies, args.rounds, args.warmup_rounds)

        results_by_conc: Dict[str, Dict[str, Any]] = {}
        if not args.verify_only:
            runner = BenchRunner(
                target_a=daemon_a.endpoint(),
                target_b=daemon_b.endpoint(),
                spec=spec,
                timeout=args.timeout,
                keepalive=keepalive,
                run_nonce=run_nonce,
            )
            for c in concurrencies:
                c_key = str(c)
                results_by_conc[c_key] = {}
                for op_id in selected_ops:
                    op_cfg = op_configs[op_id]
                    results_by_conc[c_key][op_id] = runner.benchmark_op(
                        op=op_cfg,
                        concurrency=c,
                        rounds=args.rounds,
                        warmup_rounds=args.warmup_rounds,
                    )

        # Clean shutdown & verify exit codes + closed ports before emitting success
        cleanup(check_exit=True)

        report: Dict[str, Any] = {
            "schema_version": SCHEMA_VERSION,
            "mode": "verify_only" if args.verify_only else "benchmark",
            "timestamp_utc": datetime.datetime.now(datetime.timezone.utc).isoformat(),
            "run_nonce": run_nonce,
            "host": {
                "system": platform.system(),
                "release": platform.release(),
                "version": platform.version(),
                "machine": platform.machine(),
                "cpu_count": os.cpu_count(),
                "python_version": platform.python_version(),
            },
            "binaries": {
                args.go_label: {"path": go_bin, "size": go_size, "sha256": go_sha},
                args.native_label: {"path": native_bin, "size": native_size, "sha256": native_sha},
                "cli": {"path": cli_bin, "size": cli_size, "sha256": cli_sha},
                "same_daemon_binary": (go_bin == native_bin and go_sha == native_sha),
            },
            "config": {
                "run_nonce": run_nonce,
                "go_label": args.go_label,
                "native_label": args.native_label,
                "share_name": spec.share_name,
                "replicas": 2,
                "library_id": spec.library_id,
                "library_role": spec.library_role,
                "keepalive": keepalive,
                "rounds": args.rounds,
                "warmup_rounds": args.warmup_rounds,
                "concurrencies": concurrencies,
                "ops": selected_ops,
                "small_kib": args.small_kib,
                "large_mib": args.large_mib,
                "put_small_kib": args.put_small_kib,
                "put_large_mib": args.put_large_mib,
                "meta_files": args.meta_files,
                "fast_iters": args.fast_iters,
                "write_iters": args.write_iters,
                "large_read_reqs": args.large_read_reqs,
                "large_write_reqs": args.large_write_reqs,
                "large_read_iters": args.large_read_iters,
                "large_write_iters": args.large_write_iters,
                "estimated_transfer_mib_by_concurrency": est_mib,
            },
            "verification": {
                "passed": True,
                "cross_checks": cross_checks,
                "targets": {
                    args.go_label: {
                        "checks": ver_a["checks"],
                        "conn_stats": ver_a["conn_stats"],
                    },
                    args.native_label: {
                        "checks": ver_b["checks"],
                        "conn_stats": ver_b["conn_stats"],
                    },
                },
            },
            "results": results_by_conc,
        }

        emit_report(report, args)
        return 0
    except Exception:
        cleanup(check_exit=False)
        raise


if __name__ == "__main__":
    try:
        sys.exit(main())
    except BenchmarkError as exc:
        sys.stderr.write(f"ERROR: {exc}\n")
        sys.exit(1)
