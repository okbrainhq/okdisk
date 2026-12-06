#!/usr/bin/env python3
"""Hot-journal recovery of the live catalog (linux/testing/JOURNAL-FIX.md).

A writer killed inside a SQLite transaction leaves STATE/okdisk.db-journal "hot". Read-only
commands used to fail with a misleading `candidate_invalid` (CRASH.md F1) until a read-write
command ran. ctx_open now recovers under the exclusive state lock, using SQLite's own rollback.

Real C core (`OKDISK_CLI`, default build/okdiskctl) and a real SIGKILL from the test-only shim
(`durability_crash_shim.c`, built into a temp dir). Everything runs in fresh mkdtemp dirs below the
system temp dir. Run:  OKDISK_CLI=build/okdiskctl python3 -I linux/tests/journal_recovery_test.py -v
"""

import hashlib
import http.client
import json
import os
import shutil
import signal
import socket
import sqlite3
import stat
import subprocess
import sys
import tempfile
import threading
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
CLI = os.path.abspath(os.environ.get("OKDISK_CLI", os.path.join(ROOT, "build", "okdiskctl")))
DAEMON = os.path.join(ROOT, "linux", "service", "okdiskd.py")
SHIM_SRC = os.path.join(HERE, "durability_crash_shim.c")
TMP = os.path.realpath(tempfile.gettempdir())
KILLED = -signal.SIGKILL

SHIM = None
_SHIM_DIR = None


def setUpModule():
    global SHIM, _SHIM_DIR
    if os.geteuid() == 0:
        raise unittest.SkipTest("must not run as root (permission checks are part of the test)")
    if not os.access(CLI, os.X_OK):
        raise unittest.SkipTest("okdiskctl not built: make -f linux/core.mk core")
    _SHIM_DIR = tempfile.mkdtemp(prefix="okdisk-jfix-shim-")
    SHIM = os.path.join(_SHIM_DIR, "shim.so")
    subprocess.run([os.environ.get("CC", "cc"), "-shared", "-fPIC", "-O1", "-o", SHIM, SHIM_SRC, "-ldl"], check=True)


def tearDownModule():
    if _SHIM_DIR:
        shutil.rmtree(_SHIM_DIR, ignore_errors=True)


def sha(b):
    return hashlib.sha256(b).hexdigest()


def file_sha(path):
    with open(path, "rb") as f:
        return sha(f.read())


class Res:
    def __init__(self, cmd, rc, out, err):
        self.cmd, self.rc, self.raw, self.stderr = cmd, rc, out, err
        try:
            self.doc = json.loads(out)
        except ValueError:
            self.doc = None
        self.error = (self.doc or {}).get("error")
        self.warnings = [w.get("code") for w in (self.doc or {}).get("warnings", [])]

    def __repr__(self):
        return "<%s rc=%s err=%s %s>" % (self.cmd, self.rc, self.error, (self.doc or {}).get("message", self.raw[:200]))


class Lab:
    """Two stores, one R=2 directory with acknowledged files a.txt, b.txt and a tombstone gone.txt."""

    def __init__(self):
        self.root = os.path.realpath(tempfile.mkdtemp(prefix="okdisk-jfix-"))
        assert self.root.startswith(TMP + os.sep), self.root
        self.state = os.path.join(self.root, "state")
        self.stores = [os.path.join(self.root, s) for s in ("s0", "s1")]
        for s in self.stores:
            os.mkdir(s)
        self.n = 0
        self.files = {}
        for s in self.stores:
            self.ok("register", s)
        self.dir = self.ok("mkdir", "docs", "2").doc["id"]
        for p, data in (("a.txt", b"alpha\n"), ("b.txt", b"bravo" * 999), ("gone.txt", b"x")):
            self.ok("put", self.dir, p, self.infile(data), "k-" + p)
            self.files[p] = data
        self.ok("delete", self.dir, "gone.txt")
        self.files["gone.txt"] = None
        self.gen = 5

    @property
    def db(self):
        return os.path.join(self.state, "okdisk.db")

    @property
    def journal(self):
        return self.db + "-journal"

    def infile(self, data):
        self.n += 1
        p = os.path.join(self.root, "in-%d" % self.n)
        with open(p, "wb") as f:
            f.write(data)
        return p

    def outfile(self):
        self.n += 1
        return os.path.join(self.root, "out-%d" % self.n)

    def env(self, **extra):
        e = {"PATH": "/usr/bin:/bin", "LANG": "C.UTF-8"}
        for k in ("ASAN_OPTIONS", "UBSAN_OPTIONS"):  # sanitizer builds (the shim preloads before ASan)
            if k in os.environ:
                e[k] = os.environ[k]
        e.update(extra)
        return e

    def run(self, *args, env=None):
        p = subprocess.run([CLI, "--state", self.state, *args], capture_output=True, text=True,
                           env=env or self.env(), timeout=120)
        return Res(args[0], p.returncode, p.stdout, p.stderr)

    def ok(self, *args):
        r = self.run(*args)
        assert r.rc == 0, r
        return r

    def popen(self, *args, env=None):
        return subprocess.Popen([CLI, "--state", self.state, *args], stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                                text=True, env=env or self.env())

    def trace(self, args):
        log = os.path.join(self.root, "trace-%d" % self.n)
        self.n += 1
        r = self.run(*args, env=self.env(LD_PRELOAD=SHIM, OKDCS_LOG=log))
        assert r.rc == 0, r
        with open(log) as f:
            return [(line.split()[1], os.path.basename(line.split()[2])) for line in f if line.strip()]

    def crash(self, args, k, when):
        r = self.run(*args, env=self.env(LD_PRELOAD=SHIM, OKDCS_AT=str(k), OKDCS_WHEN=when))
        assert r.rc == KILLED, "not killed at %d/%s: %r" % (k, when, r)
        return r

    def snapshot(self, *paths):
        return {p: (file_sha(p) if os.path.exists(p) else None) for p in paths}

    def integrity(self):
        con = sqlite3.connect("file:%s?mode=ro" % self.db, uri=True)
        try:
            return con.execute("PRAGMA integrity_check").fetchone()[0]
        finally:
            con.close()

    def cleanup(self):
        for dirpath, dirs, _ in os.walk(self.root):
            for d in dirs:
                try:
                    os.chmod(os.path.join(dirpath, d), 0o700)
                except OSError:
                    pass
        os.chmod(self.root, 0o700)
        shutil.rmtree(self.root, ignore_errors=True)


def put_points():
    """Kill points inside the two SQLite transactions of `put DIR c.txt ...` (calibrated on a twin)."""
    twin = Lab()
    try:
        labels = twin.trace(["put", twin.dir, "c.txt", twin.infile(b"charlie\n"), "k-c"])
    finally:
        twin.cleanup()
    j = [i + 1 for i, l in enumerate(labels) if l == ("fdatasync", "okdisk.db-journal")]
    dbw = [i + 1 for i, l in enumerate(labels) if l == ("pwrite", "okdisk.db")]
    unl = [i + 1 for i, l in enumerate(labels) if l == ("unlink", "okdisk.db-journal")]
    assert len(unl) == 2 and len(j) >= 2, labels
    first_db_write = next(k for k in dbw if k < unl[0])
    fin_db_write = next(k for k in dbw if k > unl[0])
    return {
        # decision transaction (pending row): not committed until its journal is unlinked
        "decision_journal_sync": (j[0], "after", False),
        "decision_db_write": (first_db_write, "after", False),
        "decision_before_unlink": (unl[0], "before", False),
        # finalize transaction: the decision is durable; the rollback leaves the dir in_doubt
        "finalize_journal_sync": (next(k for k in j if k > unl[0]), "after", True),
        "finalize_db_write": (fin_db_write, "after", True),
        "finalize_before_unlink": (unl[1], "before", True),
    }


class JournalBase(unittest.TestCase):
    POINTS = None

    @classmethod
    def setUpClass(cls):
        if JournalBase.POINTS is None:
            JournalBase.POINTS = put_points()

    def crashed_lab(self, point):
        k, when, decided = self.POINTS[point]
        lab = Lab()
        self.addCleanup(lab.cleanup)
        lab.inflight = lab.infile(b"charlie\n")
        lab.crash(["put", lab.dir, "c.txt", lab.inflight, "k-c"], k, when)
        self.assertTrue(os.path.exists(lab.journal), "no hot journal after kill at %s" % point)
        lab.decided = decided
        return lab

    def assert_acknowledged(self, lab):
        for p, data in lab.files.items():
            out = lab.outfile()
            r = lab.run("get", lab.dir, p, out)
            if data is None:
                self.assertEqual(r.error, "not_found", r)
            else:
                self.assertEqual(r.rc, 0, r)
                with open(out, "rb") as f:
                    self.assertEqual(f.read(), data, p)

    def finish_and_verify(self, lab):
        """Roll forward what was decided (operator repair only if in_doubt), retry, verify."""
        st = lab.ok("status").doc
        d = {x["id"]: x for x in st["dirs"]}[lab.dir]
        if lab.decided:
            self.assertEqual(d["state"], "in_doubt", d)
            rep = lab.ok("repair", lab.dir)
            self.assertIs(rep.doc.get("resolved_in_doubt"), True, rep)
        else:
            self.assertEqual((d["state"], d["generation"]), ("ok", lab.gen), d)
        r = lab.ok("put", lab.dir, "c.txt", lab.inflight, "k-c")
        self.assertEqual(r.doc["generation"], lab.gen + 1, r)
        self.assertEqual(r.doc["replayed"], lab.decided, r)
        lab.files["c.txt"] = b"charlie\n"
        self.assert_acknowledged(lab)
        chk = lab.ok("check")
        self.assertTrue(chk.doc.get("healthy"), chk)
        self.assertEqual(lab.integrity(), "ok")


class ReadOnlyFirstCommandTest(JournalBase):
    """Each read-only command, run first after the kill, works and recovers the journal."""

    def test_each_readonly_command_after_kill(self):
        for point in ("decision_db_write", "finalize_db_write", "finalize_before_unlink"):
            for cmd in ("status", "list", "get", "get_inflight", "preflight", "check"):
                with self.subTest(point=point, cmd=cmd):
                    lab = self.crashed_lab(point)
                    if cmd == "get":
                        r = lab.run("get", lab.dir, "b.txt", lab.outfile())
                    elif cmd == "get_inflight":
                        r = lab.run("get", lab.dir, "c.txt", lab.outfile())
                    elif cmd in ("list", "preflight"):
                        r = lab.run(cmd, lab.dir)
                    else:
                        r = lab.run(cmd)
                    self.assertNotEqual(r.error, "candidate_invalid", r)
                    if cmd == "preflight" and lab.decided:
                        self.assertEqual(r.error, "in_doubt", r)
                    elif cmd == "get_inflight":
                        self.assertEqual(r.error, "not_found", r)  # index is at G until roll-forward
                    else:
                        self.assertEqual(r.rc, 0, r)
                    self.assertIn("catalog_recovered", r.warnings, r)
                    self.assertFalse(os.path.exists(lab.journal), "journal left after recovery")
                    self.assertEqual(lab.integrity(), "ok")
                    again = lab.ok("status")
                    self.assertNotIn("catalog_recovered", again.warnings)
                    self.assert_acknowledged(lab)
                    self.finish_and_verify(lab)

    def test_every_transaction_point_recovers(self):
        for point in sorted(self.POINTS):
            with self.subTest(point=point):
                lab = self.crashed_lab(point)
                r = lab.run("status")
                self.assertEqual(r.rc, 0, r)
                if point.endswith("_journal_sync"):
                    # Killed right after the first journal sync: SQLite does not consider this
                    # journal hot (nothing to roll back yet), so read-only access works as is and
                    # the stale journal is left for the next read-write open.
                    self.assertNotIn("catalog_recovered", r.warnings)
                else:
                    self.assertIn("catalog_recovered", r.warnings)
                    self.assertFalse(os.path.exists(lab.journal))
                d = {x["id"]: x for x in r.doc["dirs"]}[lab.dir]
                self.assertEqual(d["state"], "in_doubt" if lab.decided else "ok", (point, d))
                self.assertEqual(d["generation"], lab.gen, d)
                self.assert_acknowledged(lab)
                self.finish_and_verify(lab)


class ConcurrentProcessesTest(JournalBase):
    """Many CLI processes (readers and writers) start together against one hot journal."""

    def test_concurrent_readers_and_writers(self):
        for point in ("decision_journal_sync", "decision_before_unlink", "finalize_db_write", "finalize_before_unlink"):
            for rep in range(3):
                with self.subTest(point=point, rep=rep):
                    lab = self.crashed_lab(point)
                    procs = []
                    for i in range(14):
                        kind = ("status", "list", "get", "preflight", "check", "get")[i % 6]
                        if kind == "get":
                            args = ("get", lab.dir, "a.txt", lab.outfile())
                        elif kind in ("list", "preflight"):
                            args = (kind, lab.dir)
                        else:
                            args = (kind,)
                        procs.append((kind, lab.popen(*args)))
                        if i == 6:  # writers in the middle of the burst
                            procs.append(("put", lab.popen("put", lab.dir, "w.txt", lab.infile(b"writer"), "k-w")))
                            procs.append(("delete", lab.popen("delete", lab.dir, "a.txt")))
                    results = []
                    for kind, p in procs:
                        out, err = p.communicate(timeout=120)
                        results.append((kind, Res(kind, p.returncode, out, err)))
                    recovered = 0
                    for kind, r in results:
                        self.assertNotEqual(r.error, "candidate_invalid", r)
                        recovered += "catalog_recovered" in r.warnings
                        if kind in ("put", "delete") or (kind == "preflight" and lab.decided):
                            allowed = (None, "in_doubt") if lab.decided else (None,)
                            self.assertIn(r.error, allowed, r)
                        elif kind == "get":
                            # the concurrent delete may run first; a.txt is then a tombstone
                            self.assertIn(r.error, (None, "not_found"), r)
                        else:
                            self.assertEqual(r.rc, 0, r)
                    self.assertLessEqual(recovered, 1, results)  # SQLite rolled back exactly once
                    self.assertFalse(os.path.exists(lab.journal))
                    self.assertEqual(lab.integrity(), "ok")
                    w = dict(results)
                    # Model what the writers did (they ran one at a time under the exclusive lock).
                    if w["put"].rc == 0:
                        lab.files["w.txt"] = b"writer"
                        lab.gen += 1
                    if w["delete"].rc == 0:
                        lab.files["a.txt"] = None
                        lab.gen += 1
                    if not lab.decided:
                        # the interrupted put never happened; generations moved on
                        st = {x["id"]: x for x in lab.ok("status").doc["dirs"]}[lab.dir]
                        self.assertEqual(st["generation"], lab.gen, st)
                        r = lab.ok("put", lab.dir, "c.txt", lab.inflight, "k-c")
                        self.assertFalse(r.doc["replayed"], r)
                        lab.files["c.txt"] = b"charlie\n"
                        self.assert_acknowledged(lab)
                        self.assertTrue(lab.ok("check").doc.get("healthy"))
                    else:
                        self.assertEqual(w["put"].error, "in_doubt", w["put"])
                        self.finish_and_verify(lab)


class GuardsTest(JournalBase):
    """Recovery never writes to anything but the live, writable, regular catalog file."""

    def test_corrupt_header_is_not_rewritten(self):
        lab = self.crashed_lab("finalize_db_write")
        with open(lab.db, "r+b") as f:
            f.write(b"NOT A DATABASE!!" * 6)
        before = lab.snapshot(lab.db, lab.journal)
        for args in (("status",), ("list", lab.dir), ("get", lab.dir, "a.txt", lab.outfile()),
                     ("preflight", lab.dir), ("check",)):
            r = lab.run(*args)
            self.assertNotEqual(r.rc, 0, r)
            self.assertEqual(r.error, "corrupt", r)
            self.assertEqual(lab.snapshot(lab.db, lab.journal), before, "bytes changed by %s" % args[0])

    def test_non_writable_database_is_not_modified(self):
        lab = self.crashed_lab("finalize_db_write")
        before = lab.snapshot(lab.db, lab.journal)
        os.chmod(lab.db, 0o444)
        r = lab.run("status")
        self.assertEqual((r.rc, r.error), (1, "io_error"), r)
        self.assertIn("not writable", r.doc["message"])
        self.assertEqual(lab.snapshot(lab.db, lab.journal), before)
        os.chmod(lab.db, 0o600)
        os.chmod(lab.state, 0o500)
        r = lab.run("get", lab.dir, "a.txt", lab.outfile())
        self.assertEqual(r.error, "io_error", r)
        self.assertEqual(lab.snapshot(lab.db, lab.journal), before)
        os.chmod(lab.state, 0o700)
        r = lab.run("status")
        self.assertEqual(r.rc, 0, r)
        self.assertIn("catalog_recovered", r.warnings)
        self.finish_and_verify(lab)

    def test_symlinked_journal_is_refused(self):
        lab = self.crashed_lab("finalize_db_write")
        elsewhere = os.path.join(lab.root, "elsewhere-journal")
        os.rename(lab.journal, elsewhere)
        os.symlink(elsewhere, lab.journal)
        before = lab.snapshot(lab.db, elsewhere)
        r = lab.run("status")
        self.assertEqual(r.error, "unsafe_path", r)
        self.assertEqual(lab.snapshot(lab.db, elsewhere), before)
        self.assertTrue(os.path.islink(lab.journal))

    def test_hard_linked_database_or_journal_is_refused(self):
        for which in ("db", "journal"):
            with self.subTest(link=which):
                lab = self.crashed_lab("finalize_db_write")
                other = os.path.join(lab.root, "other-name-of-" + which)
                os.link(lab.db if which == "db" else lab.journal, other)
                before = lab.snapshot(lab.db, lab.journal, other)
                for args in (("status",), ("get", lab.dir, "a.txt", lab.outfile())):
                    r = lab.run(*args)
                    self.assertEqual(r.error, "unsafe_path", r)
                    self.assertEqual(lab.snapshot(lab.db, lab.journal, other), before)
                os.unlink(other)
                r = lab.run("status")
                self.assertEqual(r.rc, 0, r)
                self.finish_and_verify(lab)

    def test_candidate_with_hot_journal_is_untouched(self):
        lab = self.crashed_lab("finalize_db_write")
        donor = self.crashed_lab("decision_db_write")
        cand = os.path.join(lab.root, "cand.db")
        shutil.copyfile(donor.db, cand)
        shutil.copyfile(donor.journal, cand + "-journal")
        before = lab.snapshot(cand, cand + "-journal")
        for args in (("status",), ("list", lab.dir), ("check",), ("get", lab.dir, "a.txt", lab.outfile())):
            self.assertEqual(lab.run(*args).rc, 0)
        r = lab.run("promote", cand)
        self.assertNotEqual(r.rc, 0, r)  # not a candidate (kind authoritative): refused
        self.assertEqual(lab.snapshot(cand, cand + "-journal"), before)
        self.finish_and_verify(lab)

    def test_lock_holder_yields_locked_not_candidate_invalid(self):
        import fcntl
        lab = self.crashed_lab("finalize_db_write")
        before = lab.snapshot(lab.db, lab.journal)
        fd = os.open(os.path.join(lab.state, "okdisk.lock"), os.O_RDWR)
        try:
            fcntl.flock(fd, fcntl.LOCK_SH)  # e.g. a long-running reader
            r = lab.run("status", env=lab.env(OKDISK_LOCK_TIMEOUT_MS="300"))
            self.assertEqual((r.rc, r.error), (4, "locked"), r)
            self.assertEqual(lab.snapshot(lab.db, lab.journal), before)
        finally:
            os.close(fd)
        r = lab.run("status")
        self.assertEqual(r.rc, 0, r)
        self.finish_and_verify(lab)

    def test_genuinely_corrupt_database_without_journal_unchanged_behaviour(self):
        lab = Lab()
        self.addCleanup(lab.cleanup)
        with open(lab.db, "r+b") as f:
            f.write(b"\0" * 100)
        before = lab.snapshot(lab.db)
        r = lab.run("status")
        self.assertNotEqual(r.rc, 0, r)
        self.assertNotIn("catalog_recovered", r.warnings)
        self.assertEqual(lab.snapshot(lab.db), before)


# ----------------------------------------------------------------------------------------------
# HTTP: the daemon serves reads and answers retries correctly after a crashed child, adminless
# ----------------------------------------------------------------------------------------------

def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


class Daemon:
    def __init__(self, lab):
        self.lab = lab
        self.svc = os.path.join(lab.root, "service")
        self.admin_port, self.user_port = free_port(), free_port()
        self.proc = None

    def start(self):
        log = open(os.path.join(self.lab.root, "daemon.log"), "ab")
        self.proc = subprocess.Popen([sys.executable, "-I", DAEMON, "--state", self.lab.state, "--cli", CLI,
                                      "--service-dir", self.svc, "--admin-port", str(self.admin_port),
                                      "--disk-reserve", "0", "--max-transfers", "32", "--log-level", "WARNING"],
                                     stdout=log, stderr=log, stdin=subprocess.DEVNULL, start_new_session=True)
        log.close()
        deadline = time.monotonic() + 20
        while time.monotonic() < deadline:
            assert self.proc.poll() is None, "daemon exited"
            try:
                socket.create_connection(("127.0.0.1", self.admin_port), 0.2).close()
                break
            except OSError:
                time.sleep(0.05)
        with open(os.path.join(self.svc, "admin.token")) as f:
            tok = f.read().strip()
        st, obj, hdr = self.req(self.admin_port, "POST", "/api/login", json.dumps({"token": tok}).encode(),
                                {"Content-Type": "application/json"})
        assert st == 200, obj
        self.admin_h = {"Cookie": hdr["set-cookie"].split(";")[0], "X-CSRF-Token": json.loads(obj)["csrf"],
                        "Content-Type": "application/json"}
        st, obj, _ = self.req(self.admin_port, "PUT", "/api/listener", json.dumps(
            {"enabled": True, "host": "127.0.0.1", "port": self.user_port, "max_upload_bytes": 1 << 20}).encode(),
            self.admin_h)
        assert st == 200, obj
        st, obj, _ = self.req(self.admin_port, "POST", "/api/tokens", json.dumps({"name": "t"}).encode(), self.admin_h)
        assert st == 201, obj
        self.user_h = {"Authorization": "Bearer " + json.loads(obj)["token"]}
        self.admin_calls = 0

    @staticmethod
    def req(port, method, path, body=None, headers=None):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
        try:
            conn.request(method, path, body=body, headers=headers or {})
            r = conn.getresponse()
            return r.status, r.read(), {k.lower(): v for k, v in r.getheaders()}
        finally:
            conn.close()

    def user(self, method, path, body=None, headers=None):
        h = dict(self.user_h)
        h.update(headers or {})
        return self.req(self.user_port, method, path, body, h)

    def admin(self, method, path, body=None):
        self.admin_calls += 1
        return self.req(self.admin_port, method, path, json.dumps(body).encode() if body is not None else None,
                        self.admin_h)

    def stop(self):
        if self.proc and self.proc.poll() is None:
            self.proc.send_signal(signal.SIGTERM)
            try:
                return self.proc.wait(timeout=60)
            except subprocess.TimeoutExpired:
                os.killpg(self.proc.pid, signal.SIGKILL)
                self.proc.wait()
                return "killed"
        return self.proc.returncode if self.proc else None


class AdminlessHttpRecoveryTest(JournalBase):
    def _scenario(self, point):
        """Crash first, then start a daemon: its first catalog access is a user-API read."""
        lab = self.crashed_lab(point)
        dm = Daemon(lab)
        self.addCleanup(dm.stop)
        dm.start()
        admin_before = dm.admin_calls
        fpath = "/v1/dirs/%s/files/%%s" % lab.dir
        # concurrent reads of acknowledged files, the very first catalog access after the crash
        errors = []

        def reader(p, data):
            try:
                st, body, _ = dm.user("GET", fpath % p)
                if data is None:
                    if st != 404:
                        errors.append((p, st, body[:200]))
                elif st != 200 or body != data:
                    errors.append((p, st, body[:200]))
            except Exception as exc:  # noqa: BLE001
                errors.append((p, repr(exc)))
        ths = [threading.Thread(target=reader, args=(p, d)) for _ in range(3) for p, d in lab.files.items()]
        for t in ths:
            t.start()
        for t in ths:
            t.join(60)
        self.assertEqual(errors, [])
        st, body, _ = dm.user("GET", "/v1/dirs/%s/files" % lab.dir)
        self.assertEqual(st, 200, body)
        listed = {f["path"]: f["sha256"] for f in json.loads(body)["files"]}
        self.assertEqual(listed, {p: sha(d) for p, d in lab.files.items() if d is not None})
        st, body, _ = dm.user("GET", fpath % "c.txt")
        self.assertEqual(st, 404, body)
        # the client retries its lost upload with the same key, several times, with no operator
        for attempt in range(3):
            st, body, hdr = dm.user("PUT", fpath % "c.txt", b"charlie\n", {"Idempotency-Key": "k-c"})
            self.assertNotEqual(st, 409, body)
            if lab.decided:
                self.assertEqual(st, 503, body)
                self.assertEqual(json.loads(body)["error"], "in_doubt")
                self.assertIn("retry-after", hdr)
            else:
                self.assertIn(st, (200, 201), body)
                res = json.loads(body)
                self.assertEqual(res["generation"], lab.gen + 1, res)
                self.assertEqual(res["replayed"], attempt > 0, res)
        self.assertEqual(dm.admin_calls, admin_before, "no admin call may be needed for the above")
        if lab.decided:
            # by design (FORMAT.md section 4) an in-doubt decision needs repair; prove nothing was lost
            st, job, _ = dm.admin("POST", "/api/repair", {"dir": lab.dir})
            self.assertEqual(st, 202, job)
            jid = json.loads(job)["id"]
            for _ in range(200):
                st, job, _ = dm.admin("GET", "/api/jobs/%s" % jid)
                if json.loads(job)["state"] != "running":
                    break
                time.sleep(0.05)
            self.assertEqual(json.loads(job)["state"], "succeeded", job)
            st, body, _ = dm.user("PUT", fpath % "c.txt", b"charlie\n", {"Idempotency-Key": "k-c"})
            self.assertEqual(st, 200, body)
            self.assertTrue(json.loads(body)["replayed"])
        st, body, _ = dm.user("GET", fpath % "c.txt")
        self.assertEqual((st, body), (200, b"charlie\n"))
        self.assertEqual(dm.stop(), 0)
        lab.files["c.txt"] = b"charlie\n"
        self.assert_acknowledged(lab)
        self.assertTrue(lab.ok("check").doc.get("healthy"))

    def test_reads_and_retries_without_admin(self):
        for point in ("decision_journal_sync", "decision_before_unlink", "finalize_db_write", "finalize_before_unlink"):
            with self.subTest(point=point):
                self._scenario(point)

    def test_crash_while_daemon_running(self):
        """The child dies while the daemon keeps serving (child-only kill)."""
        for point in ("decision_db_write", "finalize_db_write"):
            with self.subTest(point=point):
                k, when, decided = self.POINTS[point]
                lab = Lab()
                self.addCleanup(lab.cleanup)
                dm = Daemon(lab)
                self.addCleanup(dm.stop)
                dm.start()
                lab.inflight = lab.infile(b"charlie\n")
                lab.decided = decided
                lab.crash(["put", lab.dir, "c.txt", lab.inflight, "k-c"], k, when)
                self.assertTrue(os.path.exists(lab.journal))
                st, body, _ = dm.user("GET", "/v1/dirs/%s/files/b.txt" % lab.dir)
                self.assertEqual((st, body), (200, lab.files["b.txt"]))
                self.assertFalse(os.path.exists(lab.journal))
                st, body, _ = dm.user("PUT", "/v1/dirs/%s/files/c.txt" % lab.dir, b"charlie\n",
                                      {"Idempotency-Key": "k-c"})
                self.assertEqual(st, 503 if decided else 201, body)
                self.assertEqual(dm.stop(), 0)


if __name__ == "__main__":
    unittest.main()
