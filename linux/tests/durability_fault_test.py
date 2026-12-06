#!/usr/bin/env python3
"""Durability fault matrix for the real v2 okdiskctl, against isolated disposable stores.

Run from the repository root (needs a C compiler for the fault shim):

    make -f linux/core.mk core BUILD=build/fault
    OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/durability_fault_test.py -v
    # evidence (one JSON object per test; the file must not exist yet, it is created exclusively):
    #   D=$(mktemp -d); DFAULT_EVIDENCE=$D/faults.jsonl ...
    # Default is STRICT: a reproduced known release blocker is a FAILURE (nonzero exit), and so is
    # a missing okdiskctl / fault shim or running as root (no false greens). `make durability-fault`.
    # Report-only mode (blockers reported as skips, exit 0; NOT a pass): DFAULT_STRICT=0

Every scenario:
  * creates its own temporary root (stores, STATE, inputs, outputs) and deletes it afterwards;
  * never runs privileged operations, never fills a real filesystem: ENOSPC/EIO are injected by
    an LD_PRELOAD shim (durability_fault_shim.c) into exactly one okdiskctl subprocess and only
    for paths below one chosen directory; the shim logs every injected failure and each fault
    test asserts that its fault actually fired;
  * keeps the expected content outside the system under test (Python bytes + SHA-256), checks
    `get` output byte-for-byte, re-checks after subsequent writes, and re-checks after a fresh
    DB recovery (rebuild from the stores into a new candidate, promote into a NEW state dir).

Known release blockers are asserted as the correct behaviour and marked with @known_blocker:
by default (strict) a reproduced blocker FAILS the run. With DFAULT_STRICT=0 (report-only) it
shows up as a skip whose reason starts with "KNOWN RELEASE BLOCKER" until fixed (then the test
fails so the marker gets removed). See linux/testing/FAULTS.md for the matrix and evidence.
"""
import functools
import hashlib
import json
import os
import shutil
import sqlite3
import stat
import subprocess
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
CLI = os.path.abspath(os.environ.get("OKDISK_CLI") or os.path.join(HERE, "..", "..", "build", "okdiskctl"))
SHIM_SRC = os.path.join(HERE, "durability_fault_shim.c")
# Strict unless explicitly DFAULT_STRICT=0: reproduced data-loss / stale-success defects must not
# look green by default.
STRICT = os.environ.get("DFAULT_STRICT", "1") != "0"
EVIDENCE = []
_SHIM = {}


def sha(b):
    return hashlib.sha256(b).hexdigest()


def open_read(path):
    with open(path, "rb") as f:
        return f.read()


def blob(seed, n):
    """Deterministic, incompressible-looking bytes of length n."""
    out, i = bytearray(), 0
    while len(out) < n:
        out += hashlib.sha256(b"%s:%d" % (seed.encode(), i)).digest()
        i += 1
    return bytes(out[:n])


def shim_path():
    if "path" not in _SHIM:
        d = tempfile.mkdtemp(prefix="okdisk-dfault-shim-")
        so = os.path.join(d, "shim.so")
        cc = shutil.which(os.environ.get("CC", "cc")) or shutil.which("gcc") or shutil.which("clang")
        _SHIM["dir"] = d
        _SHIM["path"] = None
        if cc:
            p = subprocess.run([cc, "-shared", "-fPIC", "-O1", "-o", so, SHIM_SRC, "-ldl"], capture_output=True)
            if p.returncode == 0:
                _SHIM["path"] = so
            else:
                _SHIM["error"] = p.stderr.decode()
    return _SHIM["path"]


def tree(root, skip_quarantine=False):
    """relative path -> (type, size, sha256|None) for everything below root."""
    snap = {}
    for dp, dns, fns in os.walk(root):
        for n in dns + fns:
            p = os.path.join(dp, n)
            rel = os.path.relpath(p, root)
            st = os.lstat(p)
            dg = None
            if stat.S_ISREG(st.st_mode):
                with open(p, "rb") as f:
                    dg = sha(f.read())
            snap[rel] = (stat.S_IFMT(st.st_mode), st.st_size if dg else 0, dg)
    return snap


def known_blocker(fid, kind="KNOWN RELEASE BLOCKER"):
    """The test asserts the correct behaviour. When it fails with a message starting with
    'BLOCKER <fid>', the blocker is reported as a skip whose reason carries the evidence
    only with DFAULT_STRICT=0; by default (strict) it is a hard failure. Any other failure is a normal failure. When the
    blocker stops reproducing, the test fails so the marker gets removed."""
    def deco(fn):
        @functools.wraps(fn)
        def wrapper(self, *a, **kw):
            try:
                fn(self, *a, **kw)
            except AssertionError as ex:
                if not STRICT and str(ex).startswith("BLOCKER " + fid):
                    self.evidence(blocker=fid, blocker_message=str(ex))
                    raise unittest.SkipTest("%s reproduced: %s" % (kind, ex))
                raise
            if not STRICT:
                self.fail("known blocker %s no longer reproduces: remove @known_blocker" % fid)
        return wrapper
    return deco


class Rig:
    """One disposable root: stores s0..sN, STATE, inputs and outputs."""

    def __init__(self, tc, nstores=3):
        self.tc = tc
        self.root = tempfile.mkdtemp(prefix="okdisk-dfault-")
        self.state = os.path.join(self.root, "state")
        self.paths = []
        for i in range(nstores):
            p = os.path.join(self.root, "s%d" % i)
            os.mkdir(p)
            self.paths.append(p)
        self.ids = []
        self.n = 0
        self.flog = os.path.join(self.root, "fault.log")

    def cleanup(self):
        for dp, dns, fns in os.walk(self.root):
            for n in dns + fns:
                try:
                    os.chmod(os.path.join(dp, n), 0o700, follow_symlinks=False)
                except OSError:
                    pass
        shutil.rmtree(self.root, ignore_errors=True)

    # ---- CLI ----
    def run(self, *args, state=None, env=None, expect=None, fault=None):
        e = {k: v for k, v in os.environ.items()
             if not k.startswith(("OKDISK_", "DFAULT_")) and k != "LD_PRELOAD"}
        e["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
        if fault:
            so = shim_path()
            if not so:
                (self.tc.fail if STRICT else self.tc.skipTest)("fault shim unavailable: %s" % _SHIM.get("error", "no C compiler"))
            e["LD_PRELOAD"] = so
            e["DFAULT_LOG"] = self.flog
            for k, v in fault.items():
                e["DFAULT_" + k.upper()] = str(v)
        if env:
            e.update(env)
        argv = [CLI]
        st = self.state if state is None else state
        if st:
            argv += ["--state", st]
        argv += [str(a) for a in args]
        p = subprocess.run(argv, capture_output=True, timeout=120, env=e)
        out = [l for l in p.stdout.decode().splitlines() if l.strip()]
        self.tc.assertEqual(len(out), 1, "one JSON line expected: rc=%d out=%r err=%r" % (p.returncode, out, p.stderr))
        doc = json.loads(out[0])
        self.tc.assertEqual(doc["ok"], p.returncode == 0, doc)
        if expect is True:
            self.tc.assertTrue(doc["ok"], doc)
        elif expect is not None:
            self.tc.assertFalse(doc["ok"], doc)
            if isinstance(expect, (tuple, list, set)):
                self.tc.assertIn(doc["error"], expect, doc)
            else:
                self.tc.assertEqual(doc["error"], expect, doc)
        return doc

    def ok(self, *a, **kw):
        return self.run(*a, expect=True, **kw)

    def fault_lines(self, reset=True):
        try:
            with open(self.flog) as f:
                lines = [l.rstrip("\n") for l in f]
        except FileNotFoundError:
            lines = []
        if reset and os.path.exists(self.flog):
            os.unlink(self.flog)
        return lines

    # ---- setup ----
    def register_all(self):
        self.ids = [self.ok("register", p)["id"] for p in self.paths]
        return self.ids

    def path_of(self, sid):
        return self.paths[self.ids.index(sid)]

    def inp(self, data):
        self.n += 1
        p = os.path.join(self.root, "in-%d" % self.n)
        with open(p, "wb") as f:
            f.write(data)
        return p

    def put(self, d, path, data, key=None, **kw):
        return self.run("put", d, path, self.inp(data), *([key] if key else []), **kw)

    def outpath(self):
        self.n += 1
        od = os.path.join(self.root, "out")
        os.makedirs(od, exist_ok=True)
        return os.path.join(od, "o-%d" % self.n)

    def get(self, d, path, state=None, env=None, fault=None, out=None):
        out = out or self.outpath()
        doc = self.run("get", d, path, out, state=state, env=env, fault=fault)
        data = None
        if doc["ok"]:
            with open(out, "rb") as f:
                data = f.read()
            os.unlink(out)
        return doc, data

    def dirstat(self, d, state=None):
        for x in self.ok("status", state=state)["dirs"]:
            if x["id"] == d:
                return x
        raise KeyError(d)

    def members(self, d, state=None):
        return self.dirstat(d, state)["stores"]

    def obj(self, store_path, digest):
        return os.path.join(store_path, "objects", digest[:2], digest)

    def flip(self, path, offset=None):
        os.chmod(path, 0o600)
        size = os.path.getsize(path)
        off = size // 2 if offset is None else (offset if offset >= 0 else size + offset)
        with open(path, "r+b") as f:
            f.seek(off)
            b = f.read(1)
            f.seek(off)
            f.write(bytes([b[0] ^ 0x01]))  # single bit flip
        os.chmod(path, 0o400)

    def hide(self, p):
        os.rename(p, p + ".hidden")

    def unhide(self, p):
        os.rename(p + ".hidden", p)

    def restore_contents(self, dst, src):
        """Put a snapshot back in place while keeping dst's root inode (a restored backup)."""
        for n in os.listdir(dst):
            q = os.path.join(dst, n)
            if os.path.isdir(q) and not os.path.islink(q):
                for dp, dns, fns in os.walk(q):
                    for m in dns + fns:
                        os.chmod(os.path.join(dp, m), 0o700)
                shutil.rmtree(q)
            else:
                os.unlink(q)
        for n in os.listdir(src):
            s, t = os.path.join(src, n), os.path.join(dst, n)
            if os.path.isdir(s):
                shutil.copytree(s, t, symlinks=True)
            else:
                shutil.copy2(s, t)

    def snapshot_store(self, p, name):
        dst = os.path.join(self.root, "snap-" + name)
        shutil.copytree(p, dst, symlinks=True)
        return dst

    def stores_tree(self, paths=None):
        return {p: tree(p) for p in (paths or self.paths)}

    def db_integrity(self, db):
        cp = os.path.join(self.root, "dbcheck-%d.db" % time.monotonic_ns())
        shutil.copyfile(db, cp)
        try:
            con = sqlite3.connect(cp)
            r = con.execute("PRAGMA integrity_check").fetchone()[0]
            con.close()
            return r
        except sqlite3.DatabaseError as ex:
            return "error: %s" % ex
        finally:
            os.unlink(cp)

    def rebuild(self, paths, expect=True):
        self.n += 1
        cand = os.path.join(self.root, "cand-%d.db" % self.n)
        return cand, self.run("rebuild", cand, *paths, state="", expect=expect)

    def fresh_state(self):
        self.n += 1
        return os.path.join(self.root, "fresh-state-%d" % self.n)


class Base(unittest.TestCase):
    NSTORES = 3

    def setUp(self):
        if not os.access(CLI, os.X_OK):
            (self.fail if STRICT else self.skipTest)("okdiskctl not built: %s" % CLI)
        if hasattr(os, "geteuid") and os.geteuid() == 0:
            (self.fail if STRICT else self.skipTest)("refusing to run as root")
        self.r = Rig(self, self.NSTORES)
        self.exp = {}  # dir_id -> {path: bytes}  (external expectation)
        self._ev = {"test": self.id().split(".", 1)[1], "steps": []}

    def tearDown(self):
        EVIDENCE.append(self._ev)
        self.r.cleanup()

    def evidence(self, **kw):
        self._ev["steps"].append(kw)

    # ---- expectations ----
    def setup_dir(self, r=2, name="docs", files=None):
        if not self.r.ids:
            self.r.register_all()
        d = self.r.ok("mkdir", name, r)["id"]
        files = files if files is not None else {
            "small.txt": b"alpha\n",
            "big.bin": blob("big", 300 * 1024 + 17),   # multi-chunk (64 KiB read size)
            "dir/empty": b"",
        }
        self.exp[d] = {}
        for k, v in files.items():
            self.r.ok("put", d, k, self.r.inp(v))
            self.exp[d][k] = v
        return d

    def put_ok(self, d, path, data, key=None):
        doc = self.r.ok("put", d, path, self.r.inp(data), *([key] if key else []))
        self.assertEqual(doc["sha256"], sha(data))
        self.exp[d][path] = data
        return doc

    def delete_ok(self, d, path):
        doc = self.r.ok("delete", d, path)
        del self.exp[d][path]
        return doc

    def verify(self, d, state=None, allow_degraded=False, latest_unknown=False):
        """list == expectation exactly; every get returns the exact expected bytes."""
        lst = self.r.ok("list", d, state=state)
        listed = {f["path"]: f["sha256"] for f in lst["files"]}
        want = {k: sha(v) for k, v in self.exp[d].items()}
        self.assertEqual(listed, want, "list does not match the external expectation")
        self.assertEqual(lst["latest_unknown"], latest_unknown, lst)
        for k, v in self.exp[d].items():
            doc, data = self.r.get(d, k, state=state)
            self.assertTrue(doc["ok"], doc)
            self.assertEqual(data, v, "get %s returned wrong bytes" % k)
            self.assertEqual(doc["sha256"], sha(v))
            if not allow_degraded:
                self.assertFalse(doc["degraded"], doc)
        return lst

    def verify_on_stores(self, d, state=None):
        """Independent of the CLI's reads: every assigned store holds every expected object."""
        for sid in self.r.members(d, state):
            sp = self.r.path_of(sid)
            for k, v in self.exp[d].items():
                p = self.r.obj(sp, sha(v))
                self.assertTrue(os.path.isfile(p), "store %s lacks object of %s" % (sid, k))
                with open(p, "rb") as f:
                    self.assertEqual(sha(f.read()), sha(v), "store %s object of %s is not exact" % (sid, k))

    def check_healthy(self, state=None, healthy=True):
        doc = self.r.ok("check", state=state)
        self.assertEqual(doc["healthy"], healthy, doc)
        return doc

    def fresh_recovery(self, paths=None, want_state="ok", repair=False):
        """DB-less rebuild from the stores, promote into a brand-new STATE, verify everything."""
        paths = paths or self.r.paths
        cand, rb = self.r.rebuild(paths)
        states = {x["id"]: x["state"] for x in rb["dirs"]}
        for d in self.exp:
            self.assertEqual(states.get(d), want_state, rb)
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        if repair:
            for d in self.exp:
                self.r.ok("repair", d, state=st)
        for d in self.exp:
            self.verify(d, state=st, latest_unknown=(want_state == "partial"))
        if want_state == "ok":
            self.check_healthy(state=st)
        self.evidence(fresh_recovery=want_state, dirs=sorted(states.values()))
        return st

    def assert_fired(self, minimum=1):
        lines = self.r.fault_lines()
        self.assertGreaterEqual(len(lines), minimum, "the injected fault never fired")
        self.evidence(fault_fired=lines[:6], fault_count=len(lines))
        return lines


# ======================================================================================
# 1. Bitrot (one copy vs both copies), verified GET, scrub (check) and repair
# ======================================================================================
class BitrotTest(Base):
    def test_one_copy_flipped_bit_get_check_repair(self):
        d = self.setup_dir()
        m = self.r.members(d)
        big, small = self.exp[d]["big.bin"], self.exp[d]["small.txt"]
        # bit flip mid-file of big.bin on the FIRST member, last byte of small.txt on the second
        p_big = self.r.obj(self.r.path_of(m[0]), sha(big))
        p_small = self.r.obj(self.r.path_of(m[1]), sha(small))
        self.r.flip(p_big, offset=200 * 1024 + 3)
        self.r.flip(p_small, offset=-1)
        rotten = {m[0]: sha(open_read(p_big)), m[1]: sha(open_read(p_small))}
        doc, data = self.r.get(d, "big.bin")
        self.assertEqual(data, big)
        self.assertTrue(doc["degraded"])
        self.assertEqual(doc["failed_replicas"], [{"store": m[0], "reason": "hash_mismatch"}])
        self.assertEqual(doc["source_store"], m[1])
        doc, data = self.r.get(d, "small.txt")
        self.assertEqual(data, small)
        self.assertFalse(doc["degraded"], "first copy is fine: no fallback needed")
        self.evidence(get_one_copy_rotten=doc)
        chk = self.check_healthy(healthy=False)
        self.evidence(check_detects=json.dumps(chk)[:400])
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["complete"], rep)
        self.assertEqual(rep["objects_copied"], 2, rep)
        # the damaged copies were quarantined, not destroyed
        for sid in m:
            q = os.path.join(self.r.path_of(sid), "quarantine")
            self.assertEqual([sha(open_read(os.path.join(q, n))) for n in os.listdir(q)], [rotten[sid]],
                             "the damaged copy must be preserved byte-for-byte in quarantine/")
        self.check_healthy()
        self.verify(d)
        self.verify_on_stores(d)
        self.put_ok(d, "after.txt", b"written after repair")
        self.verify(d)
        self.fresh_recovery()

    def test_one_copy_rotten_db_lost_rebuild_then_repair(self):
        d = self.setup_dir()
        m = self.r.members(d)
        self.r.flip(self.r.obj(self.r.path_of(m[1]), sha(self.exp[d]["big.bin"])))
        os.unlink(os.path.join(self.r.state, "okdisk.db"))
        cand, rb = self.r.rebuild(self.r.paths)
        st = {x["id"]: x["state"] for x in rb["dirs"]}
        self.assertEqual(st[d], "needs_repair", rb)
        self.r.ok("promote", cand)
        self.verify(d, allow_degraded=True)
        self.r.put(d, "blocked", b"x", expect="replica_stale")
        self.r.ok("repair", d)
        self.check_healthy()
        self.put_ok(d, "after", b"after rebuild+repair")
        self.verify(d)
        self.fresh_recovery()

    def test_one_copy_truncated_or_missing(self):
        for mode in ("truncate0", "truncate_half", "unlink"):
            with self.subTest(mode=mode):
                self.r.cleanup()
                self.r = Rig(self, 3)
                self.exp = {}
                d = self.setup_dir()
                m = self.r.members(d)
                p = self.r.obj(self.r.path_of(m[0]), sha(self.exp[d]["big.bin"]))
                os.chmod(p, 0o600)
                if mode == "unlink":
                    os.unlink(p)
                else:
                    os.truncate(p, 0 if mode == "truncate0" else os.path.getsize(p) // 2)
                doc, data = self.r.get(d, "big.bin")
                self.assertEqual(data, self.exp[d]["big.bin"])
                self.assertTrue(doc["degraded"])
                self.assertEqual(doc["failed_replicas"][0]["reason"],
                                 "object_missing" if mode == "unlink" else "hash_mismatch")
                self.check_healthy(healthy=False)
                self.assertTrue(self.r.ok("repair", d)["complete"])
                self.verify(d)
                self.verify_on_stores(d)
                self.check_healthy()
                self.evidence(mode=mode, ok=True)

    def test_both_copies_rotten_refused_and_preserved(self):
        d = self.setup_dir()
        m = self.r.members(d)
        big = self.exp[d]["big.bin"]
        damaged = set()
        for i, sid in enumerate(m):
            p = self.r.obj(self.r.path_of(sid), sha(big))
            self.r.flip(p, offset=1000 + i)
            with open(p, "rb") as f:
                damaged.add(sha(f.read()))
        # a pre-existing output file must survive a refused read untouched
        out = self.r.outpath()
        with open(out, "wb") as f:
            f.write(b"precious user file")
        doc, data = self.r.get(d, "big.bin", out=out)
        self.assertFalse(doc["ok"])
        self.assertEqual(doc["error"], "replica_unavailable", doc)
        with open(out, "rb") as f:
            self.assertEqual(f.read(), b"precious user file")
        self.assertEqual(os.listdir(os.path.dirname(out)), [os.path.basename(out)], "tmp output left behind")
        self.evidence(get_both_rotten=doc)
        # other files are unaffected
        for k in ("small.txt", "dir/empty"):
            self.assertEqual(self.r.get(d, k)[1], self.exp[d][k])
        self.check_healthy(healthy=False)
        rep = self.r.ok("repair", d)
        self.assertFalse(rep["complete"], rep)
        self.evidence(repair_both_rotten=rep)
        # nothing destroyed: both damaged copies still exist somewhere on their stores
        found = set()
        for sid in m:
            for rel, (_, _, dg) in tree(self.r.path_of(sid)).items():
                if dg in damaged:
                    found.add(dg)
        self.assertEqual(found, damaged, "a damaged copy was deleted instead of preserved")
        # DB-less rebuild must not call the directory ok
        cand, rb = self.r.rebuild(self.r.paths)
        self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "needs_repair", rb)
        # re-putting the known-good bytes heals the path; then everything verifies
        self.put_ok(d, "big.bin", big)
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def _flip_record_field(self, path, field):
        """Flip one bit inside the value of `field` of a commit record (deterministic placement).
        'format': 'o'->'n' makes the record unparseable; 'time': a digit flips to another digit,
        so the record still parses and validates but no longer has its original hash."""
        raw = open_read(path)
        key = b'"%s":' % field.encode()
        i = raw.index(key) + len(key)
        i += 1 if raw[i:i + 1] == b'"' else 0
        if field == "time":
            i = raw.index(b"}", i) - 1  # last digit of the time value
        self.r.flip(path, offset=i)
        return raw

    def _rot_and_repair(self, field, which):
        d = self.setup_dir()
        m = self.r.members(d)
        self.put_ok(d, "later.txt", b"one more generation")
        g = self.r.dirstat(d)["generation"]
        gen = g if which == "head" else 2
        rec = os.path.join(self.r.path_of(m[1]), "dirs", d, "commits", "%020d.json" % gen)
        self._flip_record_field(rec, field)
        self.check_healthy(healthy=False)
        self.verify(d)  # reads are index-driven: still exact
        rotten = self.r.stores_tree()
        put = self.r.put(d, "x", b"must not land")
        if which == "head":
            self.assertFalse(put["ok"], put)
            self.assertEqual(self.r.stores_tree(), rotten, "a refused write changed store bytes")
        elif put["ok"]:
            self.exp[d]["x"] = b"must not land"
        # DB-less view of the same damage (copy of the stores; the originals stay untouched)
        os.makedirs(os.path.join(self.r.root, "copies"))
        copies = []
        for p in self.r.paths:
            c = os.path.join(self.r.root, "copies", os.path.basename(p))
            shutil.copytree(p, c, symlinks=True)
            copies.append(c)
        cand, rb = self.r.rebuild(copies, expect=None)
        rb_state = rb["ok"] and {x["id"]: x["state"] for x in rb["dirs"]}.get(d)
        rep = self.r.ok("repair", d)
        ev = {"field": field, "which": which, "put": put.get("error") or "ok",
              "repair_complete": rep["complete"],
              "repair_members": [(x["result"], x.get("error", "")[:90]) for x in rep["members"]],
              "dbless_rebuild_state": rb_state}
        self.evidence(**ev)
        return d, rep, ev

    def test_commit_record_rot_unparseable_is_repaired(self):
        for which in ("old", "head"):
            with self.subTest(which=which):
                self.r.cleanup()
                self.r = Rig(self, 3)
                self.exp = {}
                d, rep, ev = self._rot_and_repair("format", which)
                self.assertTrue(rep["complete"], rep)
                self.assertGreaterEqual(rep["records_copied"], 1, rep)
                self.assertIn(ev["dbless_rebuild_state"], ("needs_repair",), ev)
                self.check_healthy()
                self.put_ok(d, "after.txt", b"post repair")
                self.verify(d)
                self.verify_on_stores(d)
                self.fresh_recovery()

    def test_commit_record_rot_parseable_one_copy(self):
        """One bit of rot inside a still-valid commit record on ONE replica: the other replica and
        the authoritative index both hold the verified record, so repair should restore it."""
        outcomes = []
        for which in ("old", "head"):
            self.r.cleanup()
            self.r = Rig(self, 3)
            self.exp = {}
            d, rep, ev = self._rot_and_repair("time", which)
            self.verify(d)  # safety holds regardless: reads exact, nothing resurrected
            chk = self.r.ok("check")
            outcomes.append((which, ev, chk["healthy"]))
        bad = [(w, ev) for w, ev, healthy in outcomes if not ev["repair_complete"] or not healthy]
        if bad:
            self.fail("BLOCKER F3: a single bit flip inside a still-parseable commit record on one replica is "
                      "treated as divergent history: " + "; ".join(
                          "%s record -> put=%s, repair=%s, DB-less rebuild=%s" % (
                              w, ev["put"], ev["repair_members"][1], ev["dbless_rebuild_state"]) for w, ev in bad))

    def test_read_eio_one_and_both_copies(self):
        d = self.setup_dir()
        m = self.r.members(d)
        big = self.exp[d]["big.bin"]
        f0 = {"prefix": os.path.join(self.r.path_of(m[0]), "objects"), "op": "read", "errno": "EIO"}
        doc, data = self.r.get(d, "big.bin", fault=f0)
        self.assert_fired()
        self.assertEqual(data, big)
        self.assertEqual(doc["failed_replicas"], [{"store": m[0], "reason": "read_error"}])
        # both copies unreadable -> refused, no output
        f_all = {"prefix": self.r.root, "match": "/objects/", "op": "read", "errno": "EIO"}
        doc, data = self.r.get(d, "big.bin", fault=f_all)
        self.assert_fired()
        self.assertFalse(doc["ok"])
        self.assertEqual(doc["error"], "replica_unavailable")
        self.assertEqual(os.listdir(os.path.join(self.r.root, "out")), [], "partial output left")
        # check under a transient read error reports, without changing bytes
        before = self.r.stores_tree()
        chk = self.r.ok("check", fault=f0)
        self.assert_fired()
        self.assertFalse(chk["healthy"])
        self.assertEqual(self.r.stores_tree(), before)
        self.verify(d)

    def test_transient_read_eio_on_every_copy_during_repair(self):
        """A transient EIO on every replica while repair runs must not make good data unreadable
        once the fault clears."""
        d = self.setup_dir()
        f_all = {"prefix": self.r.root, "match": "/objects/", "op": "read", "errno": "EIO"}
        rep = self.r.run("repair", d, fault=f_all)
        self.assert_fired()
        self.evidence(repair_under_transient_eio=rep)
        # fault gone: the (never damaged) bytes must be readable again
        doc, data = self.r.get(d, "big.bin")
        if not doc["ok"]:
            q = sum(len(os.listdir(os.path.join(p, "quarantine"))) for p in self.r.paths
                    if os.path.isdir(os.path.join(p, "quarantine")))
            self.evidence(get_after=doc, quarantined_files=q)
            self.fail("BLOCKER F2: after a transient read EIO during repair every intact copy of big.bin "
                      "was moved to quarantine/ and get now fails with %s (%d files in quarantine, no CLI "
                      "path restores them)" % (doc["error"], q))
        self.verify(d)


# ======================================================================================
# 2. Wrong / missing store marker
# ======================================================================================
class MarkerTest(Base):
    def _marker(self, p):
        return os.path.join(p, "okdisk-store.json")

    def _assert_refused_without_side_effects(self, d, expect_reason, bad_path):
        st = {s["id"]: s for s in self.r.ok("status")["stores"]}
        bad = [s for s in st.values() if s["path"] == bad_path][0]
        self.assertFalse(bad["online"])
        self.assertEqual(bad["reason"], expect_reason)
        before = self.r.stores_tree()
        doc = self.r.put(d, "new.txt", b"must not land anywhere", expect="replica_unavailable")
        self.r.run("delete", d, "small.txt", expect="replica_unavailable")
        self.r.run("preflight", d, expect="replica_unavailable")
        self.r.run("cleanup-plan", expect=("replica_unavailable", "refused", "conflict"))
        self.assertEqual(self.r.stores_tree(), before, "a refused write changed bytes on some store")
        self.verify(d, allow_degraded=True)
        self.evidence(reason=expect_reason, put=doc)

    def test_marker_missing(self):
        d = self.setup_dir()
        p = self.r.path_of(self.r.members(d)[0])
        saved = open(self._marker(p), "rb").read()
        os.unlink(self._marker(p))
        self._assert_refused_without_side_effects(d, "marker_missing", p)
        self.assertFalse(os.path.exists(self._marker(p)), "marker was silently re-created")
        _, rb = self.r.rebuild(self.r.paths, expect=None)
        self.assertFalse(rb["ok"], "rebuild must refuse a store path without a marker: %r" % rb)
        self.evidence(rebuild_without_marker=rb["error"])
        with open(self._marker(p), "wb") as f:
            f.write(saved)
        self.put_ok(d, "new.txt", b"lands once the marker is back")
        self.verify(d)
        self.fresh_recovery()

    def test_marker_wrong_variants(self):
        variants = ("swapped", "foreign_catalog", "invalid_json", "empty_file")
        for v in variants:
            with self.subTest(variant=v):
                self.r.cleanup()
                self.r = Rig(self, 3)
                self.exp = {}
                d = self.setup_dir()
                m = self.r.members(d)
                p0, p1 = self.r.path_of(m[0]), self.r.path_of(m[1])
                saved0, saved1 = open(self._marker(p0), "rb").read(), open(self._marker(p1), "rb").read()
                for q in (p0, p1):
                    os.chmod(self._marker(q), 0o600)
                if v == "swapped":
                    open(self._marker(p0), "wb").write(saved1)
                    open(self._marker(p1), "wb").write(saved0)
                    reason = "store_id_mismatch"
                elif v == "foreign_catalog":
                    other = Rig(self, 1)
                    try:
                        other.register_all()
                        open(self._marker(p0), "wb").write(open(self._marker(other.paths[0]), "rb").read())
                    finally:
                        other.cleanup()
                    reason = "catalog_mismatch"  # store_id differs too; either reason is a refusal
                else:
                    open(self._marker(p0), "wb").write(b"{not json" if v == "invalid_json" else b"")
                    reason = "marker_invalid"
                st = {s["path"]: s for s in self.r.ok("status")["stores"]}
                self.assertFalse(st[p0]["online"])
                self.assertIn(st[p0]["reason"], (reason, "store_id_mismatch", "catalog_mismatch", "marker_invalid"))
                before = self.r.stores_tree()
                self.r.put(d, "new.txt", b"no", expect="replica_unavailable")
                self.assertEqual(self.r.stores_tree(), before)
                if v == "swapped":
                    # both members wrong: nothing readable, nothing guessed
                    doc, _ = self.r.get(d, "small.txt")
                    self.assertEqual(doc.get("error"), "replica_unavailable", doc)
                else:
                    self.verify(d, allow_degraded=True)
                open(self._marker(p0), "wb").write(saved0)
                open(self._marker(p1), "wb").write(saved1)
                self.put_ok(d, "new.txt", b"after marker restore")
                self.verify(d)
                self.fresh_recovery()
                self.evidence(variant=v, reason=st[p0]["reason"])

    def test_bare_mountpoint_never_written(self):
        d = self.setup_dir()
        p = self.r.path_of(self.r.members(d)[1])
        self.r.hide(p)
        os.mkdir(p)  # the unmounted mountpoint
        self.r.put(d, "x", b"must not go to the root fs", expect="replica_unavailable")
        doc, data = self.r.get(d, "big.bin")
        self.assertEqual(data, self.exp[d]["big.bin"])
        self.assertTrue(doc["degraded"])
        rep = self.r.run("repair", d)
        cp = self.r.run("cleanup-plan")
        self.assertFalse(cp["ok"], "cleanup must refuse a partial view: %r" % cp)
        self.evidence(repair_with_bare_mountpoint=rep.get("complete", rep.get("error")), cleanup=cp["error"])
        self.assertEqual(os.listdir(p), [], "something was written into the bare mountpoint")
        os.rmdir(p)
        self.r.unhide(p)
        self.put_ok(d, "x", b"after remount")
        self.verify(d)
        self.fresh_recovery()


# ======================================================================================
# 3. Stale replicas: after deletion, after rebalance
# ======================================================================================
class StaleReplicaTest(Base):
    def test_stale_snapshot_after_delete_cannot_resurrect(self):
        d = self.setup_dir()
        m = self.r.members(d)
        sp = self.r.path_of(m[1])
        snap = self.r.snapshot_store(sp, "m1")
        old_small = self.exp[d]["small.txt"]
        self.delete_ok(d, "small.txt")
        self.put_ok(d, "big.bin", blob("big-v2", 70000))
        self.r.restore_contents(sp, snap)  # member 1 rolled back in place (same root inode)
        before = self.r.stores_tree()
        self.r.put(d, "x", b"no", expect="replica_stale")
        self.assertEqual(self.r.stores_tree(), before)
        doc, _ = self.r.get(d, "small.txt")
        self.assertEqual(doc["error"], "not_found", "deleted file resurrected: %r" % doc)
        self.verify(d, allow_degraded=True)
        self.check_healthy(healthy=False)
        # the stale store alone: a rebuild may only claim 'verified at G, latest unknown'
        cand, rb = self.r.rebuild([sp])
        x = [y for y in rb["dirs"] if y["id"] == d][0]
        self.assertEqual(x["state"], "partial", rb)
        self.assertTrue(x["latest_unknown"])
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        lst = self.r.ok("list", d, state=st)
        self.assertTrue(lst["latest_unknown"])
        self.assertIn("small.txt", [f["path"] for f in lst["files"]])  # visible, but flagged unknown
        self.r.put(d, "y", b"no", state=st, expect="read_only")
        self.evidence(stale_alone_rebuild=x)
        # all stores (stale one included): head wins, deletion holds
        self.r.ok("repair", d)
        self.check_healthy()
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()
        self.assertNotIn("small.txt", self.exp[d])

    def _rebalance_setup(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        return d, m, spare

    def test_stale_old_store_after_rebalance_while_missing(self):
        d, m, spare = self._rebalance_setup()
        old = m[1]
        op = self.r.path_of(old)
        self.r.hide(op)
        rb = self.r.ok("rebalance", d, old, spare)
        self.assertFalse(rb["old_store_fenced"])
        self.delete_ok(d, "small.txt")
        self.put_ok(d, "big.bin", blob("big-v2", 90000))
        self.r.unhide(op)  # stale, unfenced old replica comes back
        doc, _ = self.r.get(d, "small.txt")
        self.assertEqual(doc["error"], "not_found", doc)
        self.verify(d)
        # rebuilds that include the stale store but miss a current member cannot claim 'ok'
        for subset, label in (([op], "old only"), ([self.r.path_of(m[0]), op], "survivor+old"),
                              ([op, self.r.path_of(spare)], "old+new")):
            cand, rbd = self.r.rebuild(subset)
            got = {x["id"]: x for x in rbd["dirs"]}.get(d)
            self.evidence(subset=label, state=got and got["state"], gen=got and got["generation"])
            if label == "old only":
                self.assertIsNotNone(got)
                self.assertNotEqual(got["state"], "ok", rbd)
                self.assertTrue(got["latest_unknown"], rbd)
            elif label == "survivor+old":
                self.assertEqual(got["state"], "partial", rbd)
            else:
                self.assertIn(got["state"], ("partial",), rbd)
        chk = self.r.ok("check")
        self.evidence(check_unfenced=json.dumps(chk)[:300])
        rep = self.r.ok("repair", d)
        self.assertEqual(rep["retired_fenced"], 1, rep)
        self.assertTrue(os.path.exists(os.path.join(op, "dirs", d, "retired.json")))
        cand, rbd = self.r.rebuild([op])
        got = {x["id"]: x for x in rbd["dirs"]}.get(d)
        self.assertTrue(got is None or got["state"] != "ok", rbd)
        self.check_healthy()
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()

    def test_stale_old_store_after_rebalance_fenced(self):
        d, m, spare = self._rebalance_setup()
        old = m[0]
        snap = self.r.snapshot_store(self.r.path_of(old), "old")
        rb = self.r.ok("rebalance", d, old, spare)
        self.assertTrue(rb["old_store_fenced"])
        self.put_ok(d, "small.txt", b"v2 after rebalance")
        self.verify(d)
        op = self.r.path_of(old)
        cand, rbd = self.r.rebuild([op])
        got = {x["id"]: x for x in rbd["dirs"]}.get(d)
        self.assertTrue(got is None or (got["state"] != "ok" and got["latest_unknown"]), rbd)
        # old store rolled back to its pre-rebalance snapshot (fence lost) + one survivor missing:
        self.r.restore_contents(op, snap)
        cand, rbd = self.r.rebuild([op, self.r.path_of(m[1])])
        got = {x["id"]: x for x in rbd["dirs"]}[d]
        self.evidence(rolled_back_old_plus_survivor=got)
        self.assertNotEqual(got["state"], "ok",
                            "a rolled-back old store + survivor claimed 'ok' at a stale generation: %r" % got)
        # F4 (fixed): the live catalog recorded the retiree as fenced; its check must still notice that
        # the rolled-back store lost its retired.json (a fresh DB-less recovery notices it too).
        live_chk = self.r.ok("check")
        self.evidence(live_check_after_fence_lost=live_chk["healthy"])
        self.assertFalse(live_chk["healthy"], "live check missed the retiree's lost fence (F4)")
        lost = [r for x in live_chk["dirs"] if x["id"] == d for r in x["retired"] if r["store"] == old]
        self.assertTrue(lost and lost[0]["fenced"] and not lost[0]["fence_present"], lost)
        self.verify(d)
        cand, rbd = self.r.rebuild(self.r.paths)
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        fresh_chk = self.r.ok("check", state=st)
        self.assertFalse(fresh_chk["healthy"], "fresh recovery must flag the unfenced rolled-back retiree")
        self.evidence(fresh_check_flags_unfenced=[r for x in fresh_chk["dirs"] for r in x.get("retired", [])])
        self.fresh_recovery(paths=[self.r.path_of(m[1]), self.r.path_of(spare), op], repair=True)
        self.assertTrue(os.path.exists(os.path.join(op, "dirs", d, "retired.json")), "repair re-fenced the retiree")


# ======================================================================================
# 4. DB loss and corruption
# ======================================================================================
class DatabaseTest(Base):
    def _db(self, state=None):
        return os.path.join(state or self.r.state, "okdisk.db")

    def test_complete_db_loss_recover_by_rebuild(self):
        d = self.setup_dir()
        k = self.put_ok(d, "keyed.txt", b"idempotent", key="key-1")
        os.unlink(self._db())
        st = self.r.ok("status")
        self.assertFalse(st.get("initialized", True), st)
        self.r.put(d, "x", b"no", expect=("not_initialized", "not_found"))
        before = self.r.stores_tree()
        for p in self.r.paths:  # re-registering into a fresh catalog must be refused, bytes unchanged
            self.r.run("register", p, expect=("exists", "unsafe_path", "conflict", "refused"))
        self.assertEqual(self.r.stores_tree(), before)
        # the empty catalog the register attempts may have created must not hide the stores
        if os.path.exists(self._db()):
            os.unlink(self._db())
        cand, rb = self.r.rebuild(self.r.paths)
        self.assertTrue(rb["complete"], rb)
        self.r.ok("promote", cand)
        self.verify(d)
        rep = self.r.ok("put", d, "keyed.txt", self.r.inp(b"idempotent"), "key-1")
        self.assertTrue(rep["replayed"], rep)
        self.assertEqual(rep["generation"], k["generation"])
        g = self.r.dirstat(d)["generation"]
        self.assertEqual(self.put_ok(d, "after", b"after recovery")["generation"], g + 1)
        self.check_healthy()
        self.verify(d)
        self.fresh_recovery()

    def test_db_loss_with_member_missing_is_sticky_partial(self):
        d = self.setup_dir()
        m = self.r.members(d)
        hp = self.r.path_of(m[1])
        os.unlink(self._db())
        self.r.hide(hp)
        avail = [p for p in self.r.paths if p != hp]
        cand, rb = self.r.rebuild(avail)
        x = {y["id"]: y for y in rb["dirs"]}[d]
        self.assertEqual(x["state"], "partial")
        self.r.ok("promote", cand)
        self.verify(d, allow_degraded=True, latest_unknown=True)
        self.r.put(d, "x", b"no", expect="read_only")
        self.r.unhide(hp)
        self.assertEqual(self.r.dirstat(d)["state"], "partial", "partial must be sticky")
        self.r.put(d, "x", b"no", expect="read_only")
        cand, rb = self.r.rebuild(self.r.paths)
        self.r.ok("promote", cand)
        self.assertEqual(self.r.dirstat(d)["state"], "ok")
        self.put_ok(d, "x", b"after full rebuild")
        self.verify(d)
        self.fresh_recovery()

    def _corrupt_db_matrix(self, mutate, label):
        """Each case starts from the same pristine stores + DB (restored in place afterwards), so
        cases are independent. Safety properties are asserted; availability is recorded."""
        d = self.setup_dir()
        self.put_ok(d, "more/one", blob("one", 5000))
        self.delete_ok(d, "dir/empty")
        good_db = open_read(self._db())
        pristine = {p: self.r.snapshot_store(p, "pristine-" + os.path.basename(p)) for p in self.r.paths}
        live = {sha(v) for v in self.exp[d].values()}
        want = {k: sha(v) for k, v in self.exp[d].items()}
        results, violations = [], []
        npages = len(good_db) // 4096
        for name, fn in mutate(npages):
            with open(self._db(), "wb") as f:
                f.write(fn(good_db))
            row = {"case": name, "integrity": self.r.db_integrity(self._db()).splitlines()[-1][:50]}
            # reads: either an error, or exactly the expected bytes; never a wrong success
            row["get"] = []
            for k, v in self.exp[d].items():
                doc, data_ = self.r.get(d, k)
                if doc["ok"] and data_ != v:
                    violations.append("%s: get %s returned wrong bytes" % (name, k))
                row["get"].append(doc["ok"] or doc["error"])
            doc, _ = self.r.get(d, "dir/empty")
            if doc["ok"]:
                violations.append("%s: deleted dir/empty served as present" % name)
            lst = self.r.run("list", d)
            row["list"] = lst["ok"] or lst["error"]
            if lst["ok"]:
                listed = {f["path"]: f["sha256"] for f in lst["files"]}
                if listed != want:
                    row["list_silently_wrong"] = {"missing": sorted(set(want) - set(listed)),
                                                  "extra": sorted(set(listed) - set(want))}
            st = self.r.run("status")
            row["status"] = st["ok"] and [x["state"] for x in st["dirs"]] or st.get("error")
            put = self.r.put(d, "probe", b"probe")
            row["put"] = put["ok"] or put["error"]
            chk = self.r.run("check")
            row["check"] = chk.get("healthy") if chk["ok"] else chk["error"]
            cp = self.r.run("cleanup-plan")
            row["cleanup_plan"] = len(cp["items"]) if cp["ok"] else cp["error"]
            if cp["ok"]:
                planned = {os.path.basename(i["path"]) for i in cp["items"] if i["kind"] == "object"}
                if live & planned:
                    violations.append("%s: cleanup planned live objects %s" % (name, sorted(live & planned)))
                app = self.r.run("cleanup-apply", cp["plan_id"])
                row["cleanup_apply"] = app["ok"] or app["error"]
                # with the good DB back (stores as left by the corrupt-DB run): every live object present?
                with open(self._db(), "wb") as f:
                    f.write(good_db)
                for sid in self.r.members(d):
                    for k, v in self.exp[d].items():
                        if not os.path.isfile(self.r.obj(self.r.path_of(sid), sha(v))):
                            violations.append("%s: live object of %s gone from store %s after cleanup" % (name, k, sid))
            results.append(row)
            # reset: pristine stores (same root inodes) and the good DB
            for p, snap in pristine.items():
                self.r.restore_contents(p, snap)
            with open(self._db(), "wb") as f:
                f.write(good_db)
            if os.path.exists(self._db() + "-journal"):
                os.unlink(self._db() + "-journal")
        self.evidence(label=label, pages=npages, results=results, violations=violations)
        if violations:
            self.fail("BLOCKER F5: safety violated under okdisk.db page corruption: %s" % "; ".join(violations[:4]))
        self.verify(d)
        self.check_healthy()
        # recovery from the stores alone always yields the external expectation
        os.unlink(self._db())
        cand, rb = self.r.rebuild(self.r.paths)
        self.r.ok("promote", cand)
        self.verify(d)
        self.check_healthy()
        self.fresh_recovery()
        return results

    def test_db_partial_corruption_every_page(self):
        def page_random(i):
            def f(db):
                b = bytearray(db)
                b[i * 4096:(i + 1) * 4096] = blob("page%d" % i, 4096)
                return bytes(b[:len(db)])
            return f

        def page_zero_tail(i):
            def f(db):
                b = bytearray(db)
                b[i * 4096 + 100:(i + 1) * 4096] = b"\x00" * (4096 - 100)  # zeroed sector run
                return bytes(b[:len(db)])
            return f

        def mutate(npages):
            yield "header", lambda db: b"\x00" * 100 + db[100:]
            for i in range(1, npages):
                yield "page%d_random" % i, page_random(i)
            for i in range(1, npages):
                yield "page%d_zero_tail" % i, page_zero_tail(i)
            yield "truncated_half", lambda db: db[: (len(db) // 8192) * 4096]
            yield "truncated_zero", lambda db: b""
        results = self._corrupt_db_matrix(mutate, "page corruption")
        self.evidence(silently_wrong_list_cases=[r["case"] for r in results if "list_silently_wrong" in r],
                      put_accepted_on_corrupt_db=[r["case"] for r in results if r["put"] is True],
                      cleanup_ran_on_corrupt_db=[r["case"] for r in results if isinstance(r["cleanup_plan"], int)])

    def _table_page(self, table):
        cp = os.path.join(self.r.root, "pagemap.db")
        shutil.copyfile(self._db(), cp)
        con = sqlite3.connect(cp)
        try:
            return con.execute("SELECT rootpage FROM sqlite_master WHERE name=?", (table,)).fetchone()[0]
        finally:
            con.close()
            os.unlink(cp)

    def _f5_scenario(self, variant):
        """Returns the evidence dict; ev['lost'] lists files whose bytes are gone for good."""
        self.r.register_all()
        d = self.r.ok("mkdir", "docs", 2)["id"]
        self.exp[d] = {}
        page = self._table_page("sqlite_autoindex_entries_1")  # PRIMARY KEY(dir_id, path) index
        old_page = open_read(self._db())[(page - 1) * 4096:page * 4096]  # still empty: no files yet
        for k, v in {"small.txt": b"alpha\n", "big.bin": blob("big", 300 * 1024 + 17),
                     "more/one": blob("one", 5000)}.items():
            self.put_ok(d, k, v)
        live = {k: sha(v) for k, v in self.exp[d].items()}
        raw = bytearray(open_read(self._db()))
        if variant == "lost_write":  # the page silently reverts to its earlier (valid, empty) version
            raw[(page - 1) * 4096:page * 4096] = old_page
        else:                        # a zeroed run after the page header (torn / zeroed sectors)
            raw[(page - 1) * 4096 + 100:page * 4096] = b"\x00" * (4096 - 100)
        with open(self._db(), "wb") as f:
            f.write(raw)
        ev = {"variant": variant, "index_rootpage": page,
              "integrity": self.r.db_integrity(self._db()).splitlines()[-1][:80]}
        lst = self.r.run("list", d)
        ev["list"] = [x["path"] for x in lst["files"]] if lst["ok"] else lst["error"]
        ev["get_small"] = self.r.get(d, "small.txt")[0].get("error", "ok")
        ev["status_state"] = self.r.dirstat(d)["state"]
        ev["check_healthy"] = self.r.run("check").get("healthy")
        put = self.r.put(d, "new.txt", b"written onto a corrupt index")
        ev["put"] = put["ok"] or put["error"]
        if put["ok"]:
            self.exp[d]["new.txt"] = b"written onto a corrupt index"
        plan = self.r.run("cleanup-plan")
        ev["plan"] = len(plan["items"]) if plan["ok"] else "%s: %s" % (plan["error"], plan["message"][:120])
        if plan["ok"]:
            planned = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
            ev["planned_live"] = sorted(k for k, h in live.items() if h in planned)
            ev["apply"] = self.r.run("cleanup-apply", plan["plan_id"]).get("moved_to_trash")
            plan2 = self.r.run("cleanup-plan")  # second plan + apply purges the trash of the first
            if plan2["ok"]:
                ev["purge"] = self.r.run("cleanup-apply", plan2["plan_id"]).get("purged")
        # recovery from the stores alone; then look for the expected bytes anywhere on any store
        os.unlink(self._db())
        cand, rb = self.r.rebuild(self.r.paths)
        ev["rebuild_state"] = {x["id"]: x["state"] for x in rb["dirs"]}.get(d)
        self.r.ok("promote", cand)
        rep = self.r.run("repair", d)
        ev["repair_complete"] = rep.get("complete", rep.get("error"))
        lost = []
        for k, h in live.items():
            found = any(dg == h for p in self.r.paths for (_, _, dg) in tree(p).values())
            doc, data = self.r.get(d, k)
            if not found or not doc["ok"] or data != self.exp[d][k]:
                lost.append("%s (bytes on any store: %s, get: %s)" % (k, found, doc.get("error", "ok")))
        ev["lost"] = lost
        self.evidence(**ev)
        return d, ev

    def test_db_entries_index_page_fault_cleanup_destroys_live_data(self):
        """One page of okdisk.db (the entries primary-key index) silently reverting to an older
        version (lost/misdirected write, volatile write cache) or zeroed: SQLite has no page
        checksums and the core runs no integrity check outside promote. Index-driven commands may
        then miss live files; cleanup must still never trash and purge live objects."""
        bad = []
        for variant in ("lost_write", "zeroed"):
            if self.r.ids:
                self.r.cleanup()
                self.r = Rig(self, 3)
                self.exp = {}
            d, ev = self._f5_scenario(variant)
            if ev["lost"]:
                bad.append(ev)
            else:
                self.verify(d)
        if bad:
            self.fail("BLOCKER F5: " + " || ".join(
                "%s page %d of okdisk.db: list=%r, status=%s, check healthy=%r, put=%r, cleanup planned live %r, "
                "purged=%r; after DB-less recovery permanently lost: %s" % (
                    ev["variant"], ev["index_rootpage"], ev["list"], ev["status_state"], ev["check_healthy"],
                    ev["put"], ev.get("planned_live"), ev.get("purge"), "; ".join(ev["lost"])) for ev in bad))

    def test_db_rolled_back_to_older_copy_serves_stale_success(self):
        """A STATE DB restored from an older copy (e.g. STATE/backups/ written by promote, or a
        file-level backup) must not serve superseded bytes / deleted files as current."""
        d = self.setup_dir()
        old_db = open(self._db(), "rb").read()
        self.put_ok(d, "small.txt", b"v2: newer content")
        self.delete_ok(d, "big.bin")
        with open(self._db(), "wb") as f:
            f.write(old_db)
        # writes and cleanup are fenced (good)
        before = self.r.stores_tree()
        self.r.put(d, "x", b"no", expect=("conflict", "replica_stale"))
        self.r.run("cleanup-plan", expect="conflict")
        self.assertEqual(self.r.stores_tree(), before)
        chk = self.r.ok("check")
        self.assertFalse(chk["healthy"], chk)
        # recovery path works: rebuild + promote over the stale DB
        doc_small, data_small = self.r.get(d, "small.txt")
        doc_big, data_big = self.r.get(d, "big.bin")
        status_dir = self.r.dirstat(d)
        self.evidence(stale_get_small=doc_small, stale_get_big=doc_big, status=status_dir)
        cand, rb = self.r.rebuild(self.r.paths)
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        self.verify(d, state=st)
        # the property under test (asserted last so the evidence above is always collected)
        stale = []
        if doc_small["ok"] and data_small != self.exp[d]["small.txt"] and not doc_small.get("latest_unknown"):
            stale.append("small.txt served superseded bytes as current (ok, degraded=%s, latest_unknown=%s)"
                         % (doc_small["degraded"], doc_small["latest_unknown"]))
        if doc_big["ok"] and not doc_big.get("latest_unknown"):
            stale.append("deleted big.bin served as present (ok, latest_unknown=false)")
        if stale:
            self.fail("BLOCKER F1: rolled-back STATE DB: " + "; ".join(stale))

    def test_db_from_other_catalog(self):
        d = self.setup_dir()
        other = Rig(self, 1)
        try:
            other.register_all()
            other.ok("mkdir", "docs", 1)
            shutil.copyfile(os.path.join(other.state, "okdisk.db"), self._db())
        finally:
            other.cleanup()
        before = self.r.stores_tree()
        self.r.get(d, "small.txt")  # not_found in that catalog
        for p in self.r.paths:
            self.r.run("register", p, expect=("exists", "unsafe_path", "conflict"))
        self.r.run("cleanup-plan")
        self.assertEqual(self.r.stores_tree(), before)
        cand, rb = self.r.rebuild(self.r.paths)
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        self.verify(d, state=st)
        # promoting over the foreign live DB is refused
        self.r.run("promote", cand, expect=("regression_refused", "conflict", "refused", "candidate_invalid"))


# ======================================================================================
# 5. Cleanup safety
# ======================================================================================
class CleanupTest(Base):
    def _plan_apply(self, state=None):
        plan = self.r.ok("cleanup-plan", state=state)
        for it in plan["items"]:
            self.assertNotIn(it["path"].split("/")[0], ("quarantine", "dirs") if it["kind"] == "object" else ("quarantine",))
            self.assertFalse(it["path"].startswith(("quarantine/", "okdisk-store")), it)
            self.assertNotIn("/commits/", it["path"], it)
        app = self.r.ok("cleanup-apply", plan["plan_id"], state=state)
        return plan, app

    def test_cleanup_after_mixed_faults_keeps_every_live_byte(self):
        d = self.setup_dir()
        d1 = self.setup_dir(r=1, name="solo", files={"s.bin": blob("solo", 100000)})
        m = self.r.members(d)
        # superseded + deleted objects (legit garbage)
        self.put_ok(d, "small.txt", b"small v2")
        self.delete_ok(d, "dir/empty")
        # bitrot repaired -> quarantine
        self.r.flip(self.r.obj(self.r.path_of(m[0]), sha(self.exp[d]["big.bin"])))
        self.r.ok("repair", d)
        # an aborted put (ENOSPC on member 1 tmp) leaves leftovers on member 0
        self.r.put(d, "aborted", blob("aborted", 200000),
                   fault={"prefix": os.path.join(self.r.path_of(m[1]), "tmp"), "op": "write", "bytes": 65536})
        self.assert_fired()
        live = {sha(v) for dd in self.exp.values() for v in dd.values()}
        quarantine_before = {p: tree(os.path.join(p, "quarantine")) for p in self.r.paths
                             if os.path.isdir(os.path.join(p, "quarantine"))}
        plan, app = self._plan_apply()
        planned = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        self.assertFalse(planned & live, "cleanup planned a live object")
        self.assertIn(sha(b"alpha\n"), planned, "superseded object should be garbage")
        self.evidence(plan_kinds=sorted({i["kind"] for i in plan["items"]}), n_items=len(plan["items"]), apply=app)
        for p, t in quarantine_before.items():
            self.assertEqual(tree(os.path.join(p, "quarantine")), t, "cleanup touched quarantine")
        # second plan purges trash; still nothing live
        self._plan_apply()
        for dd in self.exp:
            self.verify(dd)
            self.verify_on_stores(dd)
        self.check_healthy()
        self.fresh_recovery()

    def test_apply_revalidates_object_revived_after_plan(self):
        d = self.setup_dir()
        old = self.exp[d]["small.txt"]
        self.put_ok(d, "small.txt", b"replacement")
        plan = self.r.ok("cleanup-plan")
        self.assertIn(sha(old), {os.path.basename(i["path"]) for i in plan["items"]})
        self.put_ok(d, "revived.txt", old)  # same content: object becomes live again
        app = self.r.run("cleanup-apply", plan["plan_id"])
        self.evidence(apply_after_revival=app)
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()

    def test_cleanup_with_stale_unfenced_retiree_keeps_its_objects(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        op = self.r.path_of(m[1])
        self.r.hide(op)
        self.r.ok("rebalance", d, m[1], spare)
        self.put_ok(d, "small.txt", b"v2")
        # store offline -> cleanup refused (partial view)
        self.r.run("cleanup-plan", expect=("replica_unavailable", "refused"))
        self.r.unhide(op)
        before_old = tree(op)
        plan, app = self._plan_apply()
        # the unfenced retiree's objects are not released before it is fenced
        old_objs = {k for k in before_old if k.startswith("objects/") and before_old[k][2]}
        trashed_from_old = [i for i in plan["items"] if i["store"] == m[1] and i["kind"] == "object"]
        self.assertEqual(trashed_from_old, [], "objects of an unfenced retiree were planned")
        self.r.ok("repair", d)
        self._plan_apply()
        self._plan_apply()
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def test_cleanup_refused_when_marker_missing_or_db_stale(self):
        d = self.setup_dir()
        old_db = open(os.path.join(self.r.state, "okdisk.db"), "rb").read()
        self.put_ok(d, "small.txt", b"v2")
        p = self.r.path_of(self.r.members(d)[0])
        mk = os.path.join(p, "okdisk-store.json")
        saved = open(mk, "rb").read()
        os.unlink(mk)
        self.r.run("cleanup-plan", expect=("replica_unavailable", "refused"))
        open(mk, "wb").write(saved)
        plan = self.r.ok("cleanup-plan")
        dbp = os.path.join(self.r.state, "okdisk.db")
        good = open(dbp, "rb").read()
        open(dbp, "wb").write(old_db)
        self.r.run("cleanup-plan", expect="conflict")
        self.r.run("cleanup-apply", plan["plan_id"], expect=("plan_stale", "plan_invalid", "conflict", "not_found"))
        open(dbp, "wb").write(good)
        self.verify(d)
        self.verify_on_stores(d)


# ======================================================================================
# 6. Bounded ENOSPC / EIO injection (subprocess-local LD_PRELOAD shim)
# ======================================================================================
class InjectedIOTest(Base):
    def _tmp(self, sid):
        return os.path.join(self.r.path_of(sid), "tmp")

    def _visible_state(self, d):
        return (self.r.dirstat(d)["generation"], json.dumps(self.r.ok("list", d)["files"], sort_keys=True))

    def _assert_clean_refusal(self, d, before_visible, doc):
        self.assertFalse(doc["ok"])
        self.assertNotEqual(doc["error"], "in_doubt", doc)
        self.assertEqual(self._visible_state(d), before_visible, "a refused write became visible")
        st = self.r.dirstat(d)
        self.assertTrue(st["writable"], st)
        for p in self.r.paths:
            t = os.path.join(p, "tmp")
            self.assertEqual(os.listdir(t) if os.path.isdir(t) else [], [], "tmp leftovers on %s" % p)

    def test_enospc_payload_mid_stream_one_replica(self):
        d = self.setup_dir()
        m = self.r.members(d)
        vis = self._visible_state(d)
        data = blob("enospc", 400000)
        # F6: a full disk / quota is no_space, a device error replica_unavailable; both name the
        # store and keep the errno text (the old re-tagging produced an empty message)
        for errno_, fault, code, cause, text in (
                ("ENOSPC", {"op": "write", "bytes": 100000}, "no_space", "no_space", "No space left on device"),
                ("EDQUOT", {"op": "write", "bytes": 0}, "no_space", "no_space", "Disk quota exceeded"),
                ("EIO", {"op": "fsync", "fds": "1"}, "replica_unavailable", "io_error", "Input/output error")):
            with self.subTest(errno=errno_):
                f = dict(fault, prefix=self._tmp(m[1]), errno=errno_)
                doc = self.r.put(d, "big2.bin", data, fault=f)
                self.assert_fired()
                self.evidence(fault=f, put=doc)
                self._assert_clean_refusal(d, vis, doc)
                self.assertEqual((doc["error"], doc.get("cause")), (code, cause), doc)
                self.assertIn(text, doc["message"], doc)
                self.assertIn(m[1], doc["message"], doc)
        self.put_ok(d, "big2.bin", data)
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()

    def test_enospc_prepare_is_clean_and_commit_is_in_doubt_then_repaired(self):
        d = self.setup_dir()
        m = self.r.members(d)
        # tmp files created on member 1 by a put: 1 = payload, 2 = prepare, 3 = commit record
        vis = self._visible_state(d)
        doc = self.r.put(d, "p.txt", b"prepare fails", fault={"prefix": self._tmp(m[1]), "op": "write", "fds": "2"})
        lines = self.assert_fired()
        self._assert_clean_refusal(d, vis, doc)
        data = blob("commit-enospc", 12345)
        doc = self.r.put(d, "c.bin", data, "key-c", fault={"prefix": self._tmp(m[1]), "op": "write", "fds": "3"})
        self.assert_fired()
        self.assertEqual(doc["error"], "in_doubt", doc)
        self.evidence(commit_enospc=doc)
        # in doubt: the directory refuses writes, old content still exact
        self.r.put(d, "z", b"no", expect="in_doubt")
        self.verify(d)
        # same-key retry before repair must not create a second generation
        self.r.run("put", d, "c.bin", self.r.inp(data), "key-c", expect="in_doubt")
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["resolved_in_doubt"], rep)
        self.exp[d]["c.bin"] = data
        retry = self.r.ok("put", d, "c.bin", self.r.inp(data), "key-c")
        self.assertTrue(retry["replayed"], retry)
        self.assertEqual(retry["generation"], doc["generation"])
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.put_ok(d, "after", b"after")
        self.fresh_recovery()

    def test_eio_dir_fsync_after_decision_in_doubt(self):
        d = self.setup_dir()
        m = self.r.members(d)
        data = b"dir fsync EIO"
        doc = self.r.put(d, "f.txt", data, fault={
            "prefix": os.path.join(self.r.path_of(m[0]), "dirs", d, "commits"), "op": "fsync", "errno": "EIO"})
        self.assert_fired()
        self.assertEqual(doc["error"], "in_doubt", doc)
        self.r.ok("repair", d)
        self.exp[d]["f.txt"] = data
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def _calibrate_journal_opens(self, d):
        doc = self.r.put(d, "calib", b"calibration", fault={
            "prefix": self.r.state, "match": "okdisk.db-journal", "op": "write", "dryrun": "1"})
        self.assertTrue(doc["ok"], doc)
        self.exp[d]["calib"] = b"calibration"
        lines = self.r.fault_lines()
        opens = [l for l in lines if l.startswith("open ")]
        self.evidence(calibration_journal_opens=len(opens), calibration_writes=len(lines) - len(opens))
        return len(opens)

    def test_metadata_enospc_eio_sqlite_decision_and_finalize(self):
        d = self.setup_dir()
        n = self._calibrate_journal_opens(d)
        self.assertEqual(n, 2, "expected two write transactions (decision, finalize) per put")
        db = os.path.join(self.r.state, "okdisk.db")
        # (a) decision transaction cannot be journaled -> clean refusal
        vis = self._visible_state(d)
        for errno_ in ("ENOSPC", "EIO"):
            doc = self.r.put(d, "dec.txt", b"decision fails", fault={
                "prefix": self.r.state, "match": "okdisk.db", "op": "write", "errno": errno_})
            self.assert_fired()
            self._assert_clean_refusal(d, vis, doc)
            self.assertEqual(self.r.db_integrity(db), "ok")
        # (b) fsync of the DB file fails during the decision commit -> clean refusal
        doc = self.r.put(d, "dec2.txt", b"decision fsync fails", fault={
            "prefix": self.r.state, "match": "okdisk.db", "op": "fsync", "errno": "EIO", "count": "1"})
        self.assert_fired()
        self.evidence(decision_fsync_eio=doc)
        self.assertNotEqual(doc.get("error"), "in_doubt", doc)
        self.assertEqual(self._visible_state(d), vis)
        self.assertEqual(self.r.db_integrity(db), "ok")
        # (c) finalize transaction (second journal) fails -> in_doubt, never rolled back
        data = b"finalize fails"
        doc = self.r.put(d, "fin.txt", data, fault={
            "prefix": self.r.state, "match": "okdisk.db-journal", "op": "write", "fds": "2"})
        self.assert_fired()
        self.assertEqual(doc["error"], "in_doubt", doc)
        self.assertEqual(self.r.db_integrity(db), "ok")
        self.r.put(d, "z", b"no", expect="in_doubt")
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["resolved_in_doubt"], rep)
        self.exp[d]["fin.txt"] = data
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.put_ok(d, "after", b"after metadata faults")
        self.verify(d)
        self.fresh_recovery()

    def test_get_output_enospc_leaves_no_partial_file(self):
        d = self.setup_dir()
        od = os.path.join(self.r.root, "out")
        os.makedirs(od)
        out = os.path.join(od, "target")
        with open(out, "wb") as f:
            f.write(b"existing user file")
        before = self.r.stores_tree()
        for f in ({"op": "write", "bytes": 70000}, {"op": "fsync", "errno": "EIO"}, {"op": "create"}):
            with self.subTest(fault=f):
                doc, _ = self.r.get(d, "big.bin", out=out, fault=dict(f, prefix=od))
                self.assert_fired()
                self.assertFalse(doc["ok"])
                self.assertEqual(doc["error"], "io_error", doc)
                with open(out, "rb") as fh:
                    self.assertEqual(fh.read(), b"existing user file")
                self.assertEqual(sorted(os.listdir(od)), ["target"], "partial tmp output left")
        self.assertEqual(self.r.stores_tree(), before, "an output-side failure touched the stores")
        self.verify(d)

    def test_enospc_during_repair_copy_then_rerun(self):
        d = self.setup_dir()
        m = self.r.members(d)
        big = self.exp[d]["big.bin"]
        self.r.flip(self.r.obj(self.r.path_of(m[1]), sha(big)))
        rep = self.r.run("repair", d, fault={"prefix": self._tmp(m[1]), "op": "write", "bytes": 4096})
        self.assert_fired()
        self.evidence(repair_enospc=rep)
        self.assertFalse(rep["ok"] and rep.get("complete"), rep)
        # the good copy is untouched and still serves exact bytes
        with open(self.r.obj(self.r.path_of(m[0]), sha(big)), "rb") as f:
            self.assertEqual(f.read(), big)
        self.verify(d, allow_degraded=True)
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["complete"], rep)
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def test_enospc_during_rebalance_stage_then_resume(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        doc = self.r.run("rebalance", d, m[1], spare, fault={"prefix": self._tmp(spare), "op": "write", "bytes": 100000})
        self.assert_fired()
        self.assertFalse(doc["ok"], doc)
        # F6: a full NEW store is no_space (was "unprovable" with a garbled, repeated message)
        self.assertEqual((doc["error"], doc.get("cause")), ("no_space", "no_space"), doc)
        self.assertEqual(doc["message"].count("No space left on device"), 1, doc)
        self.evidence(rebalance_enospc=doc, state=self.r.dirstat(d)["state"])
        self.verify(d)  # reads keep working while frozen
        doc = self.r.ok("rebalance", d, m[1], spare)
        self.assertIn(spare, doc["stores"])
        self.put_ok(d, "after", b"after rebalance resume")
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def test_enospc_promote_and_rebuild_candidate(self):
        d = self.setup_dir()
        db = os.path.join(self.r.state, "okdisk.db")
        live = open(db, "rb").read()
        cand, rb = self.r.rebuild(self.r.paths)
        for f in ({"match": "okdisk.db.promote", "op": "write", "bytes": 8192},
                  {"match": "backups", "op": "write", "bytes": 4096},
                  {"match": "okdisk.db.promote", "op": "fsync", "errno": "EIO"}):
            with self.subTest(fault=f):
                doc = self.r.run("promote", cand, fault=dict(f, prefix=self.r.state))
                self.assert_fired()
                self.evidence(promote_fault=f, result=doc)
                self.assertFalse(doc["ok"], doc)
                self.assertEqual(open(db, "rb").read(), live, "live DB changed by a failed promote")
                self.verify(d)
        # rebuild with a full candidate filesystem
        cdir = os.path.join(self.r.root, "cands")
        os.mkdir(cdir)
        c2 = os.path.join(cdir, "c.db")
        doc = self.r.run("rebuild", c2, *self.r.paths, state="",
                         fault={"prefix": cdir, "op": "write", "bytes": 4096})
        self.assert_fired()
        self.assertFalse(doc["ok"], doc)
        self.evidence(rebuild_enospc=doc, candidate_left_behind=os.path.exists(c2))
        if os.path.exists(c2):
            st = self.r.fresh_state()
            p = self.r.run("promote", c2, state=st)
            self.evidence(promote_of_failed_candidate=p)
            self.assertFalse(p["ok"], "a candidate from a failed rebuild was promotable: %r" % p)
        self.verify(d)
        self.fresh_recovery()


def tearDownModule():
    out = os.environ.get("DFAULT_EVIDENCE")
    if out:
        # exclusive create: never overwrite an existing file or follow a planted symlink
        fd = os.open(out, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
        with os.fdopen(fd, "w") as f:
            for e in EVIDENCE:
                f.write(json.dumps(e, sort_keys=True, default=str) + "\n")
    if _SHIM.get("dir"):
        shutil.rmtree(_SHIM["dir"], ignore_errors=True)


if __name__ == "__main__":
    unittest.main()
