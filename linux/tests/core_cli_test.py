#!/usr/bin/env python3
"""Integration tests for build/okdiskctl using temporary stores.

Run: OKDISK_CLI=build/okdiskctl python3 -I linux/tests/core_cli_test.py [-v] [TestClass.test_name]

Covers: JSON contract, binary get, exact-R pinning, no fallback writes, marker/clone/nesting
protections, verified degraded reads, crash points (before and after the commit decision),
in-doubt roll-forward, idempotent retry, competing writers, cloned-catalog fences, read-only
check, repair, rebalance (old present / old missing / interrupted / refusals), retired-store
reconnection, DB-less rebuild from every subset, sticky partial state, promotion with backup
and regression refusal, and gated two-phase cleanup with plan revalidation.
"""
import hashlib
import itertools
import json
import sqlite3
import os
import shutil
import stat
import subprocess
import tempfile
import time
import unittest

CLI = os.environ.get("OKDISK_CLI") or os.path.join(os.path.dirname(__file__), "..", "..", "build", "okdiskctl")
CLI = os.path.abspath(CLI)
CRASH_EXIT = 86


def sha(data):
    return hashlib.sha256(data).hexdigest()


def tree_snapshot(root):
    """Map relative path -> (mode, size, sha256 | None) for every entry below root."""
    snap = {}
    for dirpath, dirnames, filenames in os.walk(root):
        for name in dirnames + filenames:
            p = os.path.join(dirpath, name)
            rel = os.path.relpath(p, root)
            st = os.lstat(p)
            digest = None
            if stat.S_ISREG(st.st_mode):
                with open(p, "rb") as f:
                    digest = sha(f.read())
            snap[rel] = (stat.S_IFMT(st.st_mode), st.st_size if digest else 0, digest)
    return snap


class Env:
    def __init__(self, tc, nstores=3):
        self.tc = tc
        # The CLI reports canonical store paths; Darwin's temp root may use /var -> /private/var.
        self.root = os.path.realpath(tempfile.mkdtemp(prefix="okdisk-core-test-"))
        self.state = os.path.join(self.root, "state")
        self.paths = []
        self.ids = []
        for i in range(nstores):
            self.add_store_dir("s%d" % i)

    def add_store_dir(self, name):
        p = os.path.join(self.root, name)
        os.mkdir(p)
        self.paths.append(p)
        return p

    def cleanup(self):
        for dirpath, dirnames, filenames in os.walk(self.root):
            for n in dirnames + filenames:
                try:
                    os.chmod(os.path.join(dirpath, n), 0o700, follow_symlinks=False)
                except (OSError, NotImplementedError):
                    pass
        shutil.rmtree(self.root, ignore_errors=True)

    def run(self, *args, state=None, env=None, expect=None, timeout=60):
        e = dict(os.environ)
        for k in ("OKDISK_CRASH", "OKDISK_FAIL", "OKDISK_FAIL_STORE", "OKDISK_TEST_HOLD_LOCK_MS"):
            e.pop(k, None)
        e.setdefault("OKDISK_LOCK_TIMEOUT_MS", "5000")
        if env:
            e.update(env)
        argv = [CLI]
        st = self.state if state is None else state
        if st:
            argv += ["--state", st]
        argv += [str(a) for a in args]
        p = subprocess.run(argv, capture_output=True, timeout=timeout, env=e)
        out = p.stdout.decode()
        if p.returncode == CRASH_EXIT:
            return p.returncode, None
        lines = [l for l in out.splitlines() if l.strip()]
        self.tc.assertEqual(len(lines), 1, "stdout must be exactly one JSON line: %r (stderr %r)" % (out, p.stderr))
        doc = json.loads(lines[0])
        self.tc.assertIn("ok", doc)
        self.tc.assertEqual(doc["ok"], p.returncode == 0, doc)
        if not doc["ok"]:
            self.tc.assertIn("error", doc)
            self.tc.assertIn("message", doc)
        if expect is not None:
            if expect is True:
                self.tc.assertTrue(doc["ok"], doc)
            else:
                self.tc.assertFalse(doc["ok"], doc)
                self.tc.assertEqual(doc["error"], expect, doc)
        return p.returncode, doc

    def ok(self, *args, **kw):
        return self.run(*args, expect=True, **kw)[1]

    def err(self, code, *args, **kw):
        return self.run(*args, expect=code, **kw)[1]

    def register_all(self):
        self.ids = [self.ok("register", p)["id"] for p in self.paths]
        return self.ids

    def mkdir(self, name, r):
        return self.ok("mkdir", name, r)

    def write(self, name, data):
        p = os.path.join(self.root, "in-" + name.replace("/", "_"))
        with open(p, "wb") as f:
            f.write(data)
        return p

    def put(self, d, path, data, key=None, **kw):
        args = ["put", d, path, self.write(path, data)] + ([key] if key else [])
        return self.run(*args, **kw)

    def get(self, d, path, **kw):
        out = os.path.join(self.root, "out-%d" % time.monotonic_ns())
        code, doc = self.run("get", d, path, out, **kw)
        data = None
        if code == 0:
            with open(out, "rb") as f:
                data = f.read()
            os.unlink(out)
        return code, doc, data

    def store_path(self, sid):
        for p in self.paths:
            try:
                with open(os.path.join(p, "okdisk-store.json")) as f:
                    if json.load(f)["store_id"] == sid:
                        return p
            except (OSError, ValueError):
                pass
        raise KeyError(sid)

    def dir_status(self, d, state=None):
        st = self.ok("status", state=state)
        for x in st["dirs"]:
            if x["id"] == d:
                return x
        raise KeyError(d)

    def obj_path(self, store_path, digest):
        return os.path.join(store_path, "objects", digest[:2], digest)

    def corrupt(self, path):
        os.chmod(path, 0o600)
        with open(path, "r+b") as f:
            b = f.read(1)
            f.seek(0)
            f.write(bytes([b[0] ^ 0xFF]) if b else b"x")

    def hide(self, path):
        """Simulate an unmounted/removed disk: move the store away."""
        hidden = path + ".hidden"
        os.rename(path, hidden)
        return hidden

    def unhide(self, path):
        os.rename(path + ".hidden", path)

    def rebuild(self, cand_name, paths, expect=True):
        cand = os.path.join(self.root, cand_name)
        code, doc = self.run("rebuild", cand, *paths, state="", expect=expect)
        return cand, doc


class Base(unittest.TestCase):
    def setUp(self):
        self.e = Env(self)

    def tearDown(self):
        self.e.cleanup()

    def setup_dir(self, r=2, files=None):
        self.e.register_all()
        d = self.e.mkdir("docs", r)
        files = files if files is not None else {"a.txt": b"alpha\n", "bin/b.dat": bytes(range(256)) * 9}
        for k, v in files.items():
            self.e.put(d["id"], k, v, expect=True)
        return d


class ContractTest(Base):
    def test_status_uninitialized_and_usage(self):
        st = self.e.ok("status")
        self.assertFalse(st["initialized"])
        self.e.err("unknown_command", "frobnicate")
        self.e.err("usage", "mkdir", "x")
        self.e.err("not_initialized", "mkdir", "x", "2")
        code, doc = self.e.run("status", state="")
        self.assertEqual(code, 2)
        self.assertEqual(doc["error"], "usage")

    def test_basic_flow_binary_and_json(self):
        d = self.setup_dir()
        did = d["id"]
        self.assertEqual(len(did), 32)
        self.assertEqual(d["replicas"], 2)
        self.assertEqual(len(d["stores"]), 2)
        data = os.urandom(300000) + b"\0\0\xff"
        _, doc = self.e.put(did, "big/blob.bin", data, expect=True)
        self.assertEqual(doc["sha256"], sha(data))
        self.assertEqual(doc["size"], len(data))
        code, g, got = self.e.get(did, "big/blob.bin")
        self.assertEqual(code, 0)
        self.assertEqual(got, data)
        self.assertEqual(g["sha256"], sha(data))
        self.assertFalse(g["degraded"])
        files = {f["path"] for f in self.e.ok("list", did)["files"]}
        self.assertEqual(files, {"a.txt", "bin/b.dat", "big/blob.bin"})
        # overwrite keeps exactly one current version
        self.e.put(did, "a.txt", b"alpha v2", expect=True)
        self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha v2")
        self.e.ok("delete", did, "a.txt")
        code, doc, _ = self.e.get(did, "a.txt")
        self.assertEqual(code, 3)
        self.assertEqual(doc["error"], "not_found")
        self.e.err("not_found", "delete", did, "a.txt")
        self.e.err("not_found", "get", did, "nope", os.path.join(self.e.root, "o"))
        self.e.err("not_found", "put", "0" * 32, "x", self.e.write("x", b"x"))
        for bad in ["../x", "/abs", "a//b", "a/./b", "a\nb", ""]:
            self.e.err("invalid_path", "put", did, bad, self.e.write("bad", b"x"))
        self.e.err("invalid_argument", "put", "NOT-AN-ID", "x", self.e.write("x", b"x"))
        self.e.err("invalid_argument", "put", did, "x", os.path.join(self.e.root, "missing-input"))
        # arguments after the command are literal, never options
        _, lit = self.e.put(did, "--state", b"literal", expect=True)
        self.assertEqual(lit["path"], "--state")
        self.assertEqual(self.e.get(did, "--state")[2], b"literal")
        self.e.ok("preflight", did)

    def test_idempotency(self):
        d = self.setup_dir(files={})
        did = d["id"]
        _, a = self.e.put(did, "f", b"one", key="k-1", expect=True)
        _, b = self.e.put(did, "f", b"one", key="k-1", expect=True)
        self.assertTrue(b["replayed"])
        self.assertEqual(a["generation"], b["generation"])
        self.assertEqual(self.e.dir_status(did)["generation"], a["generation"])
        self.e.err("idempotency_conflict", "put", did, "f", self.e.write("f2", b"two"), "k-1")
        self.e.err("idempotency_conflict", "put", did, "g", self.e.write("f3", b"one"), "k-1")
        self.e.err("invalid_argument", "put", did, "f", self.e.write("f4", b"one"), "bad key")

    def test_get_output_protection(self):
        d = self.setup_dir()
        p0 = self.e.store_path(d["stores"][0])
        self.e.err("unsafe_path", "get", d["id"], "a.txt", os.path.join(p0, "leak"))
        self.e.err("unsafe_path", "put", d["id"], "x", os.path.join(p0, "okdisk-store.json"))


class PlacementTest(Base):
    def test_exact_r_and_insufficient(self):
        self.e.register_all()
        doc = self.e.err("insufficient_stores", "mkdir", "big", "4")
        self.assertEqual(doc["stores_available"], 3)
        one = self.e.mkdir("single", 1)
        self.assertIn("no_redundancy", [w["code"] for w in one["warnings"]])
        three = self.e.mkdir("three", 3)
        self.assertEqual(sorted(three["stores"]), sorted(self.e.ids))
        self.assertIn("stores_share_filesystem", [w["code"] for w in three["warnings"]])
        self.e.err("exists", "mkdir", "three", "2")
        self.e.err("invalid_argument", "mkdir", "x", "0")
        self.e.err("invalid_argument", "mkdir", "x", "17")
        # with one store offline R=3 is impossible, nothing is created
        self.e.hide(self.e.paths[2])
        self.e.err("insufficient_stores", "mkdir", "later", "3")
        names = [x["name"] for x in self.e.ok("status")["dirs"]]
        self.assertNotIn("later", names)

    def test_store_registration_protections(self):
        self.e.register_all()
        s0 = self.e.paths[0]
        self.e.err("exists", "register", s0)  # already a store with marker
        nested = os.path.join(s0, "nested")
        os.mkdir(nested, 0o700)
        self.e.err("unsafe_path", "register", nested)  # inside a registered store
        os.rmdir(nested)
        self.e.err("unsafe_path", "register", self.e.root)  # contains stores, not empty
        self.e.err("unsafe_path", "register", "/")
        self.e.err("unsafe_path", "register", self.e.state)
        nonempty = self.e.add_store_dir("nonempty")
        with open(os.path.join(nonempty, "file"), "w") as f:
            f.write("x")
        self.e.err("unsafe_path", "register", nonempty)
        link = os.path.join(self.e.root, "link")
        os.symlink(self.e.add_store_dir("target"), link)
        self.e.err("unsafe_path", "register", link)
        self.e.err("invalid_path", "register", os.path.join(self.e.root, "missing"))
        # a skeleton-looking directory that already holds user data is not a fresh store
        for sub in ("tmp", "objects", "dirs", "catalog"):
            pre = self.e.add_store_dir("pre-" + sub)
            os.mkdir(os.path.join(pre, sub))
            keep = os.path.join(pre, sub, "user-file")
            with open(keep, "w") as f:
                f.write("precious")
            before = tree_snapshot(pre)
            self.e.err("unsafe_path", "register", pre)
            self.assertEqual(tree_snapshot(pre), before)
            self.assertFalse(os.path.exists(os.path.join(pre, "okdisk-store.json")))
        self.assertEqual(len(self.e.ok("status")["stores"]), len(self.e.ids))
        # without a marker even an empty skeleton entry or a lock file means "not fresh"
        for name, make in (("empty-tmp", lambda p: os.mkdir(os.path.join(p, "tmp"))),
                           ("lockfile", lambda p: open(os.path.join(p, "okdisk-store.lock"), "w").close())):
            pre = self.e.add_store_dir("pre-" + name)
            make(pre)
            before = tree_snapshot(pre)
            self.e.err("unsafe_path", "register", pre)
            self.assertEqual(tree_snapshot(pre), before)
        self.assertEqual(len(self.e.ok("status")["stores"]), len(self.e.ids))
        lost = self.e.add_store_dir("with-lost-found")
        os.mkdir(os.path.join(lost, "lost+found"))
        lost_id = self.e.ok("register", lost)["id"]
        lnk = self.e.add_store_dir("pre-link")
        os.symlink(self.e.root, os.path.join(lnk, "objects"))
        self.e.err("unsafe_path", "register", lnk)
        # an interrupted registration (marker written, catalog row not) is adopted on retry
        retry = self.e.add_store_dir("retry")
        code, _ = self.e.run("register", retry, env={"OKDISK_CRASH": "register_after_marker"})
        self.assertEqual(code, CRASH_EXIT)
        doc = self.e.ok("register", retry)
        self.assertTrue(doc["adopted"])
        self.assertTrue([s for s in self.e.ok("status")["stores"] if s["id"] == doc["id"]][0]["online"])
        # clone: a byte copy of a store is refused at registration ...
        clone = os.path.join(self.e.root, "clone")
        shutil.copytree(s0, clone, symlinks=True)
        self.e.err("exists", "register", clone)
        # ... and when swapped in at the original path (different root inode) it is unavailable
        d = self.e.mkdir("d", 3)
        os.rename(s0, s0 + ".orig")
        shutil.copytree(s0 + ".orig", s0, symlinks=True)
        st = [s for s in self.e.ok("status")["stores"] if s["path"] == s0][0]
        self.assertFalse(st["online"])
        self.assertEqual(st["reason"], "identity_changed")
        self.e.err("replica_unavailable", "put", d["id"], "x", self.e.write("x", b"x"))


class UnregisterTest(Base):
    def test_remove_offline_unused_store_and_invalidate_cleanup_plans_atomically(self):
        removed, keep, other = self.e.register_all()
        applied = self.e.ok("cleanup-plan")["plan_id"]
        self.e.ok("cleanup-apply", applied)
        plan = self.e.ok("cleanup-plan")["plan_id"]
        self.e.err("io_error", "unregister", removed, env={"OKDISK_FAIL": "db_commit"})
        path = self.e.paths[0]
        with sqlite3.connect(os.path.join(self.e.state, "okdisk.db")) as db:
            self.assertEqual(db.execute("SELECT store_id FROM stores WHERE path=?", (path,)).fetchone(), (removed,))
            self.assertEqual(db.execute("SELECT state FROM cleanup_plans WHERE id=?", (plan,)).fetchone(), ("planned",))
            before = tree_snapshot(path)
            offline = self.e.hide(path)
            self.assertEqual(self.e.ok("unregister", removed)["id"], removed)
            self.assertEqual(db.execute("SELECT store_id FROM stores WHERE path=?", (path,)).fetchall(), [])
            self.assertEqual(db.execute("SELECT id FROM cleanup_plans").fetchall(), [(applied,)])
        self.assertEqual(tree_snapshot(offline), before)
        self.assertEqual({s["id"] for s in self.e.ok("status")["stores"]}, {keep, other})
        self.e.err("not_found", "unregister", removed)
        self.e.unhide(path)
        self.assertEqual(self.e.ok("register", path)["id"], removed)
        self.e.err("plan_invalid", "cleanup-apply", plan)

    def test_refuses_live_trashed_and_transitional_replicas_then_preserves_history(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        new = next(s for s in self.e.ids if s not in d["stores"])
        self.e.err("conflict", "unregister", old)
        trashed = self.e.ok("dir-delete", did)["trash_id"]
        self.e.err("conflict", "unregister", old)
        self.e.ok("trash-restore", trashed)
        code, _ = self.e.run("rebalance", did, old, new, env={"OKDISK_CRASH": "rebalance_after_freeze"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("conflict", "unregister", new)
        self.e.err("conflict", "unregister", keep)
        self.e.ok("rebalance", did, old, new)
        path = self.e.store_path(old)
        before = tree_snapshot(path)
        self.e.ok("unregister", old)
        self.assertEqual(tree_snapshot(path), before)
        self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha\n")
        self.assertTrue(self.e.ok("check")["healthy"])
        self.e.ok("cleanup-plan")
        with sqlite3.connect(os.path.join(self.e.state, "okdisk.db")) as db:
            self.assertEqual(db.execute("SELECT store_id FROM retired").fetchall(), [(old,)])
            self.assertEqual(db.execute("SELECT phase FROM transitions").fetchall(), [("done",)])

    def test_refuses_pending_directory_creation_without_members(self):
        stores = self.e.register_all()
        code, _ = self.e.run("mkdir", "pending", 3, env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("in_doubt", "unregister", stores[0])
        self.assertEqual([s["id"] for s in self.e.ok("status")["stores"]], stores)


class FailClosedTest(Base):
    def test_missing_store_refuses_write_without_fallback(self):
        d = self.setup_dir()
        did = d["id"]
        spare = [p for p in self.e.paths if self.e.store_path(d["stores"][0]) != p and self.e.store_path(d["stores"][1]) != p][0]
        before_spare = tree_snapshot(spare)
        m0 = self.e.store_path(d["stores"][0])
        before_m0 = tree_snapshot(m0)
        gen = self.e.dir_status(did)["generation"]
        self.e.hide(self.e.store_path(d["stores"][1]))
        self.e.err("replica_unavailable", "put", did, "new.txt", self.e.write("n", b"new"))
        self.e.err("replica_unavailable", "delete", did, "a.txt")
        self.e.err("replica_unavailable", "preflight", did)
        self.assertEqual(tree_snapshot(spare), before_spare, "no fallback writes to unassigned stores")
        self.assertEqual(tree_snapshot(m0), before_m0, "surviving member untouched by refused writes")
        self.assertEqual(self.e.dir_status(did)["generation"], gen)
        # reads still work from the surviving member and are reported degraded
        code, g, data = self.e.get(did, "a.txt")
        self.assertEqual((code, data), (0, b"alpha\n"))
        self.assertTrue(g["degraded"])
        self.assertEqual([f["store"] for f in g["failed_replicas"]], [d["stores"][1]])

    def test_empty_mountpoint_is_never_written(self):
        d = self.setup_dir()
        did = d["id"]
        p1 = self.e.store_path(d["stores"][1])
        self.e.hide(p1)
        os.mkdir(p1)  # the bare mountpoint left behind by an unmounted disk
        self.e.err("replica_unavailable", "put", did, "n", self.e.write("n", b"n"))
        st = [s for s in self.e.ok("status")["stores"] if s["path"] == p1][0]
        self.assertEqual(st["reason"], "marker_missing")
        self.e.ok("check")
        self.e.run("repair", did)
        self.assertEqual(os.listdir(p1), [], "nothing may be written into an unmarked directory")

    def test_injected_store_failure_makes_nothing_visible(self):
        d = self.setup_dir()
        did = d["id"]
        gen = self.e.dir_status(did)["generation"]
        for point in ("object_write", "store_write"):
            self.e.err("replica_unavailable", "put", did, "f-" + point, self.e.write("f", b"data"),
                       env={"OKDISK_FAIL": point + ":2"})
        self.e.err("replica_unavailable", "put", did, "g", self.e.write("g", b"g"),
                   env={"OKDISK_FAIL_STORE": d["stores"][1]})
        st = self.e.dir_status(did)
        self.assertEqual(st["generation"], gen)
        self.assertEqual(st["state"], "ok")
        self.assertNotIn("g", {f["path"] for f in self.e.ok("list", did)["files"]})
        self.e.put(did, "g", b"g", expect=True)

    def test_competing_writers_and_cloned_catalog(self):
        d = self.setup_dir()
        did = d["id"]
        env = dict(os.environ, OKDISK_TEST_HOLD_LOCK_MS="2500")
        holder = subprocess.Popen([CLI, "--state", self.e.state, "put", did, "slow", self.e.write("slow", b"s")],
                                  stdout=subprocess.PIPE, env=env)
        time.sleep(0.6)
        self.e.err("locked", "put", did, "fast", self.e.write("fast", b"f"), env={"OKDISK_LOCK_TIMEOUT_MS": "200"})
        out, _ = holder.communicate(timeout=30)
        self.assertTrue(json.loads(out)["ok"])
        # a copied state directory is a second writer for the same stores: fences stop it
        clone_state = os.path.join(self.e.root, "state-clone")
        shutil.copytree(self.e.state, clone_state)
        self.e.put(did, "x", b"from original", expect=True)
        doc = self.e.err("conflict", "put", did, "y", self.e.write("y", b"from clone"), state=clone_state)
        self.assertIn("generation", doc["message"])
        code, _, data = self.e.get(did, "x")
        self.assertEqual(data, b"from original")


class ReadRepairTest(Base):
    def test_verified_degraded_read_check_and_repair(self):
        d = self.setup_dir()
        did = d["id"]
        p0 = self.e.store_path(d["stores"][0])
        self.e.corrupt(self.e.obj_path(p0, sha(b"alpha\n")))
        code, g, data = self.e.get(did, "a.txt")
        self.assertEqual(data, b"alpha\n")
        self.assertTrue(g["degraded"])
        self.assertEqual(g["failed_replicas"][0]["reason"], "hash_mismatch")
        # check is read-only and reports the problem
        before = {p: tree_snapshot(p) for p in self.e.paths + [self.e.state]}
        ch = self.e.ok("check")
        after = {p: tree_snapshot(p) for p in self.e.paths + [self.e.state]}
        self.assertEqual(before, after, "check must not modify stores or state")
        self.assertFalse(ch["healthy"])
        mem = [m for m in ch["dirs"][0]["members"] if m["store"] == d["stores"][0]][0]
        self.assertEqual(mem["corrupt_objects"], 1)
        # all copies corrupt -> unavailable, never wrong bytes
        p1 = self.e.store_path(d["stores"][1])
        self.e.corrupt(self.e.obj_path(p1, sha(b"alpha\n")))
        out = os.path.join(self.e.root, "never")
        self.e.err("replica_unavailable", "get", did, "a.txt", out)
        self.assertFalse(os.path.exists(out))
        self.e.err("replica_unavailable", "repair", did) if False else None
        rep = self.e.ok("repair", did)
        self.assertFalse(rep["complete"])  # no verified source for a.txt
        # restore one good copy, repair the other from it
        self.e.put(did, "restore", b"alpha\n", expect=True)  # re-ingest quarantines the corrupt objects
        rep = self.e.ok("repair", did)
        self.assertTrue(rep["complete"], rep)
        self.assertTrue(self.e.ok("check")["healthy"])
        self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha\n")

    def test_repair_missing_history_and_objects(self):
        d = self.setup_dir()
        did = d["id"]
        p1 = self.e.store_path(d["stores"][1])
        shutil.rmtree(os.path.join(p1, "dirs", did))
        for sub in os.listdir(os.path.join(p1, "objects")):
            full = os.path.join(p1, "objects", sub)
            for f in os.listdir(full):
                os.unlink(os.path.join(full, f))
        self.e.err("replica_stale", "put", did, "x", self.e.write("x", b"x"))
        self.assertFalse(self.e.ok("check")["healthy"])
        rep = self.e.ok("repair", did)
        self.assertTrue(rep["complete"])
        self.assertGreater(rep["records_copied"], 0)
        self.assertGreater(rep["objects_copied"], 0)
        self.assertTrue(self.e.ok("check")["healthy"])
        self.e.put(did, "x", b"x", expect=True)

    def test_rolled_back_store_cannot_resurrect_tombstone(self):
        d = self.setup_dir()
        did = d["id"]
        p1 = self.e.store_path(d["stores"][1])
        snap = os.path.join(self.e.root, "snapshot")
        shutil.copytree(p1, snap, symlinks=True)
        self.e.ok("delete", did, "a.txt")
        # restore the store from an old snapshot in place (same root inode)
        for name in os.listdir(p1):
            full = os.path.join(p1, name)
            if os.path.isdir(full):
                shutil.rmtree(full, onerror=lambda f, p, e: (os.chmod(p, 0o700), f(p)))
            else:
                os.unlink(full)
        for name in os.listdir(snap):
            src, dst = os.path.join(snap, name), os.path.join(p1, name)
            (shutil.copytree if os.path.isdir(src) else shutil.copy2)(src, dst)
        self.e.err("replica_stale", "put", did, "z", self.e.write("z", b"z"))
        self.assertEqual(self.e.get(did, "a.txt")[0], 3)
        # rebuild from the stale store and the current one: the tombstone wins (higher generation)
        cand, doc = self.e.rebuild("cand-ts.db", [self.e.store_path(d["stores"][0]), p1])
        dd = doc["dirs"][0]
        self.assertEqual(dd["state"], "needs_repair")
        self.assertFalse(dd["latest_unknown"])
        self.e.ok("repair", did)
        self.e.put(did, "z", b"z", expect=True)
        self.assertEqual(self.e.get(did, "a.txt")[0], 3)


class CrashTest(Base):
    def test_crash_before_decision_leaves_nothing_visible(self):
        d = self.setup_dir()
        did = d["id"]
        gen = self.e.dir_status(did)["generation"]
        for point in ("after_objects", "after_prepare"):
            code, _ = self.e.put(did, "c-" + point, b"crash", key="key-" + point, env={"OKDISK_CRASH": point})
            self.assertEqual(code, CRASH_EXIT)
            st = self.e.dir_status(did)
            self.assertEqual((st["generation"], st["state"]), (gen, "ok"))
            self.assertEqual(self.e.get(did, "c-" + point)[0], 3)
            # retry with the same key commits exactly once
            _, doc = self.e.put(did, "c-" + point, b"crash", key="key-" + point, expect=True)
            gen += 1
            self.assertEqual(doc["generation"], gen)
        # register/mkdir crash
        code, _ = self.e.run("mkdir", "crashy", 2, env={"OKDISK_CRASH": "after_commit_store"})
        self.assertEqual(code, CRASH_EXIT)
        crashy = [x for x in self.e.ok("status")["dirs"] if x["name"] == "crashy"][0]
        self.assertEqual(crashy["state"], "in_doubt")
        self.e.ok("repair", crashy["id"])
        self.e.put(crashy["id"], "f", b"f", expect=True)

    def test_crash_after_decision_is_in_doubt_then_rolls_forward(self):
        d = self.setup_dir()
        did = d["id"]
        for i, point in enumerate(["after_pending", "after_commit_store", "after_commit_store:2", "before_finalize"]):
            gen = self.e.dir_status(did)["generation"]
            key = "idem-%d" % i
            data = ("payload %d" % i).encode()
            code, _ = self.e.put(did, "p%d" % i, data, key=key, env={"OKDISK_CRASH": point})
            self.assertEqual(code, CRASH_EXIT, point)
            st = self.e.dir_status(did)
            self.assertEqual(st["state"], "in_doubt", point)
            self.assertFalse(st["writable"])
            doc = self.e.err("in_doubt", "put", did, "p%d" % i, self.e.write("r", data), key)
            self.assertIn("txid", doc)
            self.e.err("in_doubt", "delete", did, "a.txt")
            self.e.err("in_doubt", "preflight", did)
            # reads of committed data keep working while in doubt
            self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha\n")
            rep = self.e.ok("repair", did)
            self.assertTrue(rep["resolved_in_doubt"])
            st = self.e.dir_status(did)
            self.assertEqual((st["state"], st["generation"]), ("ok", gen + 1))
            _, again = self.e.put(did, "p%d" % i, data, key=key, expect=True)
            self.assertTrue(again["replayed"])
            self.assertEqual(again["generation"], gen + 1, "no second generation on retry")
            self.assertEqual(self.e.get(did, "p%d" % i)[2], data)
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_in_doubt_with_member_missing_stays_in_doubt(self):
        d = self.setup_dir()
        did = d["id"]
        code, _ = self.e.put(did, "q", b"q", env={"OKDISK_CRASH": "after_commit_store"})
        self.assertEqual(code, CRASH_EXIT)
        p1 = self.e.store_path(d["stores"][1])
        self.e.hide(p1)
        self.e.err("in_doubt", "repair", did)
        self.assertEqual(self.e.dir_status(did)["state"], "in_doubt")
        self.e.unhide(p1)
        self.e.ok("repair", did)
        self.assertEqual(self.e.get(did, "q")[2], b"q")

    def test_db_commit_failure_after_publication_reports_in_doubt(self):
        d = self.setup_dir()
        did = d["id"]
        doc = self.e.err("in_doubt", "put", did, "w", self.e.write("w", b"w"), "kw", env={"OKDISK_FAIL": "db_commit:2"})
        self.assertIn("txid", doc)
        self.e.ok("repair", did)
        _, again = self.e.put(did, "w", b"w", key="kw", expect=True)
        self.assertTrue(again["replayed"])


class RebalanceTest(Base):
    def setUp(self):
        super().setUp()
        self.e.add_store_dir("s3")

    def test_rebalance_with_old_present(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        new = [i for i in self.e.register_all_extra()] if False else None
        new = [s for s in self.e.ids if s not in d["stores"]][0]
        doc = self.e.ok("rebalance", did, old, new)
        self.assertTrue(doc["old_store_fenced"])
        self.assertEqual(sorted(doc["stores"]), sorted([keep, new]))
        st = self.e.dir_status(did)
        self.assertEqual(st["epoch"], 2)
        self.assertEqual(self.e.get(did, "bin/b.dat")[2], bytes(range(256)) * 9)
        self.e.put(did, "after", b"after", expect=True)
        self.assertTrue(self.e.ok("check")["healthy"])
        po = self.e.store_path(old)
        self.assertTrue(os.path.exists(os.path.join(po, "dirs", did, "retired.json")))
        # rebuilding from the retired store alone can never claim the latest state
        cand, rb = self.e.rebuild("cand-old.db", [po])
        self.assertEqual(rb["dirs"][0]["state"], "partial")
        self.assertTrue(rb["dirs"][0]["latest_unknown"])

    def test_replace_missing_store_and_reconnect_retired(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        new = [s for s in self.e.ids if s not in d["stores"]][0]
        po = self.e.store_path(old)
        self.e.hide(po)
        doc = self.e.ok("rebalance", did, old, new)
        self.assertFalse(doc["old_store_fenced"])
        self.e.ok("delete", did, "a.txt")
        self.e.put(did, "c.txt", b"c", expect=True)
        self.e.unhide(po)
        # the returning store must not resurrect a.txt
        self.assertEqual(self.e.get(did, "a.txt")[0], 3)
        ch = self.e.ok("check")
        self.assertFalse(ch["healthy"])
        self.assertFalse(ch["dirs"][0]["retired"][0]["fenced"])
        rep = self.e.ok("repair", did)
        self.assertEqual(rep["retired_fenced"], 1)
        self.assertTrue(self.e.ok("check")["healthy"])
        # rebuild from the retired store alone: read-only, latest unknown
        cand, rb = self.e.rebuild("cand-retired.db", [po])
        self.assertEqual(rb["dirs"][0]["state"], "partial")
        # rebuild from everything: a.txt stays deleted, retired store is just history
        cand2, rb2 = self.e.rebuild("cand-all.db", [self.e.store_path(s) for s in self.e.ids])
        self.assertTrue(rb2["complete"], rb2)
        newstate = os.path.join(self.e.root, "state2")
        self.e.ok("promote", cand2, state=newstate)
        self.assertEqual(self.e.get(did, "a.txt", state=newstate)[0], 3)
        self.assertEqual(self.e.get(did, "c.txt", state=newstate)[2], b"c")
        self.e.put(did, "d.txt", b"d", state=newstate, expect=True)

    def test_rebalance_refusals(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        new = [s for s in self.e.ids if s not in d["stores"]][0]
        self.e.err("invalid_argument", "rebalance", did, new, old)  # new store already assigned
        self.e.err("invalid_argument", "rebalance", did, old, old)
        self.e.err("not_found", "rebalance", did, old, "f" * 32)
        # survivor missing -> unprovable, nothing frozen
        self.e.hide(self.e.store_path(keep))
        self.e.err("unprovable", "rebalance", did, old, new)
        self.e.unhide(self.e.store_path(old) if False else [p for p in self.e.paths if not os.path.exists(p)][0])
        self.assertEqual(self.e.dir_status(did)["state"], "ok")
        # R=1 with its only replica missing cannot be replaced
        single = self.e.mkdir("single", 1)
        only = single["stores"][0]
        other = [s for s in self.e.ids if s != only][0]
        self.e.hide(self.e.store_path(only))
        self.e.err("unprovable", "rebalance", single["id"], only, other)

    def test_interrupted_rebalance_resumes(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        new = [s for s in self.e.ids if s not in d["stores"]][0]
        for point in ["rebalance_after_freeze", "rebalance_after_stage", "rebalance_after_decision",
                      "after_commit_store", "rebalance_after_publish"]:
            code, _ = self.e.run("rebalance", did, old, new, env={"OKDISK_CRASH": point})
            self.assertEqual(code, CRASH_EXIT, point)
            st = self.e.dir_status(did)
            self.assertFalse(st["writable"], point)
            self.e.run("put", did, "blocked", self.e.write("b", b"b"), expect=None)
            self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha\n")
            doc = self.e.ok("rebalance", did, old, new)
            self.assertEqual(sorted(doc["stores"]), sorted([keep, new]))
            self.assertEqual(self.e.dir_status(did)["state"], "ok")
            self.e.put(did, "after-" + point, b"x", expect=True)
            self.assertTrue(self.e.ok("check")["healthy"], point)
            old, new = new, old  # move back and forth

    def test_single_replica_rebalance_and_fence_evidence(self):
        self.e.register_all()
        d = self.e.mkdir("one", 1)
        did = d["id"]
        self.e.put(did, "f", b"only copy", expect=True)
        old = d["stores"][0]
        new = [s for s in self.e.ids if s != old][0]
        po, pn = self.e.store_path(old), self.e.store_path(new)
        # crash after the cutover decision, before anything is published: the freeze on the only
        # replica is the evidence that a newer generation may exist elsewhere
        code, _ = self.e.run("rebalance", did, old, new, env={"OKDISK_CRASH": "rebalance_after_decision"})
        self.assertEqual(code, CRASH_EXIT)
        _, rb = self.e.rebuild("c1.db", [po])
        self.assertEqual(rb["dirs"][0]["state"], "partial")
        _, rb = self.e.rebuild("c1b.db", [po, pn])
        self.assertEqual(rb["dirs"][0]["state"], "ok")
        # crash after the new store received the assignment (the old one got it first)
        code, _ = self.e.run("rebalance", did, old, new, env={"OKDISK_CRASH": "after_commit_store"})
        self.assertEqual(code, CRASH_EXIT)
        _, rb = self.e.rebuild("c2.db", [po])
        self.assertEqual(rb["dirs"][0]["state"], "partial", "old replica alone must not claim the head")
        _, rb = self.e.rebuild("c3.db", [pn])
        self.assertEqual(rb["dirs"][0]["state"], "ok")
        doc = self.e.ok("rebalance", did, old, new)
        self.assertEqual(doc["stores"], [new])
        self.assertTrue(doc["old_store_fenced"])
        self.assertEqual(self.e.get(did, "f")[2], b"only copy")
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_stale_single_replica_candidate_not_promoted_after_freeze(self):
        self.e.register_all()
        d = self.e.mkdir("one", 1)
        did = d["id"]
        self.e.put(did, "f", b"v1", expect=True)
        old = d["stores"][0]
        new = [s for s in self.e.ids if s != old][0]
        po = self.e.store_path(old)
        cand, rb = self.e.rebuild("c-before.db", [po])
        self.assertEqual(rb["dirs"][0]["state"], "ok")
        code, _ = self.e.run("rebalance", did, old, new, env={"OKDISK_CRASH": "rebalance_after_freeze"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("candidate_invalid", "promote", cand, state=os.path.join(self.e.root, "fresh"))

    def test_pre_cutover_transition_can_be_redirected(self):
        d = self.setup_dir()
        did = d["id"]
        old, keep = d["stores"]
        spare = [s for s in self.e.ids if s not in d["stores"]]
        code, _ = self.e.run("rebalance", did, old, spare[0], env={"OKDISK_CRASH": "rebalance_after_stage"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("frozen", "put", did, "x", self.e.write("x", b"x"))
        doc = self.e.ok("rebalance", did, old, spare[1])
        self.assertIn("transition_aborted", [w["code"] for w in doc["warnings"]])
        self.assertIn(spare[1], doc["stores"])
        self.assertTrue(self.e.ok("check")["healthy"])


def _register_all_extra(self):
    return self.register_all()


Env.register_all_extra = _register_all_extra


class RebuildTest(Base):
    def test_rebuild_every_subset_and_order(self):
        e = self.e
        e.add_store_dir("s3")
        ids = e.register_all()
        r2 = e.mkdir("two", 2)
        r3 = e.mkdir("three", 3)
        for d in (r2, r3):
            e.put(d["id"], "f.txt", b"F-" + d["name"].encode(), expect=True)
            e.put(d["id"], "g.txt", b"G", expect=True)
            e.ok("delete", d["id"], "g.txt")
        live = {d["id"]: e.dir_status(d["id"]) for d in (r2, r3)}
        paths = [e.store_path(s) for s in ids]
        n = 0
        for k in range(1, len(paths) + 1):
            for subset in itertools.combinations(paths, k):
                results = []
                for order in (list(subset), list(reversed(subset))):
                    n += 1
                    cand, doc = e.rebuild("cand-%d.db" % n, order)
                    results.append({x["id"]: (x["state"], x.get("generation")) for x in doc["dirs"]})
                self.assertEqual(results[0], results[1], "scan order must not matter")
                sub_ids = {s for s in ids if e.store_path(s) in subset}
                for d in (r2, r3):
                    members = set(d["stores"])
                    state, gen = results[0].get(d["id"], ("unavailable", None))
                    if members <= sub_ids:
                        self.assertEqual(state, "ok", (subset, d["name"]))
                        self.assertEqual(gen, live[d["id"]]["generation"])
                    elif members & sub_ids:
                        self.assertEqual(state, "partial", (subset, d["name"]))
                    else:
                        self.assertEqual(state, "unavailable", (subset, d["name"]))
        # a full rebuild equals the live index
        cand, doc = e.rebuild("cand-full.db", paths)
        self.assertTrue(doc["complete"])
        st2 = os.path.join(e.root, "st-full")
        e.ok("promote", cand, state=st2)
        for d in (r2, r3):
            self.assertEqual(e.ok("list", d["id"], state=st2)["files"], e.ok("list", d["id"])["files"])
            self.assertEqual(e.dir_status(d["id"], state=st2)["generation"], live[d["id"]]["generation"])

    def test_partial_promotion_is_sticky_read_only(self):
        d = self.setup_dir()
        did = d["id"]
        p0 = self.e.store_path(d["stores"][0])
        cand, doc = self.e.rebuild("cand-p.db", [p0])
        self.assertFalse(doc["complete"])
        st2 = os.path.join(self.e.root, "st-partial")
        self.e.ok("promote", cand, state=st2)
        code, g, data = self.e.get(did, "a.txt", state=st2)
        self.assertEqual(data, b"alpha\n")
        self.assertTrue(g["latest_unknown"])
        self.e.err("read_only", "put", did, "x", self.e.write("x", b"x"), state=st2)
        self.e.err("read_only", "repair", did, state=st2)
        self.e.err("refused", "cleanup-plan", state=st2)
        # the other store reappearing does not silently clear the state
        self.assertEqual(self.e.dir_status(did, state=st2)["state"], "partial")
        self.e.err("read_only", "put", did, "x", self.e.write("x", b"x"), state=st2)
        # only a full rebuild + promotion does
        cand2, doc2 = self.e.rebuild("cand-p2.db", [self.e.store_path(s) for s in d["stores"]])
        self.e.ok("promote", cand2, state=st2)
        self.e.put(did, "x", b"x", state=st2, expect=True)

    def test_conflicting_histories_and_clones(self):
        d = self.setup_dir()
        did = d["id"]
        p0, p1 = (self.e.store_path(s) for s in d["stores"])
        # a store copied before divergence + a cloned catalog writing to it = diverging history
        clone_state = os.path.join(self.e.root, "state-clone")
        shutil.copytree(self.e.state, clone_state)
        self.e.put(did, "main", b"main", expect=True)
        cp = os.path.join(self.e.root, "clone-of-s0")
        shutil.copytree(p0, cp, symlinks=True)
        cand, doc = self.e.rebuild("cand-dup.db", [p0, cp], expect="conflict")
        self.assertIn("clone", doc["message"])
        # divergence: rewrite member 1's last commit with a different valid record via the clone catalog
        g = self.e.dir_status(did)["generation"]
        last = os.path.join(p1, "dirs", did, "commits", "%020d.json" % g)
        os.chmod(last, 0o600)
        rec = json.loads(open(last).read())
        rec["path"] = "evil"
        with open(last, "w") as f:
            f.write(json.dumps(rec, separators=(",", ":")) + "\n")
        cand, doc = self.e.rebuild("cand-conf.db", [p0, p1])
        self.assertEqual(doc["dirs"][0]["state"], "conflict")
        st2 = os.path.join(self.e.root, "st-conf")
        self.e.ok("promote", cand, state=st2)
        self.e.err("conflict", "put", did, "x", self.e.write("x", b"x"), state=st2)

    def test_unreadable_fences_mean_latest_unknown(self):
        d = self.setup_dir()
        did = d["id"]
        members = [self.e.store_path(x) for x in d["stores"]]
        _, rb = self.e.rebuild("c-ok.db", members)
        self.assertEqual(rb["dirs"][0]["state"], "ok")
        bad_freeze = os.path.join(members[0], "dirs", did, "freeze.json")
        os.mkdir(bad_freeze)  # unreadable as a record
        _, rb = self.e.rebuild("c-f.db", members)
        self.assertEqual(rb["dirs"][0]["state"], "partial")
        self.assertTrue(rb["dirs"][0]["latest_unknown"])
        self.e.err("frozen", "put", did, "x", self.e.write("x", b"x"))  # writers fail closed too
        os.rmdir(bad_freeze)
        with open(os.path.join(members[1], "dirs", did, "retired.json"), "w") as f:
            f.write("{not json")
        _, rb = self.e.rebuild("c-r.db", members)
        self.assertEqual(rb["dirs"][0]["state"], "partial")

    def test_rebuild_is_read_only_and_refuses_bad_inputs(self):
        d = self.setup_dir()
        before = {p: tree_snapshot(p) for p in self.e.paths}
        cand, doc = self.e.rebuild("cand-ro.db", self.e.paths)
        self.assertEqual(before, {p: tree_snapshot(p) for p in self.e.paths})
        self.e.rebuild("cand-ro.db", self.e.paths, expect="exists")
        empty = self.e.add_store_dir("empty")
        self.e.rebuild("cand-x.db", [empty], expect="invalid_argument")
        self.e.run("rebuild", os.path.join(self.e.paths[0], "c.db"), self.e.paths[0], state="", expect="unsafe_path")
        self.e.run("rebuild", os.path.join(self.e.state, "c.db"), self.e.paths[0], expect="unsafe_path")


class PromoteTest(Base):
    def test_promote_backup_regression_and_identity(self):
        d = self.setup_dir()
        did = d["id"]
        paths = [self.e.store_path(s) for s in self.e.ids]
        cand, _ = self.e.rebuild("cand-1.db", paths)
        doc = self.e.ok("promote", cand)
        self.assertTrue(os.path.exists(doc["backup"]))
        # the backup is a usable database of the previous state
        bstate = os.path.join(self.e.root, "from-backup")
        os.mkdir(bstate, 0o700)
        shutil.copy(doc["backup"], os.path.join(bstate, "okdisk.db"))
        self.assertEqual(self.e.dir_status(did, state=bstate)["generation"], self.e.dir_status(did)["generation"])
        # live state moves on -> the old candidate would regress it
        self.e.put(did, "newer", b"n", expect=True)
        self.e.err("regression_refused", "promote", cand)
        # candidates must be candidates of this catalog
        self.e.err("candidate_invalid", "promote", os.path.join(self.e.state, "okdisk.db"))
        other = Env(self, nstores=1)
        try:
            other.register_all()
            ocand, _ = other.rebuild("o.db", other.paths)
            self.e.err("candidate_invalid", "promote", ocand)
        finally:
            other.cleanup()
        # a store moved/replaced after the rebuild invalidates the candidate
        cand2, _ = self.e.rebuild("cand-2.db", paths)
        self.e.hide(paths[0])
        self.e.err("candidate_invalid", "promote", cand2)
        self.e.unhide(paths[0])
        self.e.ok("promote", cand2)
        self.e.put(did, "after-promote", b"p", expect=True)

    def test_promote_refuses_pending_tampered_and_non_ancestor(self):
        d = self.setup_dir()
        did = d["id"]
        self.e.ok("delete", did, "a.txt")
        cand, _ = self.e.rebuild("cand.db", self.e.paths)
        # tampered entries / resurrected tombstone in the candidate are caught by re-deriving history
        for sql in ("UPDATE entries SET deleted=0, object='%s', size=6 WHERE path='a.txt'" % sha(b"alpha\n"),
                    "UPDATE entries SET size=size+1 WHERE path='bin/b.dat'",
                    "DELETE FROM entries WHERE path='a.txt'"):
            bad = os.path.join(self.e.root, "bad-%d.db" % time.monotonic_ns())
            shutil.copy(cand, bad)
            con = sqlite3.connect(bad)
            con.execute(sql)
            con.commit()
            con.close()
            self.e.err("candidate_invalid", "promote", bad)
        bad = os.path.join(self.e.root, "bad-idem.db")
        self.e.put(did, "k", b"k", key="idem-k", expect=True)
        cand_k, _ = self.e.rebuild("cand-k.db", self.e.paths)
        shutil.copy(cand_k, bad)
        con = sqlite3.connect(bad)
        con.execute("UPDATE idem SET object=? WHERE key='idem-k'", ("0" * 64,))
        con.commit()
        con.close()
        self.e.err("candidate_invalid", "promote", bad)
        # stores moved on after the rebuild: promoting into a fresh state must not claim the old head
        fresh = os.path.join(self.e.root, "fresh-state")
        self.e.put(did, "later", b"later", expect=True)
        self.e.err("candidate_invalid", "promote", cand_k, state=fresh)
        # a live head that is not an ancestor of the candidate's head is refused
        self.e.put(did, "x", b"x", expect=True)
        cand2, _ = self.e.rebuild("cand2.db", self.e.paths)
        live = os.path.join(self.e.state, "okdisk.db")
        con = sqlite3.connect(live)
        g = con.execute("SELECT head_gen FROM dirs WHERE dir_id=?", (did,)).fetchone()[0]
        real = con.execute("SELECT head_hash FROM dirs WHERE dir_id=?", (did,)).fetchone()[0]
        con.execute("UPDATE dirs SET head_gen=?, head_hash=? WHERE dir_id=?", (g - 1, "f" * 64, did))
        con.commit()
        self.e.err("regression_refused", "promote", cand2)
        con.execute("UPDATE dirs SET head_gen=?, head_hash=? WHERE dir_id=?", (g, real, did))
        con.commit()
        con.close()
        # live in-doubt decisions must be resolved, not overwritten
        code, _ = self.e.put(did, "q", b"q", env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("refused", "promote", cand2)
        self.e.ok("repair", did)

    def test_promote_crash_keeps_old_database(self):
        d = self.setup_dir()
        cand, _ = self.e.rebuild("cand.db", self.e.paths)
        code, _ = self.e.run("promote", cand, env={"OKDISK_CRASH": "promote_before_rename"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertEqual(self.e.ok("status")["kind"], "authoritative")
        self.e.ok("promote", cand)


class CleanupTest(Base):
    def test_plan_apply_trash_purge(self):
        d = self.setup_dir()
        did = d["id"]
        self.e.put(did, "a.txt", b"alpha v2\n", expect=True)  # old object now unreferenced
        code, _ = self.e.put(did, "orphan", b"orphan bytes", env={"OKDISK_CRASH": "after_objects"})
        self.assertEqual(code, CRASH_EXIT)
        before = {p: tree_snapshot(p) for p in self.e.paths}
        plan = self.e.ok("cleanup-plan")
        self.assertEqual(before, {p: tree_snapshot(p) for p in self.e.paths}, "plan is a dry run")
        kinds = {}
        for it in plan["items"]:
            kinds.setdefault(it["kind"], set()).add(os.path.basename(it["path"]))
        self.assertIn(sha(b"alpha\n"), kinds["object"])
        self.assertIn(sha(b"orphan bytes"), kinds["object"])
        self.assertNotIn(sha(b"alpha v2\n"), kinds["object"])
        self.assertIn("prepare", kinds)
        res = self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertGreater(res["moved_to_trash"], 0)
        self.assertEqual(res["skipped"], 0)
        self.e.err("plan_invalid", "cleanup-apply", plan["plan_id"])
        self.assertEqual(self.e.get(did, "a.txt")[2], b"alpha v2\n")
        self.assertEqual(self.e.get(did, "bin/b.dat")[2], bytes(range(256)) * 9)
        self.assertTrue(self.e.ok("check")["healthy"])
        # history and tombstones are retained: a full rebuild still matches
        cand, doc = self.e.rebuild("cand-c.db", self.e.paths)
        self.assertTrue(doc["complete"])
        plan2 = self.e.ok("cleanup-plan")
        self.assertIn("purge", {i["kind"] for i in plan2["items"]})
        res2 = self.e.ok("cleanup-apply", plan2["plan_id"])
        self.assertGreater(res2["purged"], 0)
        for p in self.e.paths:
            self.assertEqual(os.listdir(os.path.join(p, "trash")) if os.path.exists(os.path.join(p, "trash")) else [], [])

    def test_plan_never_touches_store_identity(self):
        d = self.setup_dir()
        plan = self.e.ok("cleanup-plan")
        for it in plan["items"]:
            self.assertNotIn("..", it["path"].split("/"), it)
            self.assertNotIn(os.path.basename(it["path"]), ("okdisk-store.json", "okdisk-store.lock"), it)
            if it["kind"] == "object":
                self.assertRegex(it["path"], r"^objects/[0-9a-f]{2}/[^/]+$")
        self.e.ok("cleanup-apply", plan["plan_id"])
        for p in self.e.paths:
            self.assertTrue(os.path.exists(os.path.join(p, "okdisk-store.json")))
        self.assertTrue(all(s["online"] for s in self.e.ok("status")["stores"]))

    def test_older_catalog_cannot_trash_newer_objects(self):
        d = self.setup_dir()
        did = d["id"]
        old_state = os.path.join(self.e.root, "state-old")
        shutil.copytree(self.e.state, old_state)
        self.e.put(did, "new.bin", b"committed by the newer catalog", expect=True)
        self.e.err("conflict", "cleanup-plan", state=old_state)
        self.assertEqual(self.e.get(did, "new.bin")[2], b"committed by the newer catalog")

    def test_cleanup_keeps_undecided_payload_for_repair(self):
        self.e.register_all()
        old_state = os.path.join(self.e.root, "state-old")
        shutil.copytree(self.e.state, old_state)  # copied before the directory even exists
        d = self.e.mkdir("docs", 2)
        did = d["id"]
        payload = b"decided by the newer catalog only"
        code, _ = self.e.put(did, "undecided", payload, key="u1", env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        plan = self.e.ok("cleanup-plan", state=old_state)
        self.assertNotIn(sha(payload), {os.path.basename(i["path"]) for i in plan["items"]})
        self.e.ok("cleanup-apply", plan["plan_id"], state=old_state)
        self.e.ok("repair", did)
        self.assertEqual(self.e.get(did, "undecided")[2], payload)
        _, again = self.e.put(did, "undecided", payload, key="u1", expect=True)
        self.assertTrue(again["replayed"])

    def test_incomplete_reference_scan_refuses(self):
        self.e.register_all()
        old_state = os.path.join(self.e.root, "state-old")
        shutil.copytree(self.e.state, old_state)
        d = self.e.mkdir("docs", 2)  # unknown to the old catalog
        did = d["id"]
        for i in range(3):
            self.e.put(did, "f%d" % i, b"payload %d" % i, expect=True)
        # injected partial scan
        self.e.err("refused", "cleanup-plan", env={"OKDISK_FAIL": "refs_scan"})
        # a gap in an unknown directory's history: the later payload must stay in place
        p0 = self.e.store_path(d["stores"][0])
        commits = os.path.join(p0, "dirs", did, "commits")
        hidden = os.path.join(self.e.root, "hidden-commit")
        os.rename(os.path.join(commits, "%020d.json" % 2), hidden)
        self.e.err("refused", "cleanup-plan", state=old_state)
        self.assertTrue(os.path.exists(self.e.obj_path(p0, sha(b"payload 2"))))
        os.rename(hidden, os.path.join(commits, "%020d.json" % 2))
        # with the history intact the old catalog keeps every object of the unknown directory
        plan = self.e.ok("cleanup-plan", state=old_state)
        objs = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        for i in range(3):
            self.assertNotIn(sha(b"payload %d" % i), objs)
        self.e.ok("cleanup-apply", plan["plan_id"], state=old_state)
        for i in range(3):
            self.assertEqual(self.e.get(did, "f%d" % i)[2], b"payload %d" % i)

    def test_stale_plan_and_gates(self):
        d = self.setup_dir()
        did = d["id"]
        self.e.put(did, "a.txt", b"v2", expect=True)
        plan = self.e.ok("cleanup-plan")
        self.e.put(did, "b.txt", b"b", expect=True)
        self.e.err("plan_stale", "cleanup-apply", plan["plan_id"])
        self.e.err("plan_invalid", "cleanup-apply", "0" * 32)
        # offline store -> partial view -> refused
        self.e.hide(self.e.paths[2])
        self.e.err("refused", "cleanup-plan")
        self.e.unhide(self.e.paths[2])
        # in-doubt -> refused
        code, _ = self.e.put(did, "q", b"q", env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("refused", "cleanup-plan")
        self.e.ok("repair", did)
        # object re-referenced between plan and apply is skipped, not deleted
        self.e.put(did, "c.txt", b"c1", expect=True)
        self.e.put(did, "c.txt", b"c2", expect=True)
        plan = self.e.ok("cleanup-plan")
        self.assertIn(sha(b"c1"), {os.path.basename(i["path"]) for i in plan["items"]})
        # items are revalidated one by one at apply time: an item that changed is skipped
        tmpf = os.path.join(self.e.paths[0], "tmp", "leftover.tmp")
        with open(tmpf, "w") as f:
            f.write("partial")
        plan = self.e.ok("cleanup-plan")
        self.assertIn("tmp/leftover.tmp", {i["path"] for i in plan["items"]})
        os.unlink(tmpf)
        with open(tmpf, "w") as f:
            f.write("a different file now")
        res = self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertEqual(res["skipped"], 1)
        self.assertTrue(os.path.exists(tmpf))
        self.assertEqual(self.e.get(did, "c.txt")[2], b"c2")


if __name__ == "__main__":
    if not os.path.exists(CLI):
        raise SystemExit("okdiskctl not built: %s" % CLI)
    unittest.main()
