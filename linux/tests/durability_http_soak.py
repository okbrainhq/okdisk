#!/usr/bin/env python3
"""Sustained end-to-end durability soak: real okdiskd (loopback HTTP) + real okdiskctl.

What it does (see linux/testing/HTTP-SOAK.md for the full description and results):

  * Each *epoch* creates fresh synthetic stores A/B/C, a core STATE and a service dir
    inside one run directory, starts the real daemon (linux/service/okdiskd.py) on
    127.0.0.1 with the real C CLI, and drives it only through its admin API and the
    user API (bearer token).
  * N worker threads run a seeded, deterministic per-worker operation stream:
    creates, overwrites (incl. identical and duplicate content), deletes, re-creates,
    downloads, downloads of deleted paths and listings, with sizes from 0 bytes to
    2.5 MiB plus block/chunk boundaries. Each worker owns a disjoint path pool, so the
    expected state of every path is exact even under concurrency.
  * An external, fsynced, append-only JSONL journal (outside every store/STATE) records
    every intent and every acknowledged outcome using client-computed SHA-256. The
    oracle used for all final comparisons is *replayed from that journal*.
  * Chaos at scheduled points: graceful daemon restart, SIGKILL of the daemon only
    (orphaned CLI children drain), SIGKILL of the whole process group (CLI killed
    mid-operation -> possible in-doubt -> repair), replica absence (a store directory
    renamed away while load continues: writes to its dirs must be refused, reads must
    still verify), and cleanup plan/apply + check jobs concurrently with load.
  * A full verification sweep (every live file downloaded and hashed, every tombstone
    must be 404, listings exactly equal) follows every restart/absence event.
  * Epoch end: sweep + check, then partial DB-less rebuilds from every 2-store subset
    (dirs missing a member must never be reported ``ok``), then the live STATE is moved
    aside and a full DB-less rebuild from A/B/C alone is compared row-by-row (sqlite,
    read-only) against the journal oracle, promoted into an empty STATE, served by a
    fresh daemon, and every file / tombstone is verified again over HTTP.
  * Epochs rotate on a time or disk threshold; the run continues until the measured
    workload-active time (monotonic union of in-flight worker requests) reaches
    ``--duration``.

Any integrity mismatch stops the run immediately, preserves the epoch directory, the
journal and a failure.json (seed, epoch, op), and exits 1. Exit 0 means all gates passed.

Example (repository root):
  make -f linux/core.mk core
  python3 -I linux/tests/durability_http_soak.py --duration 1800 --seed 20261206
"""

from __future__ import annotations

import argparse
import collections
import hashlib
import http.client
import json
import os
import random
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import traceback
import urllib.parse

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
DAEMON = os.path.join(ROOT, "linux", "service", "okdiskd.py")
MiB = 1 << 20

# size buckets: (weight, lo, hi)  -- inclusive
SIZE_BUCKETS = [(20, 0, 256), (40, 257, 16 << 10), (25, (16 << 10) + 1, 128 << 10),
                (12, (128 << 10) + 1, 1 << 20), (3, (1 << 20) + 1, (5 << 20) // 2)]
BOUNDARY_SIZES = [0, 1, 4095, 4096, 4097, 65535, 65536, 65537, MiB - 1, MiB, MiB + 1]
TRANSIENT = {"locked", "busy", "timeout", "in_doubt", "replica_stale", "listener_reconfigured",
             "insufficient_storage"}


class SeriousFailure(Exception):
    """An integrity gate failed (data mismatch, resurrection, lost write, bad rebuild...)."""

    def __init__(self, message, **detail):
        super().__init__(message)
        self.detail = detail


class NotSent(Exception):
    """The request never reached the server (connect failed)."""


class Uncertain(Exception):
    """The request may have been processed but no response arrived."""


def now_s():
    return time.monotonic()


def pct(values, p):
    if not values:
        return None
    s = sorted(values)
    return s[min(len(s) - 1, int(round(p / 100.0 * (len(s) - 1))))]


def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def tree_bytes(path):
    """Allocated bytes (st_blocks) under path, without following symlinks."""
    total = 0
    stack = [path]
    while stack:
        p = stack.pop()
        try:
            with os.scandir(p) as it:
                for e in it:
                    try:
                        st = e.stat(follow_symlinks=False)
                    except OSError:
                        continue
                    total += st.st_blocks * 512
                    if e.is_dir(follow_symlinks=False):
                        stack.append(e.path)
        except OSError:
            pass
    return total


def payload_for(cseed, size):
    return random.Random(cseed).randbytes(size)


# ---------------------------------------------------------------- metrics
class ActiveClock:
    """Monotonic union of intervals during which >=1 request is in flight."""

    def __init__(self):
        self._lock = threading.Lock()
        self._n = 0
        self._since = 0.0
        self.total = 0.0

    def enter(self):
        with self._lock:
            if self._n == 0:
                self._since = now_s()
            self._n += 1

    def exit(self):
        with self._lock:
            self._n -= 1
            if self._n == 0:
                self.total += now_s() - self._since

    def value(self):
        with self._lock:
            return self.total + (now_s() - self._since if self._n else 0.0)


class Metrics:
    def __init__(self):
        self.lock = threading.Lock()
        self.ops = collections.Counter()          # "put:ok", "get:503:replica_unavailable", ...
        self.lat = collections.defaultdict(list)  # op -> latencies (bounded reservoir)
        self.bytes_up = 0
        self.bytes_down = 0
        self.events = collections.Counter()
        self.errors = collections.Counter()       # non-integrity, transient/expected-refusal codes
        self.anomalies = []                       # unexpected but non-integrity observations
        self.rng = random.Random(1)

    def op(self, name, outcome, latency=None, up=0, down=0):
        with self.lock:
            self.ops[f"{name}:{outcome}"] += 1
            self.bytes_up += up
            self.bytes_down += down
            if latency is not None:
                lst = self.lat[name]
                if len(lst) < 20000:
                    lst.append(latency)
                else:
                    lst[self.rng.randrange(20000)] = latency

    def err(self, code):
        with self.lock:
            self.errors[code] += 1

    def event(self, name, n=1):
        with self.lock:
            self.events[name] += n

    def anomaly(self, text):
        with self.lock:
            if len(self.anomalies) < 200:
                self.anomalies.append(text)


# ---------------------------------------------------------------- journal / oracle
class Journal:
    """Append-only JSONL, flushed + fsynced per record; lives outside stores and STATE."""

    def __init__(self, path):
        self.path = path
        self.lock = threading.Lock()
        self.fh = open(path, "ab", buffering=0)
        self.records = 0

    def append(self, rec):
        line = (json.dumps(rec, sort_keys=True, separators=(",", ":")) + "\n").encode()
        with self.lock:
            self.fh.write(line)
            os.fsync(self.fh.fileno())
            self.records += 1

    def close(self):
        with self.lock:
            self.fh.close()


class Oracle:
    """Expected state, built only from client-side data (sha computed by the client)."""

    def __init__(self):
        self.dirs = {}    # dir_id -> {"name","replicas","stores","mutations"}
        self.paths = {}   # (dir_id, path) -> {"live","sha","size","cseed","gen"}
        self.max_gen = collections.Counter()

    def add_dir(self, d, name, replicas, stores):
        self.dirs[d] = {"name": name, "replicas": replicas, "stores": list(stores), "mutations": 0}

    def expected_gen(self, d):
        return 1 + self.dirs[d]["mutations"]

    def apply(self, rec):
        t = rec["t"]
        if t == "dir":
            self.add_dir(rec["dir"], rec["name"], rec["replicas"], rec["stores"])
            return
        if t != "ack" or rec.get("dup"):
            return
        key = (rec["dir"], rec["path"])
        self.dirs[rec["dir"]]["mutations"] += 1
        gen = rec.get("gen")
        if gen is not None:
            self.max_gen[rec["dir"]] = max(self.max_gen[rec["dir"]], gen)
        if rec["op"] == "put":
            self.paths[key] = {"live": True, "sha": rec["sha"], "size": rec["size"],
                               "cseed": rec["cseed"], "gen": gen}
        else:
            self.paths[key] = {"live": False, "sha": None, "size": None, "cseed": None, "gen": gen}

    def snapshot(self):
        return json.dumps({"dirs": self.dirs, "paths": {f"{k[0]}|{k[1]}": v for k, v in self.paths.items()}},
                          sort_keys=True)

    @classmethod
    def replay(cls, path, epoch):
        o = cls()
        with open(path, "rb") as fh:
            for line in fh:
                rec = json.loads(line)
                if rec.get("epoch") == epoch:
                    o.apply(rec)
        return o


# ---------------------------------------------------------------- HTTP
def http_req(port, method, path, body=None, headers=None, timeout=300.0):
    """Fresh connection per request. Returns (status, bytes, headers-dict)."""
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        try:
            conn.connect()
        except OSError as exc:
            raise NotSent(str(exc))
        try:
            conn.request(method, path, body=body, headers=headers or {})
            resp = conn.getresponse()
            data = resp.read()
            return resp.status, data, {k.lower(): v for k, v in resp.getheaders()}
        except (OSError, http.client.HTTPException) as exc:
            raise Uncertain(f"{type(exc).__name__}: {exc}")
    finally:
        conn.close()


def jl(data):
    try:
        return json.loads(data)
    except ValueError:
        return {"raw": data[:200].decode("utf-8", "replace")}


class Daemon:
    def __init__(self, cli, state, service_dir, log_path, args):
        self.cli, self.state, self.service_dir, self.log_path = cli, state, service_dir, log_path
        self.args = args
        self.admin_port = free_port()
        self.proc = None
        self.cookie = None
        self.csrf = None
        self.alock = threading.Lock()

    def start(self, timeout=30):
        log = open(self.log_path, "ab")
        argv = [sys.executable, "-I", DAEMON, "--state", self.state, "--service-dir", self.service_dir,
                "--cli", self.cli, "--admin-port", str(self.admin_port),
                "--max-transfers", str(self.args.workers * 2 + 4),
                "--max-temp-bytes", str(self.args.max_upload * (self.args.workers + 2)),
                "--disk-reserve", str(64 * MiB), "--cli-timeout", "300", "--log-level", "WARNING"]
        self.proc = subprocess.Popen(argv, stdin=subprocess.DEVNULL, stdout=log, stderr=log,
                                     start_new_session=True, cwd=ROOT)
        log.close()
        deadline = now_s() + timeout
        while now_s() < deadline:
            if self.proc.poll() is not None:
                raise RuntimeError(f"daemon exited at startup with {self.proc.returncode}; see {self.log_path}")
            try:
                st, _, _ = http_req(self.admin_port, "GET", "/", timeout=5)
                if st == 200:
                    break
            except (NotSent, Uncertain):
                pass
            time.sleep(0.1)
        else:
            raise RuntimeError("daemon did not become ready")
        self.login()

    def login(self):
        with open(os.path.join(self.service_dir, "admin.token")) as fh:
            token = fh.read().strip()
        st, data, hdr = http_req(self.admin_port, "POST", "/api/login", json.dumps({"token": token}).encode(),
                                 {"Content-Type": "application/json", "Host": f"127.0.0.1:{self.admin_port}"})
        if st != 200:
            raise RuntimeError(f"admin login failed: {st} {data[:200]!r}")
        self.cookie = hdr["set-cookie"].split(";")[0]
        self.csrf = jl(data)["csrf"]

    def admin(self, method, path, body=None, timeout=300):
        h = {"Cookie": self.cookie, "Host": f"127.0.0.1:{self.admin_port}"}
        data = None
        if method != "GET":
            h["X-CSRF-Token"] = self.csrf
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
        st, raw, _ = http_req(self.admin_port, method, path, data, h, timeout=timeout)
        return st, jl(raw)

    def job(self, path, body=None, timeout=900):
        """Submit an admin maintenance job and wait for it (one job at a time). The lock wait,
        every admin request (as its socket timeout) and every retry sleep share one deadline."""
        deadline = now_s() + timeout

        def left():
            return deadline - now_s()
        if not self.alock.acquire(timeout=max(0.0, timeout)):
            raise RuntimeError(f"job {path} timed out waiting for the admin lock")
        try:
            while True:
                if left() <= 0:
                    raise RuntimeError(f"job submit {path} timed out")
                st, obj = self.admin("POST", path, body or {}, timeout=min(300, left()))
                if st == 202:
                    break
                if st == 409 and obj.get("error") == "busy":
                    time.sleep(max(0.0, min(0.2, left())))
                    continue
                raise RuntimeError(f"job submit {path} failed: {st} {obj}")
            jid = obj["id"]
            while left() > 0:
                st, job = self.admin("GET", f"/api/jobs/{jid}", timeout=min(300, left()))
                if st == 200 and job["state"] != "running":
                    return job
                time.sleep(max(0.0, min(0.1, left())))
        finally:
            self.alock.release()
        raise RuntimeError(f"job {path} timed out")

    def stop(self, timeout=60):
        if self.proc is None:
            return None
        if self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            try:
                self.proc.wait(timeout=timeout)
            except subprocess.TimeoutExpired:
                os.killpg(self.proc.pid, signal.SIGKILL)
                self.proc.wait(timeout=30)
                rc = "killed_after_timeout"
                self.proc = None
                return rc
        rc = self.proc.returncode
        self.proc = None
        return rc

    def kill(self, group):
        if group:
            os.killpg(self.proc.pid, signal.SIGKILL)
        else:
            self.proc.kill()
        self.proc.wait(timeout=30)
        self.proc = None


def orphan_cli_pids(state):
    needle = state.encode()
    out = []
    for name in os.listdir("/proc"):
        if not name.isdigit():
            continue
        try:
            with open(f"/proc/{name}/cmdline", "rb") as fh:
                cmd = fh.read()
        except OSError:
            continue
        if b"okdiskctl" in cmd and needle in cmd:
            out.append(int(name))
    return out


def run_cli(cli, *args, state=None, check=True):
    argv = [cli] + (["--state", state] if state else []) + list(args)
    r = subprocess.run(argv, stdin=subprocess.DEVNULL, capture_output=True, timeout=900,
                       env={"PATH": "/usr/bin:/bin", "LC_ALL": "C.UTF-8"})
    try:
        obj = json.loads(r.stdout.decode().strip().splitlines()[-1])
    except (ValueError, IndexError):
        obj = {"ok": False, "error": "bad_output", "stdout": r.stdout[-500:].decode("utf-8", "replace"),
               "stderr": r.stderr[-500:].decode("utf-8", "replace")}
    if check and (r.returncode != 0 or not obj.get("ok")):
        raise RuntimeError(f"okdiskctl {args[0]} failed rc={r.returncode}: {obj}")
    return r.returncode, obj


class TokenBucket:
    def __init__(self, rate, burst):
        self.rate, self.burst = float(rate), float(burst)
        self.tokens = float(burst)
        self.t = now_s()
        self.lock = threading.Lock()

    def try_take(self, n):
        n = min(float(n), self.burst)
        with self.lock:
            t = now_s()
            self.tokens = min(self.burst, self.tokens + (t - self.t) * self.rate)
            self.t = t
            if self.tokens >= n:
                self.tokens -= n
                return True
            return False

    def take(self, n, stop):
        """Blocks (pacing) until n tokens are available. Returns seconds slept."""
        slept = 0.0
        n = min(float(n), self.burst)
        while not stop.is_set():
            with self.lock:
                t = now_s()
                self.tokens = min(self.burst, self.tokens + (t - self.t) * self.rate)
                self.t = t
                if self.tokens >= n:
                    self.tokens -= n
                    return slept
                wait = (n - self.tokens) / self.rate
            wait = min(wait, 0.25)
            time.sleep(wait)
            slept += wait
        return slept


# ---------------------------------------------------------------- epoch
class Epoch:
    DIR_LAYOUT = [("r1-a", 1), ("r1-b", 1), ("r2-a", 2), ("r2-b", 2), ("r2-c", 2), ("r3", 3)]

    def __init__(self, run, index):
        self.run = run
        self.args = run.args
        self.index = index
        self.seed = f"{run.args.seed}:e{index}"
        self.root = os.path.join(run.root, f"epoch-{index:03d}")
        self.stores = {n: os.path.join(self.root, n) for n in "ABC"}
        self.store_ids = {}
        self.state = os.path.join(self.root, "state")
        self.service_dir = os.path.join(self.root, "service")
        self.oracle = Oracle()
        self.olock = threading.Lock()
        self.absent = None          # store id currently absent
        self.cv = threading.Condition()
        self.paused = False
        self.busy = 0
        self.uport = None
        self.utoken = None
        self.daemon = None
        self.daemon_up = threading.Event()
        self.stop_workers = threading.Event()
        self.repair_lock = threading.Lock()
        self.load_start_active = 0.0
        self.last_cleanup = now_s()
        self.janitor_runs = 0

    # -- oracle helpers
    def record(self, rec):
        rec["epoch"] = self.index
        self.run.journal.append(rec)
        if rec["t"] in ("dir", "ack"):
            with self.olock:
                self.oracle.apply(rec)

    # -- worker gate
    def enter_op(self):
        with self.cv:
            while self.paused and not self.stop_workers.is_set():
                self.cv.wait(0.5)
            self.busy += 1

    def exit_op(self):
        with self.cv:
            self.busy -= 1
            self.cv.notify_all()

    def pause(self, timeout=900):
        deadline = now_s() + timeout
        with self.cv:
            self.paused = True
            while self.busy:
                if now_s() > deadline:
                    raise SeriousFailure("workers did not quiesce (hung request?)", busy=self.busy)
                self.cv.wait(0.5)

    def resume(self):
        with self.cv:
            self.paused = False
            self.cv.notify_all()

    # -- user API
    def uheaders(self, extra=None):
        h = {"Authorization": f"Bearer {self.utoken}", "Host": f"127.0.0.1:{self.uport}"}
        h.update(extra or {})
        return h

    def upath(self, d, p=None):
        if p is None:
            return f"/v1/dirs/{d}/files"
        return f"/v1/dirs/{d}/files/" + urllib.parse.quote(p, safe="/")

    def ureq(self, method, d, p=None, body=None, extra=None, retry_notsent=True):
        """User API call; retries while the daemon is down (request never sent)."""
        deadline = now_s() + 600
        while True:
            try:
                return http_req(self.uport, method, self.upath(d, p), body, self.uheaders(extra))
            except NotSent:
                if not retry_notsent or now_s() > deadline or self.run.failed.is_set():
                    raise
                self.daemon_up.wait(1.0)
                time.sleep(0.05)

    def repair(self, d, timeout=None):
        """timeout=None: unchanged unbounded-lock behaviour. With a timeout, the lock wait and
        the job are bounded by it; expiry raises TimeoutError."""
        if timeout is None:
            with self.repair_lock:
                job = self.daemon.job("/api/repair", {"dir": d})
        else:
            t_end = now_s() + timeout
            if not self.repair_lock.acquire(timeout=max(0.0, timeout)):
                raise TimeoutError(f"repair {d}: lock wait exceeded {timeout:.1f}s")
            try:
                try:
                    job = self.daemon.job("/api/repair", {"dir": d}, timeout=max(0.0, t_end - now_s()))
                except RuntimeError as exc:
                    if "timed out" in str(exc):
                        raise TimeoutError(f"repair {d}: {exc}")
                    raise
                except (Uncertain, NotSent) as exc:
                    if now_s() >= t_end:     # admin request cut off by the remaining budget
                        raise TimeoutError(f"repair {d}: {exc}")
                    raise
            finally:
                self.repair_lock.release()
        self.run.metrics.event("repair_jobs")
        if job["state"] != "succeeded":
            self.run.metrics.anomaly(f"repair {d} failed: {job.get('error')}")
        return job

    # -- setup
    def setup(self):
        os.makedirs(self.root)
        for p in self.stores.values():
            os.makedirs(p)
        self.daemon = Daemon(self.run.cli, self.state, self.service_dir, os.path.join(self.root, "okdiskd.log"),
                             self.args)
        self.daemon.start()
        self.daemon_up.set()
        for n, p in self.stores.items():
            st, obj = self.daemon.admin("POST", "/api/stores", {"path": p})
            if st != 200:
                raise RuntimeError(f"register {n}: {st} {obj}")
            self.store_ids[n] = obj["id"]
        self.uport = free_port()
        st, obj = self.daemon.admin("PUT", "/api/listener", {"enabled": True, "host": "127.0.0.1",
                                                             "port": self.uport,
                                                             "max_upload_bytes": self.args.max_upload})
        if st != 200 or not obj["status"]["running"]:
            raise RuntimeError(f"listener: {st} {obj}")
        st, obj = self.daemon.admin("POST", "/api/tokens", {"name": f"soak-e{self.index}"})
        if st != 201:
            raise RuntimeError(f"token: {st} {obj}")
        self.utoken = obj["token"]
        self.record({"t": "epoch", "seed": self.seed, "stores": self.store_ids})
        for name, r in self.DIR_LAYOUT:
            st, data, _ = http_req(self.uport, "POST", "/v1/dirs",
                                   json.dumps({"name": f"e{self.index}-{name}", "replicas": r}).encode(),
                                   self.uheaders({"Content-Type": "application/json"}))
            obj = jl(data)
            if st != 201 or obj.get("generation") != 1 or len(obj.get("stores", [])) != r:
                raise RuntimeError(f"mkdir {name}: {st} {obj}")
            self.record({"t": "dir", "dir": obj["id"], "name": obj["name"], "replicas": r,
                         "stores": obj["stores"]})

    def members_absent(self, d):
        a = self.absent
        if a is None:
            return 0, len(self.oracle.dirs[d]["stores"])
        st = self.oracle.dirs[d]["stores"]
        return sum(1 for s in st if s == a), len(st)

    # -- verification sweep: every live file, every tombstone, every listing
    def sweep(self, label, port=None, token=None, strict_gen=True):
        oracle = self.oracle
        port = port or self.uport
        token = token or self.utoken
        h = {"Authorization": f"Bearer {token}", "Host": f"127.0.0.1:{port}"}
        t0 = now_s()
        nlive = ndead = nbytes = 0
        with self.olock:
            items = sorted(oracle.paths.items())
            dirs = sorted(oracle.dirs)
        for d in dirs:
            st, data, _ = http_req(port, "GET", self.upath(d), None, h)
            if st != 200:
                raise SeriousFailure(f"[{label}] list {d} -> {st}", body=jl(data))
            got = {f["path"]: (f["sha256"], f["size"]) for f in jl(data)["files"]}
            want = {p: (v["sha"], v["size"]) for (dd, p), v in items if dd == d and v["live"]}
            if got != want:
                extra = sorted(set(got) - set(want))[:10]
                missing = sorted(set(want) - set(got))[:10]
                diff = sorted(p for p in set(got) & set(want) if got[p] != want[p])[:10]
                raise SeriousFailure(f"[{label}] listing mismatch in {d}", extra=extra, missing=missing, differ=diff)
        for (d, p), v in items:
            st, data, hdr = http_req(port, "GET", self.upath(d, p), None, h)
            if v["live"]:
                sha = hashlib.sha256(data).hexdigest()
                if st != 200 or sha != v["sha"] or len(data) != v["size"]:
                    raise SeriousFailure(f"[{label}] live file mismatch", dir=d, path=p, status=st,
                                         want_sha=v["sha"], got_sha=sha, want_size=v["size"], got_size=len(data),
                                         body=data[:300].decode("utf-8", "replace") if st != 200 else None)
                if hdr.get("x-content-sha256") != v["sha"]:
                    raise SeriousFailure(f"[{label}] header sha mismatch", dir=d, path=p)
                if strict_gen and v["gen"] is not None and int(hdr.get("x-okdisk-generation", -1)) != v["gen"]:
                    raise SeriousFailure(f"[{label}] generation mismatch", dir=d, path=p, want=v["gen"],
                                         got=hdr.get("x-okdisk-generation"))
                nlive += 1
                nbytes += len(data)
            else:
                if st != 404:
                    raise SeriousFailure(f"[{label}] tombstone not 404 (resurrection?)", dir=d, path=p, status=st,
                                         body=data[:300].decode("utf-8", "replace"))
                ndead += 1
        dt = now_s() - t0
        self.run.metrics.event("sweeps")
        self.run.metrics.event("sweep_files_verified", nlive)
        self.run.metrics.event("sweep_tombstones_verified", ndead)
        self.run.log(f"  sweep[{label}] ok: {nlive} live files ({nbytes / MiB:.1f} MiB) + {ndead} tombstones "
                     f"+ {len(dirs)} listings in {dt:.1f}s")
        return nlive, ndead

    def check_job(self, label):
        job = self.daemon.job("/api/check")
        self.run.metrics.event("check_jobs")
        if job["state"] != "succeeded" or not job["result"].get("healthy"):
            raise SeriousFailure(f"[{label}] check not healthy", job=job)

    # -- chaos events
    def ev_restart(self):
        self.pause()
        self.daemon_up.clear()
        rc = self.daemon.stop()
        if rc != 0:
            raise SeriousFailure(f"daemon graceful stop returned {rc}")
        self.daemon.start()
        self.daemon_up.set()
        self.run.metrics.event("restarts_graceful")
        self.sweep("after graceful restart")
        self.resume()

    def ev_kill(self, group):
        name = "kill_group" if group else "kill_daemon"
        # Aim the kill at a moment when the daemon has an okdiskctl child running (bounded wait),
        # so the CLI is killed mid-operation (group) or orphaned mid-operation (daemon only).
        t0 = now_s()
        hit = False
        while now_s() - t0 < 10:
            if orphan_cli_pids(self.state):
                hit = True
                break
            time.sleep(0.002)
        self.daemon_up.clear()
        self.daemon.kill(group)
        self.run.metrics.event(name + ("_with_cli_in_flight" if hit else "_idle_cli"))
        t0 = now_s()
        while orphan_cli_pids(self.state):
            if now_s() - t0 > 300:
                raise SeriousFailure("orphaned okdiskctl did not exit", pids=orphan_cli_pids(self.state))
            time.sleep(0.05)
        drained = now_s() - t0
        self.daemon.start()
        self.daemon_up.set()
        self.run.metrics.event(name)
        self.pause()   # workers resolve their uncertain ops (retries/repair) before we verify
        self.resolve_in_doubt("after " + name)
        self.sweep(f"after {name}")
        self.run.log(f"  {name}: orphan drain {drained:.2f}s")
        self.resume()

    def resolve_in_doubt(self, label):
        rc, st = run_cli(self.run.cli, "status", state=self.state)
        for d in st["dirs"]:
            if d.get("pending_txid") or d["state"] not in ("ok",):
                self.run.metrics.anomaly(f"[{label}] dir {d['id']} state={d['state']} pending={d.get('pending_txid')}")
                self.repair(d["id"])
        rc, st = run_cli(self.run.cli, "status", state=self.state)
        bad = [d for d in st["dirs"] if d.get("pending_txid") or d["state"] != "ok"]
        if bad:
            raise SeriousFailure(f"[{label}] dirs not ok after repair", dirs=bad)

    def ev_absence(self, name, seconds):
        sid = self.store_ids[name]
        src = self.stores[name]
        away = src + ".absent"
        self.pause()
        os.rename(src, away)
        self.absent = sid
        self.resume()
        self.run.metrics.event("absences")
        st, obj = self.daemon.admin("GET", "/api/status")
        rec = [s for s in obj["core"]["stores"] if s["id"] == sid]
        if not rec or rec[0]["online"]:
            raise SeriousFailure("absent store still reported online", store=rec)
        self.load_for(seconds)
        self.pause()
        os.rename(away, src)
        self.absent = None
        self.sweep(f"after store {name} returned")
        self.resume()

    def inject_fault(self):
        """NEGATIVE CONTROL ONLY (--self-test-fault): overwrite every replica of one live object
        behind the daemon's back; the next sweep must flag it as an integrity failure."""
        self.pause()
        with self.olock:
            live = sorted((k, v) for k, v in self.oracle.paths.items() if v["live"] and v["size"] > 0)
        (d, p), v = live[0]
        n = 0
        for root in self.stores.values():
            obj = os.path.join(root, "objects", v["sha"][:2], v["sha"])
            if os.path.exists(obj):
                os.chmod(obj, 0o600)
                with open(obj, "r+b") as fh:
                    b = fh.read(1)
                    fh.seek(0)
                    fh.write(bytes([b[0] ^ 0xFF]))
                n += 1
        self.run.log(f"  SELF-TEST: corrupted {n} replica(s) of {d}/{p} ({v['sha'][:12]}); expecting failure")
        self.sweep("self-test fault")
        self.resume()

    def janitor(self):
        """Disk bound: a short quiesced cleanup cycle (plan fingerprints every head, so an
        apply under continuous writes is normally plan_stale)."""
        self.janitor_runs += 1
        self.pause()
        try:
            self.ev_cleanup(check=self.janitor_runs % 4 == 0, attempts=2, label="janitor")
        finally:
            self.resume()

    def ev_cleanup(self, check=True, attempts=4, label="under load"):
        """Cleanup plan + apply (plan purges earlier trash); then check."""
        moved = purged = skipped = 0
        for attempt in range(attempts):
            job = self.daemon.job("/api/cleanup/plan")
            if job["state"] != "succeeded":
                self.run.metrics.err("cleanup_plan:" + str((job.get("error") or {}).get("error")))
                time.sleep(0.5)
                continue
            plan = job["result"]
            job = self.daemon.job("/api/cleanup/apply", {"plan_id": plan["plan_id"], "confirm": True})
            if job["state"] != "succeeded":
                self.run.metrics.err("cleanup_apply:" + str((job.get("error") or {}).get("error")))
                time.sleep(0.5)
                continue
            r = job["result"]
            moved = len(r.get("moved_to_trash") or []) if isinstance(r.get("moved_to_trash"), list) else r.get("moved_to_trash", 0)
            purged = len(r.get("purged") or []) if isinstance(r.get("purged"), list) else r.get("purged", 0)
            skipped = len(r.get("skipped") or []) if isinstance(r.get("skipped"), list) else r.get("skipped", 0)
            self.run.metrics.event("cleanups_" + label.replace(" ", "_"))
            self.run.metrics.event("cleanup_items_moved", moved)
            self.run.metrics.event("cleanup_items_purged", purged)
            self.run.metrics.event("cleanup_items_skipped", skipped)
            break
        else:
            self.run.metrics.event("cleanup_gave_up_" + label.replace(" ", "_"))
        self.last_cleanup = now_s()
        if check:
            self.check_job(f"after cleanup ({label})")

    # -- load
    def load_for(self, seconds):
        """Let workers run until `seconds` more workload-active time accrued (or limits).
        Runs the periodic cleanup janitor (bounds disk use) while no store is absent."""
        target = self.run.workload.value() + seconds
        while self.run.workload.value() < target:
            if self.absent is None and now_s() - self.last_cleanup >= self.args.cleanup_interval:
                self.janitor()
            if self.run.failed.is_set():
                raise SeriousFailure("worker reported failure")
            if self.run.disk_hard.is_set():
                raise SeriousFailure("disk hard bound exceeded", peak=self.run.disk_peak)
            if self.run.disk_soft.is_set() or self.run.workload.value() >= self.args.duration:
                return
            time.sleep(0.2)

    def run_load(self):
        self.workers = [Worker(self, i) for i in range(self.args.workers)]
        for w in self.workers:
            w.start()
        rng = random.Random(self.seed + ":events")
        schedule = ["cleanup", "restart", "absent", "cleanup", "kill_daemon", "absent", "cleanup",
                    "kill_group", "absent", "restart"]
        off = rng.randrange(len(schedule))
        epoch_start = self.run.workload.value()
        i = 0
        try:
            while True:
                elapsed = self.run.workload.value() - epoch_start
                if (elapsed >= self.args.epoch_seconds or self.run.disk_soft.is_set()
                        or self.run.workload.value() >= self.args.duration):
                    break
                self.load_for(min(self.args.event_interval, self.args.epoch_seconds - elapsed))
                if self.run.disk_soft.is_set() or self.run.workload.value() >= self.args.duration:
                    break
                ev = schedule[(off + i) % len(schedule)]
                if self.args.self_test_fault and i == 0:
                    ev = "self_test_fault"
                i += 1
                t0 = now_s()
                if ev == "self_test_fault":
                    self.inject_fault()
                elif ev == "cleanup":
                    self.ev_cleanup()
                elif ev == "restart":
                    self.ev_restart()
                elif ev == "kill_daemon":
                    self.ev_kill(False)
                elif ev == "kill_group":
                    self.ev_kill(True)
                elif ev == "absent":
                    name = "ABC"[rng.randrange(3)]
                    self.run.log(f"  store {name} absent for {self.args.absence_seconds}s of load")
                    self.ev_absence(name, self.args.absence_seconds)
                self.run.log(f"  event {ev} done in {now_s() - t0:.1f}s; workload-active "
                             f"{self.run.workload.value():.0f}s")
        finally:
            self.pause()
            self.stop_workers.set()
            self.resume()
            for w in self.workers:
                w.join(timeout=900)

    # -- final DB-less rebuild and comparison
    def final(self):
        m = self.run.metrics
        t0 = now_s()
        self.resolve_in_doubt("epoch end")
        self.sweep("epoch end, live DB")
        self.check_job("epoch end")
        # Journal replay must reproduce the in-memory oracle exactly.
        replayed = Oracle.replay(self.run.journal.path, self.index)
        if replayed.snapshot() != self.oracle.snapshot():
            raise SeriousFailure("journal replay differs from in-memory oracle")
        oracle = replayed
        for d in oracle.dirs:
            if oracle.max_gen[d] > oracle.expected_gen(d):
                raise SeriousFailure("acknowledged generation beyond expected head", dir=d)
        rc, live = run_cli(self.run.cli, "status", state=self.state)
        live_gen = {d["id"]: d["generation"] for d in live["dirs"]}
        for d in oracle.dirs:
            if live_gen.get(d) != oracle.expected_gen(d):
                raise SeriousFailure("live head generation != oracle", dir=d, live=live_gen.get(d),
                                     want=oracle.expected_gen(d))
        rc = self.daemon.stop()
        self.daemon_up.clear()
        if rc != 0:
            raise SeriousFailure(f"daemon graceful stop returned {rc}")
        self.compare_db(os.path.join(self.state, "okdisk.db"), oracle, "live DB")
        live_heads = self.db_heads(os.path.join(self.state, "okdisk.db"))
        rb = os.path.join(self.root, "rebuild")
        os.makedirs(rb)
        # 1) partial rebuilds: each 2-store subset (one replica absent)
        for missing in "ABC":
            supplied = [n for n in "ABC" if n != missing]
            cand = os.path.join(rb, f"partial-no{missing}.db")
            rc, res = run_cli(self.run.cli, "rebuild", cand, *[self.stores[n] for n in supplied])
            sup_ids = {self.store_ids[n] for n in supplied}
            by = {d["id"]: d for d in res["dirs"]}
            for d, info in oracle.dirs.items():
                mem = set(info["stores"])
                got = by.get(d)
                if mem <= sup_ids:
                    if not got or got["state"] != "ok" or got["generation"] != oracle.expected_gen(d):
                        raise SeriousFailure("partial rebuild: fully supplied dir not ok at head",
                                             missing=missing, dir=d, got=got)
                elif mem & sup_ids:
                    if (not got or got["state"] != "partial" or not got["latest_unknown"]
                            or got["generation"] != oracle.expected_gen(d)):
                        raise SeriousFailure("partial rebuild: dir with absent member not partial@head",
                                             missing=missing, dir=d, got=got)
                else:
                    if got and got["state"] not in ("unavailable",):
                        raise SeriousFailure("partial rebuild: dir with no supplied member claims state",
                                             missing=missing, dir=d, got=got)
            if res.get("complete"):
                raise SeriousFailure("partial rebuild reported complete", missing=missing)
            os.unlink(cand)
            m.event("partial_rebuilds")
        # 2) DB-less: move the whole STATE aside; rebuild from A/B/C only (shuffled order)
        retired = self.state + ".retired"
        os.rename(self.state, retired)
        order = list("ABC")
        random.Random(self.seed + ":order").shuffle(order)
        cand = os.path.join(rb, "full.db")
        rc, res = run_cli(self.run.cli, "rebuild", cand, *[self.stores[n] for n in order])
        if not res.get("complete"):
            raise SeriousFailure("full rebuild not complete", res=res)
        by = {d["id"]: d for d in res["dirs"]}
        if set(by) != set(oracle.dirs):
            raise SeriousFailure("full rebuild dir set differs", got=sorted(by), want=sorted(oracle.dirs))
        for d in oracle.dirs:
            g = by[d]
            if g["state"] != "ok" or g["generation"] != oracle.expected_gen(d) or g["head"] != live_heads[d]:
                raise SeriousFailure("full rebuild dir mismatch", dir=d, got=g, want_gen=oracle.expected_gen(d),
                                     live_head=live_heads[d])
        self.compare_db(cand, oracle, "DB-less rebuild candidate")
        # 3) promote into an EMPTY state, serve with a fresh daemon, verify everything over HTTP
        state2 = os.path.join(self.root, "state2")
        os.makedirs(state2)
        run_cli(self.run.cli, "promote", cand, state=state2)
        d2 = Daemon(self.run.cli, state2, os.path.join(self.root, "service2"),
                    os.path.join(self.root, "okdiskd2.log"), self.args)
        d2.start()
        try:
            port2 = free_port()
            st, obj = d2.admin("PUT", "/api/listener", {"enabled": True, "host": "127.0.0.1", "port": port2,
                                                       "max_upload_bytes": self.args.max_upload})
            if st != 200:
                raise RuntimeError(f"listener2 {st} {obj}")
            st, obj = d2.admin("POST", "/api/tokens", {"name": "verify"})
            tok2 = obj["token"]
            nlive, ndead = self.sweep("rebuilt+promoted, fresh daemon", port=port2, token=tok2)
            job = d2.job("/api/check")
            if job["state"] != "succeeded" or not job["result"].get("healthy"):
                raise SeriousFailure("check after promote not healthy", job=job)
            # rebuilt catalog is writable again
            d = sorted(oracle.dirs)[0]
            body = b"post-promote write " + self.seed.encode()
            st, data, _ = http_req(port2, "PUT", self.upath(d, "post-promote/probe"), body,
                                   {"Authorization": f"Bearer {tok2}", "Host": f"127.0.0.1:{port2}"})
            if st != 201 or jl(data).get("generation") != oracle.expected_gen(d) + 1:
                raise SeriousFailure("post-promote write failed", status=st, body=jl(data))
            st, data, _ = http_req(port2, "GET", self.upath(d, "post-promote/probe"), None,
                                   {"Authorization": f"Bearer {tok2}", "Host": f"127.0.0.1:{port2}"})
            if st != 200 or data != body:
                raise SeriousFailure("post-promote read-back failed", status=st)
        finally:
            rc2 = d2.stop()
        if rc2 != 0:
            raise SeriousFailure(f"verify daemon stop returned {rc2}")
        m.event("full_rebuilds_verified")
        self.final_stats = {"live_files": nlive, "tombstones": ndead, "dirs": len(oracle.dirs),
                            "generations": {oracle.dirs[d]["name"]: oracle.expected_gen(d) for d in oracle.dirs},
                            "final_seconds": round(now_s() - t0, 1)}
        self.run.log(f"  epoch {self.index} final: DB-less rebuild of {len(oracle.dirs)} dirs matched oracle "
                     f"({nlive} files, {ndead} tombstones) in {now_s() - t0:.1f}s")

    @staticmethod
    def db_heads(path):
        con = sqlite3.connect(f"file:{path}?mode=ro&immutable=1", uri=True)
        try:
            return {r[0]: r[1] for r in con.execute("SELECT dir_id, head_hash FROM dirs")}
        finally:
            con.close()

    def compare_db(self, path, oracle, label):
        """Row-by-row comparison of the entries table (live + tombstones) with the oracle."""
        if os.path.exists(path + "-journal") or os.path.exists(path + "-wal"):
            raise SeriousFailure(f"[{label}] hot journal next to {path}")
        con = sqlite3.connect(f"file:{path}?mode=ro&immutable=1", uri=True)
        try:
            rows = {(r[0], r[1]): r[2:] for r in
                    con.execute("SELECT dir_id, path, generation, object, size, deleted FROM entries")}
            dirs = {r[0]: (r[1], r[2]) for r in con.execute("SELECT dir_id, head_gen, state FROM dirs")}
            members = collections.defaultdict(list)
            for d, pos, s in con.execute("SELECT dir_id, pos, store_id FROM members ORDER BY dir_id, pos"):
                members[d].append(s)
        finally:
            con.close()
        if set(rows) != set(oracle.paths):
            raise SeriousFailure(f"[{label}] entry set differs",
                                 extra=sorted(map(list, set(rows) - set(oracle.paths)))[:10],
                                 missing=sorted(map(list, set(oracle.paths) - set(rows)))[:10])
        for k, v in oracle.paths.items():
            gen, obj, size, deleted = rows[k]
            if v["live"]:
                ok = not deleted and obj == v["sha"] and size == v["size"]
            else:
                ok = bool(deleted)
            if ok and v["gen"] is not None:
                ok = gen == v["gen"]
            if not ok:
                raise SeriousFailure(f"[{label}] entry mismatch", dir=k[0], path=k[1], row=rows[k], want=v)
        for d, info in oracle.dirs.items():
            if dirs.get(d, (None,))[0] != oracle.expected_gen(d) or members.get(d) != info["stores"]:
                raise SeriousFailure(f"[{label}] dir head/members mismatch", dir=d, got=dirs.get(d),
                                     members=members.get(d), want=oracle.expected_gen(d))
        self.run.metrics.event("db_comparisons")

    def cleanup_dir(self):
        shutil.rmtree(self.root)


# ---------------------------------------------------------------- worker
class Worker(threading.Thread):
    POOL = 64

    def __init__(self, ep, idx):
        super().__init__(name=f"w{idx}", daemon=True)
        self.ep, self.idx = ep, idx
        self.rng = random.Random(f"{ep.seed}:w{idx}")
        self.frng = random.Random(f"{ep.seed}:w{idx}:filler")  # filler reads only; never affects writes
        dirs = sorted(ep.oracle.dirs, key=lambda d: ep.oracle.dirs[d]["name"])
        patterns = ["plain/f{n}.bin", "deep/a/b/c/d/f{n}", "sp ace/ü-{n}.dat", "dots/v1.2.{n}.tar.gz",
                    "x{n}", "日本/文件-{n}", "mixed/UPPER_{n}.Txt", "pct/100%-{n}"]
        self.slots = []
        for n in range(self.POOL):
            self.slots.append((dirs[n % len(dirs)], f"w{idx}/" + patterns[n % len(patterns)].format(n=n)))
        self.seq = 0
        self.m = ep.run.metrics

    def state(self, slot):
        with self.ep.olock:
            return self.ep.oracle.paths.get(slot)

    def size(self):
        if self.rng.random() < 0.06:
            return self.rng.choice(BOUNDARY_SIZES)
        r = self.rng.randrange(sum(b[0] for b in SIZE_BUCKETS))
        for w, lo, hi in SIZE_BUCKETS:
            if r < w:
                return self.rng.randint(lo, hi)
            r -= w
        raise AssertionError

    def run(self):
        ep = self.ep
        try:
            while not ep.stop_workers.is_set() and not ep.run.failed.is_set():
                ep.enter_op()
                try:
                    if ep.stop_workers.is_set():
                        break
                    self.one()
                finally:
                    ep.exit_op()
        except SeriousFailure as exc:
            ep.run.fail(exc, worker=self.idx, seq=self.seq)
        except Exception as exc:  # harness bug or unexpected protocol error: also stop
            ep.run.fail(SeriousFailure(f"worker exception: {exc!r}", tb=traceback.format_exc()),
                        worker=self.idx, seq=self.seq)

    def one(self):
        ep = self.ep
        self.seq += 1
        ep.run.ops_bucket.take(1, ep.run.failed)
        slot = self.slots[self.rng.randrange(self.POOL)]
        cur = self.state(slot)
        x = self.rng.random()
        if cur is None or not cur["live"]:
            # unknown/deleted slot: create or recreate (or check that it's absent)
            if cur is not None and x < 0.15:
                return self.get(slot, cur)
            return self.put(slot, cur)
        if x < 0.40:
            return self.put(slot, cur)
        if x < 0.55:
            return self.delete(slot, cur)
        if x < 0.93:
            return self.get(slot, cur)
        return self.list(slot[0])

    # -- operations
    def put(self, slot, cur):
        ep, m = self.ep, self.m
        d, p = slot
        y = self.rng.random()
        if cur and cur["live"] and y < 0.05:
            cseed, size = cur["cseed"], cur["size"]                      # identical overwrite
        elif y < 0.10:
            other = self.state(self.slots[self.rng.randrange(self.POOL)])  # duplicate content elsewhere
            if other and other["live"]:
                cseed, size = other["cseed"], other["size"]
            else:
                cseed, size = self.rng.getrandbits(62), self.size()
        else:
            cseed, size = self.rng.getrandbits(62), self.size()
        body = payload_for(cseed, size)
        sha = hashlib.sha256(body).hexdigest()
        key = f"s{ep.index}-w{self.idx}-o{self.seq}"
        affected, _ = ep.members_absent(d)
        if not affected:
            # Upload pacing (disk bound). While waiting for byte tokens the worker keeps the
            # daemon busy with verified downloads of its own files instead of sleeping.
            while not ep.run.up_bucket.try_take(max(size, 1)):
                if ep.run.failed.is_set():
                    raise SeriousFailure("stopping: another failure")
                if not self.filler():
                    time.sleep(0.05)
        ep.record({"t": "intent", "op": "put", "dir": d, "path": p, "sha": sha, "size": size, "cseed": cseed,
                   "key": key, "w": self.idx, "seq": self.seq, "absent": ep.absent})
        hdr = {"Idempotency-Key": key, "X-Content-SHA256": sha, "Content-Type": "application/octet-stream"}
        st, obj = self.mutate("put", d, p, body, hdr, affected)
        if st is None:
            return
        if st in (200, 201):
            if obj.get("sha256") != sha or obj.get("size") != size:
                raise SeriousFailure("put response describes different content", dir=d, path=p, resp=obj, sha=sha)
            ep.record({"t": "ack", "op": "put", "dir": d, "path": p, "sha": sha, "size": size, "cseed": cseed,
                       "gen": obj["generation"], "key": key, "replayed": obj.get("replayed", False)})
            # occasionally prove idempotent replay of an acknowledged put
            if self.rng.random() < ep.args.replay_probe_rate and ep.absent is None:
                self.verify_replay(d, p, body, hdr, sha, size, obj)

    REPLAY_DEADLINE = 600.0

    def verify_replay(self, d, p, body, hdr, sha, size, first):
        """Same-key replay of an already acknowledged PUT must answer 200 replayed with the
        acknowledged generation, sha256 and size. The oracle entry of ``first`` is never
        changed here. A lost response (kill/restart) is another uncertain outcome: retry the
        same key once the daemon is back, bounded by REPLAY_DEADLINE; any definitive answer
        that differs is a SeriousFailure. Absence cannot start while this worker is busy."""
        ep = self.ep
        uncertain = False
        attempts = 0
        deadline = now_s() + self.REPLAY_DEADLINE
        while True:
            attempts += 1
            if ep.run.failed.is_set():
                raise SeriousFailure("stopping: another failure")
            if now_s() > deadline:
                raise SeriousFailure("idempotent replay could not be resolved", dir=d, path=p, first=first,
                                     attempts=attempts)
            try:
                st2, data2, _ = self.timed("put_replay", "PUT", d, p, body, hdr, up=size,
                                           timeout=min(300.0, max(0.001, deadline - now_s())))
            except NotSent:
                ep.daemon_up.wait(max(0.0, min(1.0, deadline - now_s())))
                time.sleep(0.05)
                continue
            except Uncertain as exc:
                uncertain = True
                self.m.event("put_replay_uncertain")
                ep.record({"t": "uncertain", "op": "put_replay", "dir": d, "path": p, "why": str(exc)[:200],
                           "key": hdr.get("Idempotency-Key")})
                ep.daemon_up.wait(max(0.0, min(5.0, deadline - now_s())))
                time.sleep(0.1)
                continue
            if now_s() > deadline:
                raise SeriousFailure("idempotent replay could not be resolved (reply after deadline)", dir=d,
                                     path=p, first=first, status=st2, attempts=attempts)
            o2 = jl(data2)
            code = o2.get("error")
            if st2 == 200 and o2.get("replayed") is True and o2.get("generation") == first["generation"] \
                    and o2.get("sha256") == sha and o2.get("size") == size:
                if uncertain:
                    self.m.event("put_replay_uncertain_resolved")
                self.m.event("idempotent_replays_verified")
                return True
            if st2 == 503 and code == "in_doubt":
                self.m.err("put_replay:in_doubt")
                try:
                    ep.repair(d, timeout=max(0.0, deadline - now_s()))
                except TimeoutError as exc:
                    raise SeriousFailure("idempotent replay could not be resolved (repair exceeded deadline)",
                                         dir=d, path=p, first=first, attempts=attempts, why=str(exc))
                continue
            if st2 == 503 and code in TRANSIENT:
                self.m.err(f"put_replay:{code}")
                if not uncertain:
                    return False   # unchanged: a transient refusal on the first try is not a verdict
                time.sleep(max(0.0, min(2.0, 0.05 * attempts, deadline - now_s())))
                continue
            raise SeriousFailure("idempotent replay mismatch", dir=d, path=p, first=first, status=st2,
                                 second=o2, uncertain=uncertain, attempts=attempts)

    def delete(self, slot, cur):
        ep = self.ep
        d, p = slot
        affected, _ = ep.members_absent(d)
        ep.record({"t": "intent", "op": "delete", "dir": d, "path": p, "w": self.idx, "seq": self.seq,
                   "absent": ep.absent})
        st, obj = self.mutate("delete", d, p, None, {}, affected)
        if st is None:
            return
        if st == 200:
            ep.record({"t": "ack", "op": "delete", "dir": d, "path": p, "gen": obj.get("generation")})
        elif st == 404:
            # only legal when resolving an uncertain delete (handled in mutate)
            ep.record({"t": "ack", "op": "delete", "dir": d, "path": p, "gen": None, "resolved_404": True})

    def timed(self, name, method, d, p, body, hdr, up=0, timeout=300.0):
        ep = self.ep
        t0 = now_s()
        ep.run.workload.enter()
        try:
            st, data, h = http_req(ep.uport, method, ep.upath(d, p), body, ep.uheaders(hdr), timeout=timeout)
        finally:
            ep.run.workload.exit()
        dt = now_s() - t0
        outcome = "ok" if st < 300 else f"{st}:{jl(data).get('error')}"
        self.m.op(name, outcome, dt, up=up if st < 300 else 0, down=len(data) if method == "GET" else 0)
        return st, data, h

    def mutate(self, op, d, p, body, hdr, affected):
        """Send a put/delete; resolve uncertainty. Returns (status, obj) of the definitive answer,
        or (None, None) if the request was (correctly) refused."""
        ep = self.ep
        method = "PUT" if op == "put" else "DELETE"
        uncertain = False
        attempts = 0
        deadline = now_s() + 900
        while True:
            attempts += 1
            if now_s() > deadline or ep.run.failed.is_set():
                raise SeriousFailure(f"{op} could not be resolved", dir=d, path=p, attempts=attempts)
            try:
                st, data, _ = self.timed(op, method, d, p, body, hdr, up=len(body or b""))
            except NotSent:
                ep.daemon_up.wait(1.0)
                time.sleep(0.05)
                continue
            except Uncertain as exc:
                uncertain = True
                self.m.event(f"{op}_uncertain")
                ep.record({"t": "uncertain", "op": op, "dir": d, "path": p, "why": str(exc)[:200],
                           "key": hdr.get("Idempotency-Key")})
                ep.daemon_up.wait(5.0)
                time.sleep(0.1)
                continue
            obj = jl(data)
            code = obj.get("error")
            if affected:
                # a member is absent: the write must be refused, never written elsewhere
                if st < 300:
                    raise SeriousFailure(f"{op} succeeded while an assigned replica was absent",
                                         dir=d, path=p, absent=ep.absent, resp=obj)
                if st == 503 and code == "replica_unavailable":
                    self.m.event("writes_refused_absent")
                    ep.record({"t": "refused", "op": op, "dir": d, "path": p, "code": code})
                    if uncertain:
                        raise SeriousFailure("uncertain op met absence (harness ordering)", dir=d, path=p)
                    return None, None
                raise SeriousFailure(f"{op} with absent replica: unexpected answer", status=st, resp=obj)
            if st < 300:
                if uncertain:
                    self.m.event(f"{op}_uncertain_resolved")
                return st, obj
            if op == "delete" and st == 404 and uncertain:
                self.m.event("delete_uncertain_resolved")
                return st, obj
            if st == 503 and code == "in_doubt":
                self.m.err(f"{op}:in_doubt")
                ep.repair(d)
                continue
            if st in (503, 507) and code in TRANSIENT:
                self.m.err(f"{op}:{code}")
                time.sleep(min(2.0, 0.05 * attempts))
                continue
            raise SeriousFailure(f"{op} unexpected response", dir=d, path=p, status=st, resp=obj,
                                 uncertain=uncertain)

    def filler(self):
        live = [s for s in self.slots if (self.state(s) or {}).get("live")]
        if not live:
            return False
        slot = live[self.frng.randrange(len(live))]
        self.ep.run.ops_bucket.take(1, self.ep.run.failed)
        self.get(slot, self.state(slot), label="get_filler")
        return True

    def get(self, slot, cur, label=None):
        ep = self.ep
        d, p = slot
        all_absent = ep.absent is not None and all(s == ep.absent for s in ep.oracle.dirs[d]["stores"])
        for attempt in range(60):
            try:
                st, data, h = self.timed(label or ("get" if cur["live"] else "get_deleted"), "GET", d, p, None, {})
            except (NotSent, Uncertain):
                ep.daemon_up.wait(2.0)
                time.sleep(0.1)
                continue
            if cur["live"]:
                if st == 200:
                    sha = hashlib.sha256(data).hexdigest()
                    if sha != cur["sha"] or len(data) != cur["size"] or h.get("x-content-sha256") != cur["sha"]:
                        raise SeriousFailure("download content mismatch", dir=d, path=p, want=cur, got_sha=sha,
                                             got_size=len(data))
                    if cur["gen"] is not None and int(h.get("x-okdisk-generation", -1)) != cur["gen"]:
                        raise SeriousFailure("download generation mismatch", dir=d, path=p, want=cur["gen"],
                                             got=h.get("x-okdisk-generation"))
                    if h.get("x-okdisk-degraded"):
                        self.m.event("degraded_reads_verified")
                    if all_absent:
                        raise SeriousFailure("read served although every replica is absent", dir=d, path=p)
                    return
                code = jl(data).get("error")
                if st == 404:
                    raise SeriousFailure("acknowledged file missing (lost write)", dir=d, path=p, want=cur)
                if all_absent and st == 503 and code == "replica_unavailable":
                    self.m.event("reads_refused_all_absent")
                    return
            else:
                if st == 404:
                    return
                if st == 200:
                    raise SeriousFailure("deleted file readable (resurrection)", dir=d, path=p,
                                         got_sha=hashlib.sha256(data).hexdigest())
                code = jl(data).get("error")
                if all_absent and st == 503:
                    return
            if st in (503, 507) and code in TRANSIENT:
                self.m.err(f"get:{code}")
                time.sleep(0.2)
                continue
            raise SeriousFailure("get unexpected response", dir=d, path=p, status=st, body=jl(data),
                                 absent=ep.absent)
        raise SeriousFailure("get never succeeded", dir=d, path=p)

    def list(self, d):
        ep = self.ep
        try:
            st, data, _ = self.timed("list", "GET", d, None, None, {})
        except (NotSent, Uncertain):
            return
        if st != 200:
            code = jl(data).get("error")
            if st in (503, 507) and code in TRANSIENT | {"replica_unavailable"}:
                self.m.err(f"list:{code}")
                return
            raise SeriousFailure("list unexpected response", dir=d, status=st, body=jl(data))
        got = {f["path"]: (f["sha256"], f["size"]) for f in jl(data)["files"]}
        mine = [s for s in self.slots if s[0] == d]
        for slot in mine:
            cur = self.state(slot)
            want = (cur["sha"], cur["size"]) if cur and cur["live"] else None
            if got.get(slot[1]) != want:
                raise SeriousFailure("listing disagrees with oracle", dir=d, path=slot[1], want=want,
                                     got=got.get(slot[1]))


# ---------------------------------------------------------------- run
class Run:
    def __init__(self, args):
        self.args = args
        self.cli = os.path.abspath(args.cli)
        os.makedirs(args.root_parent, exist_ok=True)
        self.root = tempfile.mkdtemp(prefix="okdisk-http-soak-", dir=args.root_parent)
        self.journal = Journal(os.path.join(self.root, "oracle-journal.jsonl"))
        self.metrics = Metrics()
        self.workload = ActiveClock()
        self.failed = threading.Event()
        self.failure = None
        self.disk_soft = threading.Event()
        self.disk_hard = threading.Event()
        self.disk_peak = 0
        self.disk_samples = 0
        self.fs_free_min = None
        self.ops_bucket = TokenBucket(args.max_ops_per_sec, max(4, args.workers))
        self.up_bucket = TokenBucket(args.max_upload_bps, max(args.max_upload_bps, 3 * MiB))
        self.logfh = open(os.path.join(self.root, "soak.log"), "a")
        self.epochs = []
        self.t_start = now_s()
        self.stop_mon = threading.Event()

    def log(self, msg):
        line = f"[{now_s() - self.t_start:8.1f}s] {msg}"
        print(line, flush=True)
        self.logfh.write(line + "\n")
        self.logfh.flush()

    def fail(self, exc, **ctx):
        if self.failed.is_set():
            return
        self.failure = {"message": str(exc), "detail": getattr(exc, "detail", {}), **ctx}
        self.failed.set()

    def monitor(self):
        last = 0.0
        while not self.stop_mon.is_set():
            b = tree_bytes(self.root)
            free = shutil.disk_usage(self.root).free
            self.disk_peak = max(self.disk_peak, b)
            self.disk_samples += 1
            self.fs_free_min = free if self.fs_free_min is None else min(self.fs_free_min, free)
            if b >= self.args.disk_rotate:
                self.disk_soft.set()
            if b >= self.args.disk_hard or free < self.args.min_free:
                self.disk_hard.set()
            if now_s() - last >= self.args.progress_interval:
                last = now_s()
                ops = sum(v for k, v in self.metrics.ops.items())
                self.log(f"progress: workload-active {self.workload.value():.0f}/{self.args.duration}s, "
                         f"ops {ops}, up {self.metrics.bytes_up / MiB:.0f} MiB, down "
                         f"{self.metrics.bytes_down / MiB:.0f} MiB, disk {b / MiB:.0f} MiB (peak "
                         f"{self.disk_peak / MiB:.0f}), journal {self.journal.records}")
            self.stop_mon.wait(1.0)

    def execute(self):
        a = self.args
        self.log(f"run dir {self.root}; seed {a.seed}; workers {a.workers}; duration {a.duration}s "
                 f"(workload-active); epoch<= {a.epoch_seconds}s; disk rotate {a.disk_rotate // MiB} MiB, "
                 f"hard {a.disk_hard // MiB} MiB; ops<= {a.max_ops_per_sec}/s; upload<= "
                 f"{a.max_upload_bps / MiB:.2f} MiB/s")
        mon = threading.Thread(target=self.monitor, daemon=True)
        mon.start()
        ep = None
        try:
            idx = 0
            while self.workload.value() < a.duration and (a.max_epochs == 0 or idx < a.max_epochs):
                idx += 1
                self.disk_soft.clear()
                ep = Epoch(self, idx)
                t0 = now_s()
                w0 = self.workload.value()
                self.log(f"epoch {idx}: setup ({ep.seed})")
                ep.setup()
                ep.run_load()
                if self.failed.is_set():
                    raise SeriousFailure(self.failure["message"])
                wl = self.workload.value() - w0
                self.log(f"epoch {idx}: load done ({wl:.0f}s workload-active; disk soft={self.disk_soft.is_set()})"
                         f"; final verification")
                ep.final()
                info = {"epoch": idx, "seed": ep.seed, "workload_active_s": round(wl, 1),
                        "wall_s": round(now_s() - t0, 1), "stores": ep.store_ids, **ep.final_stats}
                self.epochs.append(info)
                if not a.keep:
                    ep.cleanup_dir()
                ep = None
            return 0
        except SeriousFailure as exc:
            if not self.failure:
                self.fail(exc)
            elif exc.detail:
                self.failure.setdefault("controller", {"message": str(exc), "detail": exc.detail})
            return self.preserve(ep)
        except Exception as exc:
            self.fail(SeriousFailure(f"harness error: {exc!r}", tb=traceback.format_exc()))
            return self.preserve(ep)
        finally:
            self.stop_mon.set()
            mon.join(timeout=10)
            self.summary()

    def preserve(self, ep):
        if ep is not None:
            ep.stop_workers.set()
            ep.resume()
            if ep.daemon is not None and ep.daemon.proc is not None:
                ep.daemon.stop(timeout=30)
            self.failure["epoch"] = ep.index
            self.failure["epoch_dir"] = ep.root
            self.failure["epoch_seed"] = ep.seed
        self.failure["journal"] = self.journal.path
        self.failure["repro"] = " ".join(["python3", "-I", "linux/tests/durability_http_soak.py"] + sys.argv[1:])
        with open(os.path.join(self.root, "failure.json"), "w") as fh:
            json.dump(self.failure, fh, indent=2, default=str)
        self.log(f"SERIOUS FAILURE: {self.failure['message']}")
        self.log(f"  detail: {json.dumps(self.failure.get('detail'), default=str)[:2000]}")
        self.log(f"  evidence preserved in {self.root} (failure.json, journal, epoch dir)")
        return 1

    def summary(self):
        m = self.metrics
        wall = now_s() - self.t_start
        active = self.workload.value()
        lat = {k: {"n": len(v), "p50_ms": round(pct(v, 50) * 1000, 1), "p95_ms": round(pct(v, 95) * 1000, 1),
                   "p99_ms": round(pct(v, 99) * 1000, 1), "max_ms": round(max(v) * 1000, 1)}
               for k, v in sorted(m.lat.items()) if v}
        total_ops = sum(m.ops.values())
        ok_ops = sum(v for k, v in m.ops.items() if k.endswith(":ok"))
        s = {
            "result": "FAIL" if self.failed.is_set() else ("PASS" if active >= self.args.duration else "INCOMPLETE"),
            "seed": self.args.seed,
            "args": {k: v for k, v in vars(self.args).items()},
            "run_dir": self.root,
            "wall_s": round(wall, 1),
            "workload_active_s": round(active, 1),
            "requests_total": total_ops,
            "requests_2xx_or_expected": ok_ops,
            "requests_per_active_s": round(total_ops / active, 2) if active else 0,
            "upload_mib": round(m.bytes_up / MiB, 1),
            "download_mib": round(m.bytes_down / MiB, 1),
            "upload_mib_per_active_s": round(m.bytes_up / MiB / active, 3) if active else 0,
            "download_mib_per_active_s": round(m.bytes_down / MiB / active, 3) if active else 0,
            "ops": dict(sorted(m.ops.items())),
            "latency": lat,
            "events": dict(sorted(m.events.items())),
            "transient_errors_retried": dict(sorted(m.errors.items())),
            "anomalies": m.anomalies,
            "integrity_mismatches": 0 if not self.failed.is_set() else 1,
            "disk_peak_mib": round(self.disk_peak / MiB, 1),
            "disk_samples": self.disk_samples,
            "fs_free_min_gib": round((self.fs_free_min or 0) / (1 << 30), 1),
            "journal_records": self.journal.records,
            "epochs": self.epochs,
            "failure": self.failure,
        }
        self.journal.close()
        with open(os.path.join(self.root, "summary.json"), "w") as fh:
            json.dump(s, fh, indent=2, sort_keys=False, default=str)
        self.log("SUMMARY " + json.dumps({k: s[k] for k in (
            "result", "seed", "wall_s", "workload_active_s", "requests_total", "requests_per_active_s",
            "upload_mib", "download_mib", "disk_peak_mib", "integrity_mismatches")}))
        self.log(f"summary: {os.path.join(self.root, 'summary.json')}")
        self.summary_data = s


def parse_args(argv=None):
    p = argparse.ArgumentParser(description=__doc__.split("\n")[0])
    p.add_argument("--cli", default=os.path.join(ROOT, "build", "okdiskctl"))
    p.add_argument("--duration", type=float, default=1800, help="required workload-active seconds (default 1800)")
    p.add_argument("--seed", default="20261206")
    p.add_argument("--workers", type=int, default=4)
    p.add_argument("--epoch-seconds", type=float, default=480, help="workload-active seconds per epoch")
    p.add_argument("--event-interval", type=float, default=40, help="workload-active seconds between chaos events")
    p.add_argument("--absence-seconds", type=float, default=15, help="workload-active seconds with a store absent")
    p.add_argument("--cleanup-interval", type=float, default=15, help="wall seconds between cleanup cycles")
    p.add_argument("--max-ops-per-sec", type=float, default=60)
    p.add_argument("--max-upload-bps", type=int, default=3 * MiB // 2, help="aggregate upload byte rate (pacing)")
    p.add_argument("--max-upload", type=int, default=4 * MiB, help="listener max_upload_bytes")
    p.add_argument("--disk-rotate", type=int, default=320 * MiB, help="end the epoch early above this many bytes")
    p.add_argument("--disk-hard", type=int, default=480 * MiB, help="abort above this (must stay < 512 MiB)")
    p.add_argument("--min-free", type=int, default=4 << 30, help="abort if the filesystem has less free space")
    p.add_argument("--root-parent", default="/var/tmp", help="parent for the run dir (use a disk-backed fs)")
    p.add_argument("--max-epochs", type=int, default=0, help="0 = until --duration")
    p.add_argument("--progress-interval", type=float, default=60)
    p.add_argument("--replay-probe-rate", type=float, default=0.04,
                   help="fraction of acknowledged PUTs re-sent with the same Idempotency-Key")
    p.add_argument("--self-test-fault", action="store_true",
                   help="negative control: corrupt every replica of one file; the run must FAIL")
    p.add_argument("--keep", action="store_true", help="keep passing epoch dirs (disk budget still applies)")
    p.add_argument("--keep-run-dir", action="store_true", help="keep the run dir (journal, logs) on success")
    args = p.parse_args(argv)
    if args.disk_hard >= 512 * MiB:
        p.error("--disk-hard must be below 512 MiB")
    if args.disk_rotate >= args.disk_hard:
        p.error("--disk-rotate must be below --disk-hard")
    if args.max_upload < (5 << 20) // 2:
        p.error("--max-upload must be >= 2.5 MiB (largest generated file)")
    return args


def main(argv=None):
    args = parse_args(argv)
    if os.geteuid() == 0:
        print("refusing to run as root", file=sys.stderr)
        return 2
    if not os.access(args.cli, os.X_OK):
        print(f"okdiskctl not found at {args.cli}; run: make -f linux/core.mk core", file=sys.stderr)
        return 2
    if shutil.disk_usage(args.root_parent).free < args.min_free + args.disk_hard:
        print("not enough free space under --root-parent", file=sys.stderr)
        return 2
    run = Run(args)
    rc = run.execute()
    if rc == 0 and run.summary_data["result"] != "PASS":
        rc = 3
    if rc == 0 and not args.keep_run_dir:
        # Only files inside the exact directory this run created; summary.json and soak.log stay.
        os.unlink(run.journal.path)
        print(f"passed: journal removed; summary and log kept in {run.root}", flush=True)
    return rc


if __name__ == "__main__":
    sys.exit(main())
