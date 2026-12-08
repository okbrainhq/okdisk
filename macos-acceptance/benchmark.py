"""Controlled read workloads against packaged browser HTTP or a newly attached volume.

The native worker uses the same workload and verification code without timing process startup.
This is not a browser-rendering, media-decoding, or Finder benchmark.
"""

from contextlib import closing, contextmanager
import hashlib
import http.client
import json
import os
from pathlib import Path
import re
import stat
import sys
import time
from urllib.parse import quote

MEDIA_SIZE = 8 * 1024 * 1024 + 17
CHUNK = 256 * 1024
PROBE = 64 * 1024
MTIME = 1_600_123_456 * 10**9
LIST = "listing"
RANGE = "range source/media.bin"
STREAM = "stream source/media.bin"
DIRS = (LIST, f"{LIST}/subfolder", "range source", "stream source")
ATTRS = {f"entry {i:02d}.bin": ("file", 19 * i, 0o640, MTIME + i * 10**9) for i in range(16)}
ATTRS["subfolder"] = ("folder", None, 0o750, MTIME)
ACCESS = re.compile(rb'"([A-Z]+) (/v1(?:[/?][^ ]*)?) HTTP/\d+\.\d+" (\d{3}) (\d+|-)(?=\s|$)')


def require(test, why):
    if not test:
        raise RuntimeError(why)


def payload(trial, name, size):
    return hashlib.shake_256(f"OKDisk packaged benchmark {trial}/{name}".encode()).digest(size)


def seed(upstream, base, parent, trial):
    def mkdir(path, attrs=None):
        body = {"path": path}
        if attrs:
            body["attrs"] = attrs
        upstream.json("POST", f"{base}/folders", body=body, status=201)

    def put(name, data, mode, mtime):
        digest = hashlib.sha256(data).hexdigest()
        upstream.json("PUT", f"{base}/files/{quote(parent + '/' + name, safe='/')}", status=201, body=data,
                      headers={"Content-Type": "application/octet-stream", "If-None-Match": "*",
                               "X-Content-SHA256": digest, "X-OKDisk-Attrs": f"{mode}:-1:{mtime}"})
        return digest

    mkdir(parent)
    for name in DIRS:
        attrs = f"{ATTRS['subfolder'][2]}:-1:{MTIME}" if name == f"{LIST}/subfolder" else None
        mkdir(f"{parent}/{name}", attrs)
    for name, (kind, size, mode, mtime) in ATTRS.items():
        if kind == "file":
            put(f"{LIST}/{name}", payload(trial, name, size), mode, mtime)
    data = payload(trial, RANGE, MEDIA_SIZE)
    put(RANGE, data, 0o640, MTIME)
    return {"range_file": hashlib.sha256(data).hexdigest(),
            "head": hashlib.sha256(data[:PROBE]).hexdigest(), "tail": hashlib.sha256(data[-PROBE:]).hexdigest(),
            "stream": put(STREAM, payload(trial, STREAM, MEDIA_SIZE), 0o640, MTIME)}


class BrowserHTTP:
    """Issue the browser's same-origin requests through the real packaged client."""
    name = "browser_http"

    def __init__(self, endpoint, base, parent):
        self.endpoint, self.base, self.parent = endpoint, base, parent
        self.requests = 0
        self.body_bytes = 0
        self.range_codes = []
        self.range_file_digest = None

    @contextmanager
    def get(self, route, code, headers=None):
        # Listener ownership is checked outside the timed workload. Never send
        # another request after detecting owner exit; no redirect or ambient proxy.
        ep = self.endpoint
        require(ep.owner.process.poll() is None and ep.upstream.owner.process.poll() is None,
                "packaged listener exited during benchmark")
        conn = http.client.HTTPConnection("127.0.0.1", ep.port, timeout=20)
        try:
            self.requests += 1
            conn.request("GET", route, headers={"Cache-Control": "no-store", **(headers or {})})
            resp = conn.getresponse()
            codes = (code,) if isinstance(code, int) else code
            require(resp.status in codes, f"{route}: expected HTTP {codes}, got {resp.status}")
            yield resp
        finally:
            conn.close()

    def files(self, name):
        return f"{self.base}/files/{quote(self.parent + '/' + name, safe='/')}"

    def listing(self):
        folder = f"{self.parent}/{LIST}"
        with self.get(f"{self.base}/browse?path={quote(folder, safe='')}", 200) as response:
            require(response.headers.get_content_type() == "application/json", "expected JSON browse")
            body = response.read(1024 * 1024 + 1)
            self.body_bytes += len(body)
            require(len(body) <= 1024 * 1024, "unexpectedly large browse body")
        doc = json.loads(body)
        require(doc["dir"] == self.base.rsplit("/", 1)[1] and doc["path"] == folder, "wrong browse selection")
        entries = {}
        for e in doc["entries"]:
            name, kind, attrs = e["name"], e["kind"], e["attrs"]
            require(name not in entries and e["path"] == f"{folder}/{name}", "invalid browse entry")
            modified = attrs["mtime"]
            entries[name] = (kind, e["size"] if kind == "file" else None, attrs["mode"],
                             modified["seconds"] * 10**9 + modified["nanoseconds"])
        return entries, len(body)

    def ranges(self):
        self.range_codes = []
        for offset in (0, MEDIA_SIZE - PROBE):
            last = offset + PROBE - 1
            with self.get(self.files(RANGE), (206, 200), {"Range": f"bytes={offset}-{last}"}) as response:
                self.range_codes.append(response.status)
                if response.status == 206:
                    require(response.getheader("Content-Range") == f"bytes {offset}-{last}/{MEDIA_SIZE}" and
                            response.getheader("Content-Length") == str(PROBE), "bad byte-range response")
                    data = response.read(PROBE)
                    self.body_bytes += len(data)
                    yield data
                else:
                    # Current packaged browser proxy drops Range. Observe the real
                    # full response to the same request, not an out-of-band ranged GET.
                    require(response.getheader("Content-Range") is None and
                            response.getheader("Content-Length") == str(MEDIA_SIZE), "bad full-file range response")
                    full = response.read(MEDIA_SIZE)
                    self.body_bytes += len(full)
                    require(len(full) == MEDIA_SIZE and hashlib.sha256(full).hexdigest() == self.range_file_digest,
                            "wrong bytes in full-file response to Range")
                    yield full[offset:last + 1]

    @contextmanager
    def stream(self):
        with self.get(self.files(STREAM), 200) as response:
            require(response.getheader("Content-Length") == str(MEDIA_SIZE), "bad stream length header")
            yield response


class VolumeFS:
    name = "okdisk_fskit"
    requests = None

    def listing(self):
        entries = {}
        with os.scandir(LIST) as listing:
            for entry in listing:
                info = entry.stat(follow_symlinks=False)
                kind = "folder" if stat.S_ISDIR(info.st_mode) else "file" if stat.S_ISREG(info.st_mode) else "other"
                entries[entry.name] = (kind, info.st_size if kind == "file" else None,
                                       stat.S_IMODE(info.st_mode), info.st_mtime_ns)
        return entries, None  # These are kernel metadata results, not HTTP response bytes.

    def ranges(self):
        with open(RANGE, "rb", buffering=0) as handle:
            for offset in (0, MEDIA_SIZE - PROBE):
                yield os.pread(handle.fileno(), PROBE, offset)

    def stream(self):
        return open(STREAM, "rb", buffering=0)


def summarize_access(data):
    # The packaged server currently logs status with '-' in the size column.
    # Do not manufacture bytes from requested ranges or treat unavailable as zero.
    counts, advertised = {}, 0
    all_sizes = True
    for method, route, status, size in ACCESS.findall(data):
        path = route.partition(b"?")[0]
        kind = ("browse" if path.endswith(b"/browse") else "file" if b"/files/" in path else "other")
        key = f"{method.decode()} {kind} {status.decode()}"
        counts[key] = counts.get(key, 0) + 1
        if size == b"-":
            all_sizes = False
        else:
            advertised += int(size)
    total = sum(counts.values())
    return {"upstream_logged_requests": total, "upstream_by_route_status": counts,
            "upstream_reported_response_bytes": advertised if total and all_sizes else None}


def ms(seconds):
    return round(seconds * 1000, 3)


def measure(arm, expected, log):
    """Each phase has an adjacent first and repeat sample on its own untouched target."""
    rows = []
    is_http = arm.name == "browser_http"
    if is_http:
        arm.range_file_digest = expected["range_file"]
    with log.open("rb") as access_log:
        access_log.seek(0, os.SEEK_END)
        for phase in ("list_attrs", "header_tail", "sequential"):
            for cache in ("first", "repeat"):
                requests = arm.requests
                body_before = arm.body_bytes if is_http else None
                detail = {}
                started = time.perf_counter()
                if phase == "list_attrs":
                    entries, size = arm.listing()
                    finished = time.perf_counter()
                    require(entries == ATTRS, f"{arm.name}: incorrect listing attributes: {entries!r}")
                    detail["entries"] = len(entries)
                elif phase == "header_tail":
                    with closing(arm.ranges()) as ranges:
                        head = next(ranges)
                        head_finished = time.perf_counter()
                        tail = next(ranges)
                    finished = time.perf_counter()
                    detail.update(header_ms=ms(head_finished - started), tail_ms=ms(finished - head_finished))
                    size = len(head) + len(tail)
                    require(len(head) == len(tail) == PROBE and
                            hashlib.sha256(head).hexdigest() == expected["head"] and
                            hashlib.sha256(tail).hexdigest() == expected["tail"], "wrong header/tail bytes")
                else:
                    digest, size = hashlib.sha256(), 0
                    with arm.stream() as src:
                        while chunk := src.read(CHUNK):
                            if not size:
                                detail["first_chunk_ms"] = ms(time.perf_counter() - started)
                            size += len(chunk)
                            require(size <= MEDIA_SIZE, "stream exceeded fixture size")
                            digest.update(chunk)
                    finished = time.perf_counter()
                    require(size == MEDIA_SIZE and digest.hexdigest() == expected["stream"], "wrong stream bytes")
                    if is_http:
                        arm.body_bytes += size
                observed = summarize_access(access_log.read())
                if is_http:
                    if phase == "header_tail":
                        codes = arm.range_codes
                        require(codes in ([200, 200], [206, 206]), f"inconsistent Range support: {codes}")
                        key, count = f"GET file {codes[0]}", 2
                        detail["range_delivery"] = "partial_206" if codes[0] == 206 else "full_200_per_range"
                    else:
                        key, count = ("GET browse 200", 1) if phase == "list_attrs" else ("GET file 200", 1)
                    require(observed["upstream_by_route_status"] == {key: count},
                            f"unexpected packaged upstream access log during {phase}: {observed}")
                    detail["local_http_body_bytes"] = arm.body_bytes - body_before
                rows.append({"arm": arm.name, "phase": phase, "sample": cache, "elapsed_ms": ms(finished - started),
                             "application_body_bytes": size, "local_http_requests": None if requests is None else
                             arm.requests - requests, **detail, **observed})
    return rows


def volume_worker(point, expectation, log):
    # Pin the mounted root before doing anything relative. A bare underlying slot
    # must never be measured if the volume vanished since the parent observed it.
    fd = os.open(point, os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW)
    try:
        require(os.fstat(fd).st_dev != point.parent.stat().st_dev, f"not a distinct mounted filesystem: {point}")
        os.fchdir(fd)
    finally:
        os.close(fd)
    return measure(VolumeFS(), json.loads(expectation.read_text()), log)


if __name__ == "__main__":
    print(json.dumps(volume_worker(*(Path(arg) for arg in sys.argv[1:]))))
