#!/usr/bin/env python3
"""Media-fault fixes (FAULTS.md F2, F3, F6) against the real v2 okdiskctl, synthetic data only.

    make -f linux/core.mk core BUILD=build/fault
    OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/media_fault_test.py -v

Reuses the isolated rig of durability_fault_test.py (fresh mkdtemp root per test, plain directory
stores, LD_PRELOAD fault shim for one subprocess at a time, external SHA-256 expectations). Strict:
a missing okdiskctl / shim or running as root fails (DFAULT_STRICT=1 is the default there).

  * EioRepairTest      - a read error (EIO) is never evidence of corruption: nothing is quarantined,
                         moved or rewritten, and the only (damaged) copy is kept until a verified
                         replacement exists.
  * DivergenceTest     - proven bitrot in a commit record is repaired from the authoritative chain;
                         a genuine divergent history (real forks, both member orders, and a forged
                         same-txid record that a successor builds on) is refused and left untouched.
  * FullDiskTest       - ENOSPC/EDQUOT/EIO keep their meaning through put, prepare, commit (in_doubt
                         after the decision, with cause/txid/generation), SQLite, repair and
                         rebalance; non-empty messages; exit codes.
  * HttpMappingTest    - the service maps no_space to 507 and in_doubt to 503 + Retry-After, passing
                         cause/txid/generation through.
"""
import hashlib
import json
import os
import shutil
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
sys.path.insert(0, os.path.join(HERE, "..", "service"))

import durability_fault_test as dft  # noqa: E402
from durability_fault_test import Base, sha, tree  # noqa: E402


def quarantined(paths):
    n = []
    for p in paths:
        q = os.path.join(p, "quarantine")
        if os.path.isdir(q):
            n += [os.path.join(q, x) for x in os.listdir(q)]
    return n


def commit_path(store, d, gen):
    return os.path.join(store, "dirs", d, "commits", "%020d.json" % gen)


def read(p):
    with open(p, "rb") as f:
        return f.read()


def write_ro(p, data):
    if os.path.exists(p):
        os.chmod(p, 0o600)
    with open(p, "wb") as f:
        f.write(data)
    os.chmod(p, 0o400)


# ======================================================================================
# F2: transient read errors never quarantine intact bytes
# ======================================================================================
class EioRepairTest(Base):
    def test_eio_on_every_object_copy_changes_nothing(self):
        d = self.setup_dir()
        before = self.r.stores_tree()
        f_all = {"prefix": self.r.root, "match": "/objects/", "op": "read", "errno": "EIO"}
        rep = self.r.ok("repair", d, fault=f_all)
        self.assert_fired()
        self.evidence(repair_under_eio=rep)
        self.assertFalse(rep["complete"], rep)
        for m in rep["members"]:
            self.assertEqual(m["result"], "incomplete", m)
            self.assertNotIn("unrecoverable_objects", m, "a read error is not an unrecoverable object")
            self.assertGreaterEqual(m["unreadable_objects"], 1, m)
            self.assertEqual(m["error_code"], "io_error", m)
            self.assertIn("Input/output error", m["error"], m)
            self.assertIn("left in place", m["error"], m)
        self.assertEqual(rep["objects_copied"], 0, rep)
        self.assertEqual(quarantined(self.r.paths), [], "an intact copy was quarantined after EIO")
        self.assertEqual(self.r.stores_tree(), before, "repair under EIO changed store bytes")
        # fault gone: everything exact, nothing to repair
        self.verify(d)
        self.verify_on_stores(d)
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["complete"], rep)
        self.assertEqual(rep["objects_copied"], 0, rep)
        self.check_healthy()
        self.fresh_recovery()

    def test_eio_on_good_copy_keeps_damaged_last_copy_until_verified_source(self):
        """m0's copy is rotten, m1's (the only good one) is unreadable during repair: nothing moves.
        Once m1 reads again, repair replaces m0's copy and preserves the damaged bytes."""
        d = self.setup_dir()
        m = self.r.members(d)
        big = self.exp[d]["big.bin"]
        p0 = self.r.obj(self.r.path_of(m[0]), sha(big))
        self.r.flip(p0, offset=4097)
        rotten = sha(read(p0))
        before = self.r.stores_tree()
        f1 = {"prefix": os.path.join(self.r.path_of(m[1]), "objects"), "op": "read", "errno": "EIO"}
        rep = self.r.ok("repair", d, fault=f1)
        self.assert_fired()
        self.evidence(repair_good_copy_unreadable=rep)
        self.assertFalse(rep["complete"], rep)
        self.assertEqual(self.r.stores_tree(), before, "a change was made without a verified source")
        self.assertEqual(quarantined(self.r.paths), [])
        mem = {x["store"]: x for x in rep["members"]}
        self.assertEqual(mem[m[0]]["error_code"], "io_error", mem)   # no source could be read
        self.assertEqual(mem[m[1]]["error_code"], "io_error", mem)   # own copy unreadable
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["complete"], rep)
        self.assertEqual(rep["objects_copied"], 1, rep)
        q = quarantined([self.r.path_of(m[0])])
        self.assertEqual([sha(read(x)) for x in q], [rotten], "damaged copy must be preserved")
        self.verify(d)
        self.verify_on_stores(d)
        self.check_healthy()
        self.fresh_recovery()

    def test_eio_reading_commit_record_is_not_quarantined(self):
        d = self.setup_dir()
        m = self.r.members(d)
        before = self.r.stores_tree()
        f = {"prefix": os.path.join(self.r.path_of(m[1]), "dirs"), "match": "/commits/", "op": "read",
             "errno": "EIO"}
        rep = self.r.ok("repair", d, fault=f)
        self.assert_fired()
        self.evidence(repair_record_eio=rep)
        self.assertFalse(rep["complete"], rep)
        mem = {x["store"]: x for x in rep["members"]}
        self.assertEqual(mem[m[1]]["result"], "failed", mem)
        self.assertEqual(mem[m[1]]["error_code"], "io_error", mem)
        self.assertEqual(quarantined(self.r.paths), [])
        self.assertEqual(self.r.stores_tree(), before)
        self.assertTrue(self.r.ok("repair", d)["complete"])
        self.verify(d)
        self.check_healthy()


    def test_fstat_eio_on_intact_record_and_object_is_not_quarantined(self):
        """A failing fstat says nothing about the content: neither an intact commit record nor an
        intact object may be classified as corrupt and moved."""
        d = self.setup_dir()
        m = self.r.members(d)
        before = self.r.stores_tree()
        for match in ("/commits/", "/objects/"):
            with self.subTest(match=match):
                f = {"prefix": self.r.path_of(m[1]), "match": match, "op": "fstat", "errno": "EIO"}
                rep = self.r.ok("repair", d, fault=f)
                self.assert_fired()
                self.evidence(match=match, repair_fstat_eio=rep)
                self.assertFalse(rep["complete"], rep)
                mem = {x["store"]: x for x in rep["members"]}[m[1]]
                self.assertEqual(mem["error_code"], "io_error", mem)
                self.assertEqual(quarantined(self.r.paths), [])
                self.assertEqual(self.r.stores_tree(), before, "fstat EIO changed store bytes")
        self.assertTrue(self.r.ok("repair", d)["complete"])
        self.verify(d)
        self.check_healthy()


# ======================================================================================
# F3: proven bitrot vs genuine divergent history
# ======================================================================================
class DivergenceTest(Base):
    def _flip_time(self, path):
        raw = read(path)
        i = raw.index(b"}", raw.index(b'"time":')) - 1
        self.r.flip(path, offset=i)

    def test_parseable_rot_old_record_repaired_and_dbless_needs_repair(self):
        d = self.setup_dir()
        m = self.r.members(d)
        self.put_ok(d, "later.txt", b"one more generation")
        rec = commit_path(self.r.path_of(m[1]), d, 2)
        good = read(rec)
        self._flip_time(rec)
        rotten = read(rec)
        # DB-less view (copies): the damaged record has an authentic successor -> needs_repair
        copies = []
        for p in self.r.paths:
            c = os.path.join(self.r.root, "copy-" + os.path.basename(p))
            shutil.copytree(p, c, symlinks=True)
            copies.append(c)
        for order in (copies, list(reversed(copies))):
            _, rb = self.r.rebuild(order)
            self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "needs_repair", rb)
        rep = self.r.ok("repair", d)
        self.evidence(repair_old_rot=rep)
        self.assertTrue(rep["complete"], rep)
        self.assertEqual(rep["records_copied"], 1, rep)
        self.assertEqual(read(rec), good)
        self.assertEqual([read(x) for x in quarantined([self.r.path_of(m[1])])], [rotten])
        self.check_healthy()
        self.put_ok(d, "after.txt", b"after")
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()

    def test_parseable_rot_head_record_repaired_but_dbless_stays_conflict(self):
        d = self.setup_dir()
        m = self.r.members(d)
        g = self.r.dirstat(d)["generation"]
        rec = commit_path(self.r.path_of(m[0]), d, g)
        good = read(rec)
        self._flip_time(rec)
        self.r.put(d, "x", b"blocked", expect="conflict")
        # without the catalog no copy of a damaged head can be proven: never pick one silently
        _, rb = self.r.rebuild(self.r.paths)
        self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["complete"], rep)
        self.assertEqual(read(rec), good)
        self.check_healthy()
        self.put_ok(d, "after.txt", b"after head repair")
        self.verify(d)
        self.fresh_recovery()

    def _forge_same_txid_old_record(self, d, store):
        """Replace generation 2 on `store` with a record claiming the same transaction (time+1);
        returns (path, forged bytes, next-generation path)."""
        rec = commit_path(store, d, 2)
        j = json.loads(read(rec))
        j["time"] += 1
        forged = (json.dumps(j, separators=(",", ":")) + "\n").encode()
        write_ro(rec, forged)
        return rec, forged, commit_path(store, d, 3)

    def test_same_txid_with_unparseable_successor_is_not_selected_by_rebuild(self):
        d = self.setup_dir()
        m = self.r.members(d)
        st = self.r.path_of(m[1])
        rec, forged, nxt = self._forge_same_txid_old_record(d, st)
        write_ro(nxt, b"{not a record")
        for order in (self.r.paths, list(reversed(self.r.paths))):
            _, rb = self.r.rebuild(order)
            self.evidence(rebuild=rb)
            self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)

    def test_same_txid_with_unreadable_successor_is_not_selected_by_rebuild(self):
        d = self.setup_dir()
        m = self.r.members(d)
        st = self.r.path_of(m[1])
        rec, forged, nxt = self._forge_same_txid_old_record(d, st)
        f = {"prefix": os.path.dirname(nxt), "match": os.path.basename(nxt), "op": "read", "errno": "EIO"}
        for order in (self.r.paths, list(reversed(self.r.paths))):
            self.r.n += 1
            cand = os.path.join(self.r.root, "cand-eio-%d.db" % self.r.n)
            rb = self.r.run("rebuild", cand, *order, state="", fault=f)
            self.assert_fired()
            self.evidence(rebuild_eio=rb)
            self.assertTrue(rb["ok"], rb)
            self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)
        # control: once the successor reads again it proves the damage -> needs_repair
        _, rb = self.r.rebuild(self.r.paths)
        self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "needs_repair", rb)

    def _fork(self, forked_index):
        """Real divergent history: store m[forked_index] holds a genuinely committed generation
        N+1 (its own txid) that the catalog never saw; the catalog and the other member hold a
        different N+1. Built with two real puts and snapshots (same root inodes)."""
        d = self.setup_dir()
        m = self.r.members(d)
        fork_store = self.r.path_of(m[forked_index])
        dbp = os.path.join(self.r.state, "okdisk.db")
        db0 = read(dbp)
        snaps = {sid: self.r.snapshot_store(self.r.path_of(sid), "pre-" + sid) for sid in m}
        self.r.ok("put", d, "fork.txt", self.r.inp(b"fork side"))
        g = self.r.dirstat(d)["generation"]
        fork_snap = self.r.snapshot_store(fork_store, "fork")
        fork_rec = read(commit_path(fork_store, d, g))
        with open(dbp, "wb") as f:
            f.write(db0)
        for sid in m:
            self.r.restore_contents(self.r.path_of(sid), snaps[sid])
        self.put_ok(d, "fork.txt", b"catalog side")
        self.r.restore_contents(fork_store, fork_snap)
        self.assertNotEqual(json.loads(fork_rec)["txid"],
                            json.loads(read(commit_path(self.r.path_of(m[1 - forked_index]), d, g)))["txid"])
        return d, m, fork_store, g, fork_rec

    def _assert_fork_refused(self, d, m, fork_store, g, fork_rec, beyond_head=False):
        """beyond_head: the forked store also holds a generation past the catalog head. Since the
        catalog proof (CATALOG-FIX.md) any such generation means the catalog may be behind, so
        every command that answers from the index refuses at top level with `conflict` (reads
        included; never downgraded to latest_unknown) instead of repair reporting a member."""
        before = self.r.stores_tree()
        if beyond_head:
            rep = self.r.run("repair", d, expect="conflict")
            self.evidence(repair_fork=rep)
            self.assertIn("newer than the catalog head", rep["message"], rep)
        else:
            rep = self.r.ok("repair", d)
            self.evidence(repair_fork=rep)
            self.assertFalse(rep["complete"], rep)
            bad = [x for x in rep["members"] if x["store"] == self.r.ids[self.r.paths.index(fork_store)]][0]
            self.assertEqual((bad["result"], bad["error_code"]), ("failed", "conflict"), bad)
            self.assertIn("divergent", bad["error"])
        self.assertEqual(read(commit_path(fork_store, d, g)), fork_rec, "a forked record was overwritten")
        self.assertEqual(quarantined(self.r.paths), [], "a forked record was moved")
        self.assertEqual(self.r.stores_tree(), before, "refused repair changed bytes")
        self.r.put(d, "nope", b"no", expect="conflict")
        self.assertEqual(self.r.stores_tree(), before)
        if beyond_head:
            # reads must not serve the index as current while a store holds unknown newer history
            self.r.run("list", d, expect="conflict")
            for k in self.exp[d]:
                doc, data = self.r.get(d, k)
                self.assertEqual((doc.get("error"), data), ("conflict", None), doc)
            self.assertEqual(self.r.stores_tree(), before, "refused reads changed bytes")
        else:
            self.verify(d, allow_degraded=True)  # reads stay index-driven and exact
        for order in (self.r.paths, list(reversed(self.r.paths))):
            _, rb = self.r.rebuild(order)
            self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)

    def test_damaged_shared_record_before_genuine_fork_stays_conflict(self):
        """Two genuine branches share generation g-1; the forked store's copy of g-1 is damaged
        while its own distinct g is intact. Damage variants: parseable (same txid, time flipped),
        truncated (unparseable), and a read EIO during the rebuild. A successor proves at most which
        record belongs at g-1, never which branch follows: never select a history."""
        for variant in ("time", "truncate", "eio"):
            with self.subTest(variant=variant):
                self.r.cleanup()
                self.r = dft.Rig(self, 3)
                self.exp = {}
                d, m, fork_store, g, fork_rec = self._fork(1)
                shared = commit_path(fork_store, d, g - 1)
                fault = None
                if variant == "time":
                    self._flip_time(shared)
                elif variant == "truncate":
                    raw = read(shared)
                    write_ro(shared, raw[:len(raw) // 2])
                else:
                    fault = {"prefix": os.path.dirname(shared), "match": os.path.basename(shared),
                             "op": "read", "errno": "EIO"}
                before = self.r.stores_tree()
                for order in (self.r.paths, list(reversed(self.r.paths))):
                    self.r.n += 1
                    cand = os.path.join(self.r.root, "cand-fork-%d.db" % self.r.n)
                    rb = self.r.run("rebuild", cand, *order, state="", fault=fault)
                    if fault:
                        self.assert_fired()
                    self.evidence(variant=variant, rebuild_damaged_before_fork=rb)
                    self.assertTrue(rb["ok"], rb)
                    self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)
                rep = self.r.ok("repair", d, fault=fault)
                bad = {x["store"]: x for x in rep["members"]}[m[1]]
                self.assertEqual(bad["result"], "failed", bad)
                self.assertIn(bad["error_code"], ("conflict", "io_error"), bad)
                self.assertFalse(rep["complete"], rep)
                self.assertEqual(self.r.stores_tree(), before, "store bytes changed")
                self.assertEqual(read(commit_path(fork_store, d, g)), fork_rec)

    def test_eio_on_forked_head_never_selects_a_branch(self):
        """The forked store's head (a genuine divergent generation g) is unreadable during the
        DB-less rebuild: the other branch must not be reported as the current history. Once the
        record reads again, the fork is visible: conflict."""
        for forked in (0, 1):
            with self.subTest(forked_member=forked):
                self.r.cleanup()
                self.r = dft.Rig(self, 3)
                self.exp = {}
                d, m, fork_store, g, fork_rec = self._fork(forked)
                head = commit_path(fork_store, d, g)
                fault = {"prefix": os.path.dirname(head), "match": os.path.basename(head), "op": "read",
                         "errno": "EIO"}
                before = self.r.stores_tree()
                for order in (self.r.paths, list(reversed(self.r.paths))):
                    self.r.n += 1
                    cand = os.path.join(self.r.root, "cand-head-eio-%d.db" % self.r.n)
                    rb = self.r.run("rebuild", cand, *order, state="", fault=fault)
                    self.assert_fired()
                    self.evidence(forked=forked, rebuild_head_eio=rb)
                    self.assertTrue(rb["ok"], rb)
                    x = {x["id"]: x for x in rb["dirs"]}[d]
                    self.assertNotIn(x["state"], ("ok", "needs_repair"), x)
                    self.assertEqual(x["state"], "partial", x)
                    self.assertTrue(x["latest_unknown"], x)
                self.assertEqual(self.r.stores_tree(), before)
                for order in (self.r.paths, list(reversed(self.r.paths))):
                    _, rb = self.r.rebuild(order)
                    self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "conflict", rb)
                self.assertEqual(read(head), fork_rec)

    def test_eio_on_newer_generation_with_equal_prefix_is_order_independent(self):
        """Both stores verify through generation g; only one holds g+1 and it is unreadable during
        the rebuild. Whichever store is listed first: latest unknown, never a current history."""
        d = self.setup_dir()
        m = self.r.members(d)
        self.put_ok(d, "newer.txt", b"generation only one store still has")
        g1 = self.r.dirstat(d)["generation"]
        lag = commit_path(self.r.path_of(m[0]), d, g1)
        os.chmod(lag, 0o600)
        os.unlink(lag)  # m0 lags: it verifies only through g1-1
        newer = commit_path(self.r.path_of(m[1]), d, g1)
        fault = {"prefix": os.path.dirname(newer), "match": os.path.basename(newer), "op": "read", "errno": "EIO"}
        before = self.r.stores_tree()
        for order in (self.r.paths, list(reversed(self.r.paths))):
            self.r.n += 1
            cand = os.path.join(self.r.root, "cand-newer-eio-%d.db" % self.r.n)
            rb = self.r.run("rebuild", cand, *order, state="", fault=fault)
            self.assert_fired()
            self.evidence(rebuild_newer_eio=rb)
            x = {x["id"]: x for x in rb["dirs"]}[d]
            self.assertEqual((x["state"], x["latest_unknown"]), ("partial", True), x)
        self.assertEqual(self.r.stores_tree(), before)
        for order in (self.r.paths, list(reversed(self.r.paths))):
            _, rb = self.r.rebuild(order)
            x = {x["id"]: x for x in rb["dirs"]}[d]
            self.assertEqual((x["state"], x["generation"]), ("needs_repair", g1), x)

    def test_unparseable_old_record_with_matching_suffix_needs_repair(self):
        """Control for the above: same damage, no fork after it -> needs_repair, then repaired."""
        d = self.setup_dir()
        m = self.r.members(d)
        self.put_ok(d, "later.txt", b"one more generation")
        rec = commit_path(self.r.path_of(m[1]), d, 2)
        good = read(rec)
        write_ro(rec, good[:len(good) // 2])
        for order in (self.r.paths, list(reversed(self.r.paths))):
            _, rb = self.r.rebuild(order)
            self.assertEqual({x["id"]: x["state"] for x in rb["dirs"]}[d], "needs_repair", rb)
        self.assertTrue(self.r.ok("repair", d)["complete"])
        self.assertEqual(read(rec), good)
        self.check_healthy()

    def test_genuine_fork_on_first_member_refused(self):
        self._assert_fork_refused(*self._fork(0))

    def test_genuine_fork_on_second_member_refused(self):
        self._assert_fork_refused(*self._fork(1))

    def test_forged_same_txid_with_successor_building_on_it_is_divergent(self):
        """A record claiming the catalog's txid is still a fork when the store's next generation
        links to it by hash: txid equality never overrides a successor."""
        d = self.setup_dir()
        m = self.r.members(d)
        g = self.r.dirstat(d)["generation"]
        st = self.r.path_of(m[1])
        head = read(commit_path(st, d, g))
        j = json.loads(head)
        j["time"] += 1
        forged = (json.dumps(j, separators=(",", ":")) + "\n").encode()
        nxt = dict(j, generation=g + 1, parent=hashlib.sha256(forged).hexdigest(), txid="ab" * 16,
                   op="delete", path="small.txt", object="", size=0, prepare="", time=j["time"] + 5)
        nxt_raw = (json.dumps(nxt, separators=(",", ":")) + "\n").encode()
        write_ro(commit_path(st, d, g), forged)
        write_ro(commit_path(st, d, g + 1), nxt_raw)
        self._assert_fork_refused(d, m, st, g, forged, beyond_head=True)
        self.assertEqual(read(commit_path(st, d, g + 1)), nxt_raw)


# ======================================================================================
# F6: full disk / I/O context through put, rebalance, repair and in_doubt
# ======================================================================================
class FullDiskTest(Base):
    def _tmp(self, sid):
        return os.path.join(self.r.path_of(sid), "tmp")

    def _no_leftovers(self):
        for p in self.r.paths:
            t = os.path.join(p, "tmp")
            self.assertEqual(os.listdir(t) if os.path.isdir(t) else [], [], p)

    def _exit(self, *args, fault=None):
        """Run once more to read the exit code (Rig.run asserts ok == (rc == 0) only)."""
        import subprocess
        e = {k: v for k, v in os.environ.items() if not k.startswith(("OKDISK_", "DFAULT_")) and k != "LD_PRELOAD"}
        e.update({"LD_PRELOAD": dft.shim_path(), "DFAULT_LOG": self.r.flog})
        e.update({"DFAULT_" + k.upper(): str(v) for k, v in fault.items()})
        return subprocess.run([dft.CLI, "--state", self.r.state] + list(args), capture_output=True, env=e).returncode

    def test_payload_enospc_edquot_eio_codes_messages_exit(self):
        d = self.setup_dir()
        m = self.r.members(d)
        data = dft.blob("full", 200000)
        cases = (("ENOSPC", {"op": "write", "bytes": 100000}, "no_space", "No space left on device"),
                 ("EDQUOT", {"op": "write", "bytes": 0}, "no_space", "Disk quota exceeded"),
                 ("EIO", {"op": "fsync", "fds": "1"}, "replica_unavailable", "Input/output error"))
        for errno_, f, code, text in cases:
            with self.subTest(errno=errno_):
                fault = dict(f, prefix=self._tmp(m[1]), errno=errno_)
                doc = self.r.put(d, "big2.bin", data, expect=code, fault=fault)
                self.assert_fired()
                self.evidence(errno=errno_, put=doc)
                self.assertEqual(doc["cause"], "no_space" if code == "no_space" else "io_error", doc)
                self.assertIn(text, doc["message"], doc)
                self.assertIn(m[1], doc["message"], "the failing store must be named")
                self._no_leftovers()
                rc = self._exit("put", d, "big2.bin", self.r.inp(data), fault=fault)
                self.r.fault_lines()
                self.assertEqual(rc, 4, "no_space/replica_unavailable exit with OKD_EXIT_UNAVAILABLE")
        self.put_ok(d, "big2.bin", data)
        self.verify(d)

    def test_prepare_enospc_is_no_space(self):
        d = self.setup_dir()
        m = self.r.members(d)
        doc = self.r.put(d, "p.txt", b"prepare", expect="no_space",
                         fault={"prefix": self._tmp(m[1]), "op": "write", "fds": "2"})
        self.assert_fired()
        self.assertEqual(doc["cause"], "no_space")
        self.assertIn("prepare on store %s failed" % m[1], doc["message"])
        self.assertIn("No space left on device", doc["message"])
        self.verify(d)

    def test_commit_enospc_after_decision_is_in_doubt_with_cause(self):
        d = self.setup_dir()
        m = self.r.members(d)
        data = b"decided, then the disk filled"
        doc = self.r.put(d, "c.txt", data, "key-c", expect="in_doubt",
                         fault={"prefix": self._tmp(m[1]), "op": "write", "fds": "3"})
        self.assert_fired()
        self.evidence(in_doubt=doc)
        self.assertEqual(doc["cause"], "no_space", doc)
        self.assertEqual(len(doc["txid"]), 32)
        self.assertIsInstance(doc["generation"], int)
        self.assertIn("No space left on device", doc["message"])
        self.assertIn(m[1], doc["message"])
        rep = self.r.ok("repair", d)
        self.assertTrue(rep["resolved_in_doubt"], rep)
        self.exp[d]["c.txt"] = data
        retry = self.r.ok("put", d, "c.txt", self.r.inp(data), "key-c")
        self.assertTrue(retry["replayed"])
        self.assertEqual(retry["generation"], doc["generation"])
        self.verify(d)

    def test_sqlite_full_decision_and_finalize(self):
        d = self.setup_dir()
        doc = self.r.put(d, "dec.txt", b"decision", expect="no_space", fault={
            "prefix": self.r.state, "match": "okdisk.db", "op": "write", "errno": "ENOSPC"})
        self.assert_fired()
        self.assertIn("full", doc["message"])
        doc = self.r.put(d, "fin.txt", b"finalize", expect="in_doubt", fault={
            "prefix": self.r.state, "match": "okdisk.db-journal", "op": "write", "fds": "2"})
        self.assert_fired()
        self.assertEqual(doc["cause"], "no_space", doc)
        self.assertTrue(self.r.ok("repair", d)["resolved_in_doubt"])
        self.exp[d]["fin.txt"] = b"finalize"
        self.verify(d)

    def test_repair_copy_enospc_reports_no_space(self):
        d = self.setup_dir()
        m = self.r.members(d)
        big = self.exp[d]["big.bin"]
        self.r.flip(self.r.obj(self.r.path_of(m[1]), sha(big)))
        rep = self.r.ok("repair", d, fault={"prefix": self._tmp(m[1]), "op": "write", "bytes": 4096})
        self.assert_fired()
        mem = {x["store"]: x for x in rep["members"]}[m[1]]
        self.assertEqual(mem["error_code"], "no_space", mem)
        self.assertIn("No space left on device", mem["error"])
        self.assertFalse(rep["complete"])
        self.assertTrue(self.r.ok("repair", d)["complete"])
        self.verify(d)
        self.verify_on_stores(d)

    def test_rebalance_staging_enospc_and_eio(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        doc = self.r.run("rebalance", d, m[1], spare, expect="no_space",
                         fault={"prefix": self._tmp(spare), "op": "write", "bytes": 100000})
        self.assert_fired()
        self.evidence(rebalance_enospc=doc)
        self.assertEqual(doc["cause"], "no_space")
        self.assertIn("stays frozen", doc["message"])
        self.assertIn("No space left on device", doc["message"])
        self.assertEqual(doc["message"].count("No space left on device"), 1, "garbled/repeated message")
        doc = self.r.run("rebalance", d, m[1], spare, expect="replica_unavailable",
                         fault={"prefix": self._tmp(spare), "op": "fsync", "errno": "EIO"})
        self.assert_fired()
        self.assertEqual(doc["cause"], "io_error")
        self.assertIn("Input/output error", doc["message"])
        self.verify(d)
        doc = self.r.ok("rebalance", d, m[1], spare)
        self.assertIn(spare, doc["stores"])
        self.verify(d)
        self.verify_on_stores(d)
        self.fresh_recovery()

    def test_rebalance_survivor_fence_enospc_is_no_space(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        doc = self.r.run("rebalance", d, m[1], spare, expect="no_space",
                         fault={"prefix": self._tmp(m[0]), "op": "create"})
        self.assert_fired()
        self.evidence(fence_enospc=doc)
        self.assertEqual(doc["cause"], "no_space")
        self.assertIn("cannot fence survivor %s" % m[0], doc["message"])
        self.assertIn("No space left on device", doc["message"])
        self.verify(d)
        self.assertIn(spare, self.r.ok("rebalance", d, m[1], spare)["stores"])
        self.verify(d)
        self.verify_on_stores(d)

    def test_rebalance_sqlite_full_in_each_transaction_is_no_space(self):
        """Journal ENOSPC in the transition insert (1st write txn), the staged phase (2nd) and the
        cutover decision (3rd): each is no_space with SQLite's own message, and the rebalance
        can be resumed afterwards."""
        for k in ("1", "2", "3"):
            with self.subTest(journal=k):
                self.r.cleanup()
                self.r = dft.Rig(self, 3)
                self.exp = {}
                d = self.setup_dir()
                m = self.r.members(d)
                spare = [s for s in self.r.ids if s not in m][0]
                doc = self.r.run("rebalance", d, m[1], spare, expect="no_space", fault={
                    "prefix": self.r.state, "match": "okdisk.db-journal", "op": "write", "fds": k})
                self.assert_fired()
                self.evidence(journal=k, rebalance=doc)
                self.assertIn("full", doc["message"], doc)
                self.assertNotIn("cannot rollback", doc["message"], doc)
                self.verify(d)
                self.assertIn(spare, self.r.ok("rebalance", d, m[1], spare)["stores"])
                self.verify(d)
                self.verify_on_stores(d)
                self.check_healthy()


# ======================================================================================
# HTTP mapping (service layer, no network)
# ======================================================================================
class HttpMappingTest(unittest.TestCase):
    def setUp(self):
        from okdisk_service import cli, httpbase, userapi
        self.cli, self.httpbase, self.userapi = cli, httpbase, userapi

    def _send(self, exc):
        sent = {}

        class H:
            send_http_error = self.httpbase.BaseHandler.send_http_error

            def send_json(self, status, obj, headers=None):
                sent.update(status=status, body=obj, headers=headers or {})

        H().send_http_error(self.userapi.cli_http_error(exc))
        return sent

    def test_no_space_is_507_with_cause(self):
        exc = self.cli.CliError("no_space", {"ok": False, "error": "no_space", "cause": "no_space",
                                             "message": "store x: write object: No space left on device"})
        s = self._send(exc)
        self.assertEqual(s["status"], 507)
        self.assertEqual(s["body"]["error"], "no_space")
        self.assertEqual(s["body"]["cause"], "no_space")
        self.assertIn("No space left", s["body"]["message"])
        self.assertNotIn("Retry-After", s["headers"])

    def test_in_doubt_after_decision_stays_503_with_cause_and_txid(self):
        exc = self.cli.CliError("in_doubt", {"ok": False, "error": "in_doubt", "cause": "no_space",
                                             "txid": "ab" * 16, "generation": 7, "message": "m"})
        s = self._send(exc)
        self.assertEqual(s["status"], 503)
        self.assertEqual(s["headers"].get("Retry-After"), "30")
        self.assertEqual((s["body"]["cause"], s["body"]["txid"], s["body"]["generation"]),
                         ("no_space", "ab" * 16, 7))

    def test_io_error_cause_on_replica_unavailable_is_503(self):
        exc = self.cli.CliError("replica_unavailable", {"error": "replica_unavailable", "cause": "io_error"})
        s = self._send(exc)
        self.assertEqual(s["status"], 503)
        self.assertEqual(s["body"]["cause"], "io_error")

    def test_unexpected_payload_fields_not_passed(self):
        exc = self.cli.CliError("conflict", {"error": "conflict", "secret": "x", "cause": {"nested": 1}})
        s = self._send(exc)
        self.assertEqual(s["status"], 409)
        self.assertNotIn("secret", s["body"])
        self.assertNotIn("cause", s["body"])


# evidence file (DFAULT_EVIDENCE) and removal of the compiled shim's temp dir
tearDownModule = dft.tearDownModule


if __name__ == "__main__":
    unittest.main()
