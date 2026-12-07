#!/usr/bin/env python3
"""Catalog-proof regressions (F1, F5, F4, F7): the index must agree with the verified on-store
history before anything answers from it, and cleanup must never trash or purge live bytes.

Run from the repository root (strict; every scenario uses its own temporary stores):

    make -f linux/core.mk core BUILD=build/fault
    OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/catalog_proof_test.py -v
    # or: make catalog-proof

The rig, expectations and fresh-recovery helpers come from durability_fault_test.py. Expected
content is kept outside the system under test; refusals are checked to change no store bytes.
See linux/testing/CATALOG-FIX.md.
"""
import json
import os
import shutil
import sqlite3
import subprocess
import sys
import tempfile
import time
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)
import durability_fault_test as dft  # noqa: E402

from durability_fault_test import Base, blob, sha, tree, open_read  # noqa: E402

CRASH_EXIT = 86
REPO = os.path.abspath(os.path.join(HERE, "..", ".."))


def no_dup_keys(pairs):
    keys = [k for k, _ in pairs]
    dups = sorted({k for k in keys if keys.count(k) > 1})
    if dups:
        raise ValueError("duplicate JSON keys: %s" % dups)
    return dict(pairs)


class ProofBase(Base):
    def db(self, state=None):
        return os.path.join(state or self.r.state, "okdisk.db")

    def sql(self, *stmts, state=None):
        con = sqlite3.connect(self.db(state))
        try:
            for s in stmts:
                if isinstance(s, tuple):
                    con.execute(*s)
                else:
                    con.execute(s)
            con.commit()
        finally:
            con.close()

    def query(self, q, args=(), state=None):
        con = sqlite3.connect("file:%s?mode=ro" % self.db(state), uri=True)
        try:
            return con.execute(q, args).fetchall()
        finally:
            con.close()

    def cache_path(self, d, state=None):
        return os.path.join(state or self.r.state, "proof", d)

    def refused_everywhere(self, d, read_codes, paths, write_codes=None, cleanup_codes=None):
        """Every answer from the index is refused and nothing on any store changes."""
        before = self.r.stores_tree()
        for p in paths:
            doc, data = self.r.get(d, p)
            self.assertFalse(doc["ok"], "get %s answered from a bad index: %r" % (p, doc))
            self.assertIn(doc["error"], read_codes, doc)
        lst = self.r.run("list", d)
        self.assertFalse(lst["ok"], "list answered from a bad index: %r" % lst)
        self.assertIn(lst["error"], read_codes, lst)
        self.r.put(d, "probe.txt", b"must not be written", expect=tuple(write_codes or read_codes))
        self.r.run("delete", d, "small.txt", expect=tuple(write_codes or read_codes))
        self.r.run("preflight", d, expect=tuple(write_codes or read_codes))
        plan = self.r.run("cleanup-plan", expect=tuple(cleanup_codes or ("refused", "conflict", "corrupt")))
        chk = self.r.ok("check")
        self.assertFalse(chk["healthy"], chk)
        self.assertEqual(self.r.stores_tree(), before, "a refused command changed store bytes")
        return chk, plan

    def recover_and_verify(self):
        cand, rb = self.r.rebuild(self.r.paths)
        st = self.r.fresh_state()
        self.r.ok("promote", cand, state=st)
        for d in self.exp:
            self.verify(d, state=st)
            self.verify_on_stores(d, state=st)
        self.check_healthy(state=st)
        return st


# ======================================================================================
# F1: a rolled-back (older) STATE database
# ======================================================================================
class RolledBackCatalogTest(ProofBase):
    def _rolled_back(self):
        d = self.setup_dir()
        old_db = open_read(self.db())
        self.put_ok(d, "small.txt", b"v2: newer content")
        self.delete_ok(d, "big.bin")
        self.put_ok(d, "new.txt", b"created after the copy")
        with open(self.db(), "wb") as f:
            f.write(old_db)
        return d

    def test_every_read_refused_not_just_changed_files(self):
        d = self._rolled_back()
        # changed, deleted, unchanged and newer-than-the-copy files: all refused, never "not_found"
        chk, _ = self.refused_everywhere(d, ("conflict",), ["small.txt", "big.bin", "dir/empty", "new.txt"],
                                         write_codes=("conflict", "replica_stale"), cleanup_codes=("conflict",))
        dd = [x for x in chk["dirs"] if x["id"] == d][0]
        self.assertTrue(dd.get("catalog_behind"), dd)
        st = self.r.dirstat(d)
        self.assertTrue(st["catalog_behind"], st)
        self.assertFalse(st["writable"], st)
        self.assertTrue(st["latest_unknown"], st)
        self.evidence(status=st)
        # the documented recovery: rebuild from all stores and promote over the stale DB
        cand, rb = self.r.rebuild(self.r.paths)
        self.r.ok("promote", cand)
        self.verify(d)
        self.check_healthy()
        self.put_ok(d, "after.txt", b"after recovery")
        self.verify(d)
        self.recover_and_verify()

    def test_promote_backup_restored_in_place(self):
        d = self.setup_dir()
        cand, _ = self.r.rebuild(self.r.paths)
        self.r.ok("promote", cand)  # leaves STATE/backups/okdisk-*.db
        self.put_ok(d, "small.txt", b"newer than the backup")
        self.delete_ok(d, "dir/empty")
        backups = sorted(os.listdir(os.path.join(self.r.state, "backups")))
        self.assertTrue(backups)
        shutil.copyfile(os.path.join(self.r.state, "backups", backups[-1]), self.db())
        doc, _ = self.r.get(d, "small.txt")
        self.assertEqual(doc.get("error"), "conflict", doc)
        doc, _ = self.r.get(d, "dir/empty")
        self.assertEqual(doc.get("error"), "conflict", "deleted file served from a restored backup: %r" % doc)

    def test_gap_beyond_head_still_detected(self):
        """The newer history is detected even when the record right after the stale head is gone."""
        d = self._rolled_back()
        head = self.r.dirstat(d)["generation"]
        for sid in self.r.members(d):
            p = os.path.join(self.r.path_of(sid), "dirs", d, "commits", "%020d.json" % (head + 1))
            os.chmod(os.path.dirname(p), 0o700)
            self.r.hide(p)
        doc, _ = self.r.get(d, "small.txt")
        self.assertEqual(doc.get("error"), "conflict", doc)
        self.r.run("list", d, expect="conflict")
        self.r.run("cleanup-plan", expect="conflict")
        self.assertFalse(self.r.ok("check")["healthy"])


# ======================================================================================
# F5: damaged or coherently stale index rows
# ======================================================================================
class IndexDisagreementTest(ProofBase):
    def _page(self, name):
        cp = os.path.join(self.r.root, "pagemap.db")
        shutil.copyfile(self.db(), cp)
        con = sqlite3.connect(cp)
        try:
            return con.execute("SELECT rootpage FROM sqlite_master WHERE name=?", (name,)).fetchone()[0]
        finally:
            con.close()
            os.unlink(cp)

    def test_entries_index_page_lost_write_and_zeroed(self):
        for variant in ("lost_write", "zeroed"):
            with self.subTest(variant=variant):
                if self.r.ids:
                    self.r.cleanup()
                    self.r = dft.Rig(self, 3)
                    self.exp = {}
                self.r.register_all()
                d = self.r.ok("mkdir", "docs", 2)["id"]
                self.exp[d] = {}
                page = self._page("sqlite_autoindex_entries_1")
                old_page = open_read(self.db())[(page - 1) * 4096:page * 4096]
                for k, v in {"small.txt": b"alpha\n", "big.bin": blob("big", 300 * 1024 + 17),
                             "more/one": blob("one", 5000)}.items():
                    self.put_ok(d, k, v)
                raw = bytearray(open_read(self.db()))
                if variant == "lost_write":
                    raw[(page - 1) * 4096:page * 4096] = old_page
                else:
                    raw[(page - 1) * 4096 + 100:page * 4096] = b"\x00" * (4096 - 100)
                good = open_read(self.db())
                with open(self.db(), "wb") as f:
                    f.write(raw)
                chk, _ = self.refused_everywhere(d, ("corrupt", "io_error"), ["small.txt", "more/one", "nope"],
                                                 write_codes=("corrupt", "io_error", "replica_stale"))
                self.assertNotEqual(chk["database_integrity"], "ok", chk)
                self.evidence(variant=variant, integrity=chk["database_integrity"])
                # every live byte is still on every member; the stores alone recover everything
                self.verify_on_stores(d)
                with open(self.db(), "wb") as f:
                    f.write(good)
                self.verify(d)
                self.recover_and_verify()

    def _coherent(self, d, *stmts):
        """Apply a logically consistent (integrity_check ok) change to the index rows."""
        self.sql(*stmts)
        con = sqlite3.connect(self.db())
        self.assertEqual(con.execute("PRAGMA integrity_check").fetchone()[0], "ok")
        con.close()

    def test_coherent_stale_entry_row(self):
        d = self.setup_dir()
        old = self.exp[d]["small.txt"]
        row = self.query("SELECT generation, object, size FROM entries WHERE dir_id=? AND path='small.txt'", (d,))[0]
        self.put_ok(d, "small.txt", b"v2 small")
        # the row reverts to its older (valid, consistent) content while the head row stays current
        self._coherent(d, ("UPDATE entries SET generation=?, object=?, size=? WHERE dir_id=? AND path='small.txt'",
                           row + (d,)))
        chk, _ = self.refused_everywhere(d, ("corrupt",), ["small.txt", "big.bin"])
        dd = [x for x in chk["dirs"] if x["id"] == d][0]
        self.assertFalse(dd["index_consistent"], dd)
        self.assertIn({"table": "entries", "key": "small.txt", "problem": "differs_from_history"}, dd["index_problems"])
        self.assertEqual(chk["database_integrity"], "ok")
        self.assertNotEqual(old, self.exp[d]["small.txt"])
        self.recover_and_verify()

    def test_missing_entry_row_is_not_not_found(self):
        d = self.setup_dir()
        self._coherent(d, ("DELETE FROM entries WHERE dir_id=? AND path='big.bin'", (d,)))
        doc, _ = self.r.get(d, "big.bin")
        self.assertEqual(doc.get("error"), "corrupt", "a lost row was reported as %r" % doc)
        chk, _ = self.refused_everywhere(d, ("corrupt",), ["big.bin", "small.txt"])
        dd = [x for x in chk["dirs"] if x["id"] == d][0]
        self.assertIn({"table": "entries", "key": "big.bin", "problem": "missing_from_index"}, dd["index_problems"])
        # check verified the objects from the history, not from the damaged index
        for m in dd["members"]:
            self.assertEqual(m["missing_objects"], 0, m)
        self.recover_and_verify()

    def test_resurrected_tombstone_refused(self):
        d = self.setup_dir()
        self.delete_ok(d, "small.txt")
        self._coherent(d, ("UPDATE entries SET deleted=0, object=?, size=6 WHERE dir_id=? AND path='small.txt'",
                           (sha(b"alpha\n"), d)))
        self.refused_everywhere(d, ("corrupt",), ["small.txt"])
        self.recover_and_verify()

    def test_lost_members_idem_and_retired_rows(self):
        for label, stmt in (("members", "DELETE FROM members WHERE dir_id=? AND pos=1"),
                            ("idem", "DELETE FROM idem WHERE dir_id=?"),
                            ("dirs_epoch", "UPDATE dirs SET epoch=epoch+1 WHERE dir_id=?")):
            with self.subTest(label=label):
                if self.r.ids:
                    self.r.cleanup()
                    self.r = dft.Rig(self, 3)
                    self.exp = {}
                d = self.setup_dir()
                self.put_ok(d, "keyed", b"keyed payload", key="k-1")
                self._coherent(d, (stmt, (d,)))
                self.refused_everywhere(d, ("corrupt", "replica_unavailable"), ["small.txt"],
                                        write_codes=("corrupt", "replica_unavailable", "conflict"))
                # an idempotent replay must not be answered from the bad index either
                rep = self.r.run("put", d, "keyed", self.r.inp(b"keyed payload"), "k-1")
                self.assertFalse(rep["ok"] and rep.get("replayed") is None, rep)
                self.recover_and_verify()

    def test_whole_directory_lost_from_index(self):
        d = self.setup_dir()
        d2 = self.setup_dir(name="other", files={"o.txt": b"other dir"})
        live = {sha(v) for v in self.exp[d].values()}
        members = self.r.members(d)
        self._coherent(d, *[("DELETE FROM %s WHERE dir_id=?" % t, (d,))
                            for t in ("entries", "members", "idem", "retired", "dirs")])
        for args in (("get", d, "small.txt", os.path.join(self.r.root, "x")), ("list", d)):
            doc = self.r.run(*args)
            self.assertEqual(doc.get("error"), "conflict", "lost directory answered as %r" % doc)
        chk = self.r.ok("check")
        self.assertFalse(chk["healthy"])
        self.assertIn(d, {u["dir_id"] for u in chk["unknown_dirs"]})
        # cleanup keeps every object of a directory the index does not know
        plan = self.r.ok("cleanup-plan")
        planned = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        self.assertFalse(planned & live, "objects of the lost directory were planned")
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.verify(d2)
        for sid in members:
            for v in self.exp[d].values():
                self.assertTrue(os.path.isfile(self.r.obj(self.r.path_of(sid), sha(v))))
        self.recover_and_verify()

    def test_dirs_row_lost_but_rows_left(self):
        d = self.setup_dir()
        self._coherent(d, ("DELETE FROM dirs WHERE dir_id=?", (d,)))
        chk = self.r.ok("check")
        self.assertFalse(chk["healthy"])
        self.assertIn(d, chk["orphan_rows"])
        before = self.r.stores_tree()
        self.r.run("cleanup-plan", expect="refused")
        self.assertEqual(self.r.stores_tree(), before)
        self.r.run("list", d, expect="conflict")

    def test_corruption_between_plan_and_apply(self):
        d = self.setup_dir()
        self.put_ok(d, "small.txt", b"v2")  # alpha becomes garbage
        plan = self.r.ok("cleanup-plan")
        self.assertIn(sha(b"alpha\n"), {os.path.basename(i["path"]) for i in plan["items"]})
        self._coherent(d, ("DELETE FROM entries WHERE dir_id=? AND path='big.bin'", (d,)))
        before = self.r.stores_tree()
        app = self.r.run("cleanup-apply", plan["plan_id"])
        self.assertFalse(app["ok"], app)
        self.assertIn(app["error"], ("corrupt", "refused", "plan_stale"))
        self.assertEqual(self.r.stores_tree(), before, "apply touched a store after the index went bad")

    def test_logically_consistent_stale_entries_table(self):
        """The entries/idem rows of an older (valid) copy under the current head row."""
        d = self.setup_dir()
        old = os.path.join(self.r.root, "older.db")
        shutil.copyfile(self.db(), old)
        self.put_ok(d, "small.txt", b"newer")
        self.delete_ok(d, "dir/empty")
        con = sqlite3.connect(self.db())
        con.execute("ATTACH DATABASE ? AS o", (old,))
        con.execute("DELETE FROM entries WHERE dir_id=?", (d,))
        con.execute("INSERT INTO entries SELECT * FROM o.entries WHERE dir_id=?", (d,))
        con.commit()
        con.close()
        self.refused_everywhere(d, ("corrupt",), ["small.txt", "dir/empty", "big.bin"])
        self.recover_and_verify()


# ======================================================================================
# Proof cache: advisory only
# ======================================================================================
class ProofCacheTest(ProofBase):
    def test_cold_warm_and_damaged_cache(self):
        d = self.setup_dir()
        self.verify(d)
        cp = self.cache_path(d)
        self.assertTrue(os.path.isfile(cp), "a verified read records its proof")
        os.unlink(cp)                      # cold: replay from a member
        self.verify(d)
        with open(cp, "r+b") as f:         # damaged: checksum rejects it, replay again
            b = bytearray(f.read())
            b[40] ^= 1
            f.seek(0)
            f.write(b)
        self.verify(d)
        with open(cp, "wb") as f:
            f.write(b"garbage\n")
        self.verify(d)
        # a damaged cache never lets a disagreeing index pass
        self.sql(("DELETE FROM entries WHERE dir_id=? AND path='small.txt'", (d,)))
        doc, _ = self.r.get(d, "big.bin")
        self.assertEqual(doc.get("error"), "corrupt", doc)

    def test_cache_of_other_head_is_not_used(self):
        d = self.setup_dir()
        self.verify(d)
        cp = self.cache_path(d)
        stale = open_read(cp)
        self.put_ok(d, "small.txt", b"v2")
        with open(cp, "wb") as f:
            f.write(stale)
        self.verify(d)
        self.put_ok(d, "x", b"x")
        self.verify(d)

    def test_unprovable_reads_are_explicit(self):
        d = self.setup_dir()
        for sid in self.r.members(d):
            self.r.hide(self.r.path_of(sid))
        os.unlink(self.cache_path(d))
        lst = self.r.ok("list", d)
        self.assertTrue(lst["latest_unknown"], lst)
        self.assertFalse(lst["index_verified"], lst)
        self.assertIn("currency_unproven", [w["code"] for w in lst["warnings"]])
        doc, _ = self.r.get(d, "nope")
        self.assertEqual(doc["error"], "replica_unavailable", "absence asserted without proof: %r" % doc)
        for sid in self.r.members(d):
            self.r.unhide(self.r.path_of(sid))
        self.verify(d)


# ======================================================================================
# F4: a fenced retiree rolled back to its pre-rebalance snapshot
# ======================================================================================
class RetiredRollbackTest(ProofBase):
    def test_check_flags_and_repair_refences(self):
        d = self.setup_dir()
        m = self.r.members(d)
        spare = [s for s in self.r.ids if s not in m][0]
        old = m[0]
        op = self.r.path_of(old)
        snap = self.r.snapshot_store(op, "old")
        rb = self.r.ok("rebalance", d, old, spare)
        self.assertTrue(rb["old_store_fenced"])
        self.put_ok(d, "small.txt", b"v2 after rebalance")
        self.check_healthy()
        self.r.restore_contents(op, snap)   # fence lost (same root inode)
        chk = self.check_healthy(healthy=False)
        dd = [x for x in chk["dirs"] if x["id"] == d][0]
        ret = [r for r in dd["retired"] if r["store"] == old][0]
        self.assertTrue(ret["fenced"])
        self.assertFalse(ret["fence_present"], ret)
        self.assertIn("re-fence", ret["action"])
        self.evidence(retired=ret)
        # cleanup does not release the rolled-back retiree's objects while it lacks its fence
        old_objs = {os.path.basename(k) for k, v in tree(op).items() if k.startswith("objects/") and v[2]}
        plan = self.r.ok("cleanup-plan")
        from_old = [i for i in plan["items"] if i["store"] == old and i["kind"] == "object"]
        self.assertEqual(from_old, [], "objects of a retiree that lost its fence were planned")
        self.assertTrue(any(n.get("dir_id") == d and n.get("store") == old for n in plan["notes"]), plan["notes"])
        self.r.ok("cleanup-apply", plan["plan_id"])
        rep = self.r.ok("repair", d)
        self.assertGreaterEqual(rep["retired_fenced"], 1, rep)
        self.assertTrue(os.path.exists(os.path.join(op, "dirs", d, "retired.json")))
        self.check_healthy()
        # once re-fenced its copies are real garbage and are collected
        plan = self.r.ok("cleanup-plan")
        from_old = {os.path.basename(i["path"]) for i in plan["items"] if i["store"] == old and i["kind"] == "object"}
        self.assertTrue(from_old and from_old <= old_objs, plan["items"])
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.verify(d)
        self.verify_on_stores(d)
        # a DB-less rebuild from the re-fenced retiree alone cannot claim the directory
        cand, rbd = self.r.rebuild([op])
        got = {x["id"]: x for x in rbd["dirs"]}.get(d)
        self.assertTrue(got is None or got["state"] != "ok", rbd)
        self.recover_and_verify()


# ======================================================================================
# F7: duplicate JSON key; UB sort of an empty set
# ======================================================================================
class HygieneTest(ProofBase):
    def test_cleanup_apply_json_has_unique_keys(self):
        d = self.setup_dir()
        self.put_ok(d, "small.txt", b"v2")
        plan = self.r.ok("cleanup-plan")
        p = subprocess.run([dft.CLI, "--state", self.r.state, "cleanup-apply", plan["plan_id"]], capture_output=True,
                           env={k: v for k, v in os.environ.items() if not k.startswith("OKDISK_")}, timeout=60)
        doc = json.loads(p.stdout.decode(), object_pairs_hook=no_dup_keys)
        self.assertTrue(doc["ok"], doc)
        self.assertIsInstance(doc["skipped"], int)
        self.assertIsInstance(doc["skipped_items"], list)
        for cmd in (["check"], ["status"], ["list", d], ["cleanup-plan"]):
            p = subprocess.run([dft.CLI, "--state", self.r.state] + cmd, capture_output=True, timeout=60)
            json.loads(p.stdout.decode(), object_pairs_hook=no_dup_keys)

    def test_ubsan_empty_sets_halt_on_error(self):
        cc = shutil.which(os.environ.get("CC", "cc")) or shutil.which("gcc") or shutil.which("clang")
        if not cc:
            (self.fail if dft.STRICT else self.skipTest)("no C compiler for the UBSan build")
        bdir = tempfile.mkdtemp(prefix="okdisk-ubsan-")
        try:
            p = subprocess.run(["make", "-s", "-f", "linux/core.mk", "core", "BUILD=" + bdir, "OPT=-O1 -g",
                                "EXTRA_CFLAGS=-fsanitize=undefined -fno-sanitize-recover=undefined"],
                               cwd=REPO, capture_output=True, timeout=600)
            if p.returncode != 0:
                (self.fail if dft.STRICT else self.skipTest)("UBSan build failed: %s" % p.stderr.decode()[-400:])
            ub = os.path.join(bdir, "okdiskctl")
            env = {k: v for k, v in os.environ.items() if not k.startswith("OKDISK_")}
            env["UBSAN_OPTIONS"] = "halt_on_error=1:print_stacktrace=1"
            self.r.register_all()

            def run(*a):
                q = subprocess.run([ub, "--state", self.r.state] + list(a), capture_output=True, env=env, timeout=120)
                self.assertNotIn(b"runtime error", q.stderr, q.stderr.decode()[-800:])
                self.assertEqual(len(q.stdout.decode().splitlines()), 1, (a, q.returncode, q.stderr.decode()[-400:]))
                return json.loads(q.stdout.decode(), object_pairs_hook=no_dup_keys)
            # empty catalog (stores, no directories): empty sets everywhere
            self.assertTrue(run("check")["ok"])
            pl = run("cleanup-plan")
            self.assertTrue(pl["ok"], pl)
            self.assertTrue(run("cleanup-apply", pl["plan_id"])["ok"])
            # a store whose only object is garbage: its keep-set is empty while objects/ is not
            solo = run("mkdir", "solo", "1")["id"]
            # (a deleted file's payload stays in the bin since schema v2, so the garbage is the
            # payload of a put that crashed before its decision; the next commit decides it)
            q = subprocess.run([ub, "--state", self.r.state, "put", solo, "gone", self.r.inp(b"deleted payload")],
                               capture_output=True, env=dict(env, OKDISK_CRASH="after_prepare"), timeout=120)
            self.assertNotIn(b"runtime error", q.stderr, q.stderr.decode()[-800:])
            self.assertEqual(q.returncode, 86, q.stderr.decode()[-400:])
            self.assertTrue(run("folder-create", solo, "empty")["ok"])
            self.assertTrue(run("check")["healthy"])
            pl = run("cleanup-plan")
            self.assertIn(sha(b"deleted payload"), {os.path.basename(i["path"]) for i in pl["items"]})
            self.assertTrue(run("cleanup-apply", pl["plan_id"])["ok"])
            pl = run("cleanup-plan")  # purges the trash of a store with an empty keep-set
            self.assertTrue(run("cleanup-apply", pl["plan_id"])["ok"])
            d = run("mkdir", "docs", "2")["id"]
            inp = self.r.inp(b"ub")
            self.assertTrue(run("put", d, "f", inp)["ok"])
            self.assertTrue(run("put", d, "f", self.r.inp(b"ub2"))["ok"])
            self.assertTrue(run("list", d)["ok"])
            self.assertTrue(run("check")["healthy"])
            pl = run("cleanup-plan")
            self.assertTrue(run("cleanup-apply", pl["plan_id"])["ok"])
            # an absurd generation number in a commit file name: no overflow, treated as newer history
            mp = self.r.path_of(run("status")["dirs"][0]["stores"][0])
            huge = os.path.join(mp, "dirs", d, "commits", "9" * 20 + ".json")
            with open(huge, "wb") as f:
                f.write(b"{}\n")
            self.assertEqual(run("get", d, "f", os.path.join(self.r.root, "ub-out"))["error"], "conflict")
            self.assertFalse(run("check")["healthy"])
            self.assertFalse(run("cleanup-plan")["ok"])
            os.unlink(huge)
        finally:
            shutil.rmtree(bdir, ignore_errors=True)


# ======================================================================================
# Cleanup: incomplete evidence is never an empty keep-set
# ======================================================================================
class CleanupEvidenceTest(ProofBase):
    def test_injected_replay_failure_refuses_plan_and_apply(self):
        d = self.setup_dir()
        self.put_ok(d, "small.txt", b"v2")
        before = self.r.stores_tree()
        self.r.run("cleanup-plan", env={"OKDISK_FAIL": "cleanup_replay"}, expect="refused")
        plan = self.r.ok("cleanup-plan")
        self.r.run("cleanup-apply", plan["plan_id"], env={"OKDISK_FAIL": "cleanup_replay"}, expect="refused")
        self.assertEqual(self.r.stores_tree(), before, "a refused cleanup changed store bytes")
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.verify(d)
        self.verify_on_stores(d)

    def _unknown_dir(self):
        """A directory created after the old catalog copy: unknown to the old catalog."""
        self.r.register_all()
        old_state = os.path.join(self.r.root, "state-old")
        shutil.copytree(self.r.state, old_state)
        d = self.setup_dir(name="newer")
        for i in range(3):
            self.put_ok(d, "f%d" % i, blob("u%d" % i, 2000 + i))
        return d, old_state

    def _drop_prepares(self, d, sid):
        pdir = os.path.join(self.r.path_of(sid), "dirs", d, "prepare")
        if os.path.isdir(pdir):
            shutil.move(pdir, os.path.join(self.r.root, "prepare-hidden-" + sid))

    def _assert_kept(self, d, old_state, sid):
        live = {sha(v) for v in self.exp[d].values()}
        plan = self.r.ok("cleanup-plan", state=old_state)
        planned = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object" and i["store"] == sid}
        self.assertFalse(planned & live, "objects of an unknown directory were planned on %s" % sid)
        self.r.ok("cleanup-apply", plan["plan_id"], state=old_state)
        for v in self.exp[d].values():
            self.assertTrue(os.path.isfile(self.r.obj(self.r.path_of(sid), sha(v))))

    def test_unknown_dir_missing_tail_on_one_store(self):
        d, old_state = self._unknown_dir()
        m = self.r.members(d)
        head = self.r.dirstat(d)["generation"]
        tail = os.path.join(self.r.path_of(m[0]), "dirs", d, "commits", "%020d.json" % head)
        os.rename(tail, os.path.join(self.r.root, "tail-hidden"))  # contiguous 1..head-1 remains
        self._drop_prepares(d, m[0])  # decided prepares were cleaned by the newer catalog
        self._assert_kept(d, old_state, m[0])

    def test_unknown_dir_missing_commits_directory_on_one_store(self):
        d, old_state = self._unknown_dir()
        m = self.r.members(d)
        cdir = os.path.join(self.r.path_of(m[0]), "dirs", d, "commits")
        shutil.move(cdir, os.path.join(self.r.root, "commits-hidden"))
        self._drop_prepares(d, m[0])
        self._assert_kept(d, old_state, m[0])

    def test_unknown_dir_hint_only_on_one_store(self):
        d, old_state = self._unknown_dir()
        m = self.r.members(d)
        ddir = os.path.join(self.r.path_of(m[0]), "dirs", d)
        shutil.move(ddir, os.path.join(self.r.root, "dir-hidden"))  # only catalog/<id>.json and objects left
        self._assert_kept(d, old_state, m[0])

    def test_unknown_dir_with_no_history_anywhere_refuses(self):
        d, old_state = self._unknown_dir()
        for p in self.r.paths:
            q = os.path.join(p, "dirs", d)
            if os.path.isdir(q):
                shutil.move(q, os.path.join(self.r.root, "gone-" + os.path.basename(p)))
        before = self.r.stores_tree()
        self.r.run("cleanup-plan", state=old_state, expect="refused")
        self.assertEqual(self.r.stores_tree(), before)


class UnprovenStoreCleanupTest(ProofBase):
    def test_r1_unknown_dir_lost_tail_keeps_objects_and_trash(self):
        """R=1: the only copy of an unknown directory lost its final commit (and its decided
        prepare) but still holds that commit's payload. No other store can prove the head, so
        nothing on that store is released; a store without such data is still cleaned."""
        self.r.register_all()
        known = self.r.ok("mkdir", "known", 1)
        kd, ks = known["id"], known["stores"][0]
        self.exp[kd] = {}
        self.put_ok(kd, "k", b"known v1")
        self.put_ok(kd, "k", b"known v2")          # v1 is real garbage on the known store
        old_state = os.path.join(self.r.root, "state-old")
        shutil.copytree(self.r.state, old_state)  # predates the next directory
        self.r.hide(self.r.path_of(ks))
        solo = self.r.ok("mkdir", "solo", 1)
        sd, ss = solo["id"], solo["stores"][0]
        self.exp[sd] = {}
        self.put_ok(sd, "p1", b"first payload")
        self.put_ok(sd, "p2", b"final payload")
        self.r.unhide(self.r.path_of(ks))
        sp = self.r.path_of(ss)
        head = self.r.dirstat(sd)["generation"]
        os.rename(os.path.join(sp, "dirs", sd, "commits", "%020d.json" % head), os.path.join(self.r.root, "lost-tail"))
        shutil.move(os.path.join(sp, "dirs", sd, "prepare"), os.path.join(self.r.root, "lost-prepares"))
        # an earlier plan's trash on the affected store
        tdir = os.path.join(sp, "trash", "1" * 32)
        os.makedirs(tdir)
        with open(os.path.join(tdir, "tmp_leftover"), "wb") as f:
            f.write(b"old tmp")
        plan = self.r.ok("cleanup-plan", state=old_state)
        objs_on = lambda sid: [i for i in plan["items"] if i["store"] == sid and i["kind"] in ("object", "purge")]
        self.assertEqual(objs_on(ss), [], "objects or trash released on a store with unprovable history")
        self.assertIn(sha(b"known v1"), {os.path.basename(i["path"]) for i in objs_on(ks)},
                      "a store without unknown data is still cleaned")
        self.assertTrue(any(n.get("store") == ss and "unknown" in n.get("note", "") for n in plan["notes"]), plan["notes"])
        self.r.ok("cleanup-apply", plan["plan_id"], state=old_state)
        self.assertTrue(os.path.isfile(self.r.obj(sp, sha(b"final payload"))), "the final payload was trashed")
        self.assertTrue(os.path.isfile(os.path.join(tdir, "tmp_leftover")))
        self.assertFalse(os.path.isfile(self.r.obj(self.r.path_of(ks), sha(b"known v1"))))

    def test_unexpected_trash_entry_is_never_purged(self):
        d = self.setup_dir()
        self.put_ok(d, "small.txt", b"v2")
        plan = self.r.ok("cleanup-plan")
        self.r.ok("cleanup-apply", plan["plan_id"])
        tp = "trash/" + plan["plan_id"]
        plan2 = self.r.ok("cleanup-plan")
        purge = [i for i in plan2["items"] if i["kind"] == "purge" and i["path"] == tp]
        self.assertTrue(purge, plan2)
        # something that cleanup did not put there appears between plan and apply
        victim = os.path.join(self.r.path_of(purge[0]["store"]), tp, "user-notes.txt")
        os.chmod(os.path.dirname(victim), 0o700)
        with open(victim, "wb") as f:
            f.write(b"not cleanup's")
        app = self.r.ok("cleanup-apply", plan2["plan_id"])
        self.assertGreaterEqual(app["skipped"], 1, app)
        self.assertTrue(os.path.isfile(victim), "an unrecognized trash entry was purged")
        os.unlink(victim)
        os.mkdir(victim)  # a nested directory is not ours either
        plan3 = self.r.ok("cleanup-plan")
        self.assertNotIn(tp, {i["path"] for i in plan3["items"] if i["store"] == purge[0]["store"]})
        self.r.ok("cleanup-apply", plan3["plan_id"])
        self.assertTrue(os.path.isdir(victim))
        self.verify(d)


# ======================================================================================
# A fenced retiree may hold the last good copy of a live object
# ======================================================================================
class RetireeLastCopyTest(ProofBase):
    def rebalanced_r1(self):
        d = self.setup_dir(r=1, name="solo1")
        old = self.r.members(d)[0]
        spare = [s for s in self.r.ids if s != old][0]
        rb = self.r.ok("rebalance", d, old, spare)
        self.assertTrue(rb["old_store_fenced"], rb)
        self.assertEqual(self.r.members(d), [spare])
        return d, old, spare

    def test_damaged_replacement_between_plan_and_apply_keeps_retired_copy(self):
        d, old, spare = self.rebalanced_r1()
        h = sha(self.exp[d]["big.bin"])
        op, spp = self.r.path_of(old), self.r.path_of(spare)
        plan = self.r.ok("cleanup-plan")
        planned = {i["path"] for i in plan["items"] if i["store"] == old and i["kind"] == "object"}
        self.assertIn("objects/%s/%s" % (h[:2], h), planned, "healthy replacement: retiree copy is garbage")
        self.r.flip(self.r.obj(spp, h))            # the replacement's only copy rots before apply
        app = self.r.ok("cleanup-apply", plan["plan_id"])
        self.assertGreaterEqual(app["skipped"], 1, app)
        self.assertTrue(os.path.isfile(self.r.obj(op, h)), "the last good copy was trashed")
        self.assertEqual(sha(open_read(self.r.obj(op, h))), h)
        # a fresh plan keeps it too, and says why
        plan = self.r.ok("cleanup-plan")
        self.assertNotIn("objects/%s/%s" % (h[:2], h), {i["path"] for i in plan["items"] if i["store"] == old})
        self.assertTrue(any(n.get("object") == h and n.get("store") == old for n in plan["notes"]), plan["notes"])
        # the other retired copies (replacement healthy) were real garbage and were collected
        small = sha(self.exp[d]["small.txt"])
        self.assertFalse(os.path.exists(self.r.obj(op, small)))
        # once the replacement is repaired from the retained copy's bytes, it is garbage again
        good = open_read(self.r.obj(op, h))
        os.chmod(self.r.obj(spp, h), 0o600)
        with open(self.r.obj(spp, h), "wb") as f:
            f.write(good)
        plan = self.r.ok("cleanup-plan")
        self.assertIn("objects/%s/%s" % (h[:2], h),
                      {i["path"] for i in plan["items"] if i["store"] == old and i["kind"] == "object"})
        self.verify(d)

    def test_retired_copy_in_trash_not_purged_when_replacement_damaged(self):
        d, old, spare = self.rebalanced_r1()
        h = sha(self.exp[d]["big.bin"])
        op, spp = self.r.path_of(old), self.r.path_of(spare)
        plan = self.r.ok("cleanup-plan")
        self.r.ok("cleanup-apply", plan["plan_id"])          # healthy: retiree copies go to trash
        trashed = os.path.join(op, "trash", plan["plan_id"], "objects_%s_%s" % (h[:2], h))
        self.assertTrue(os.path.isfile(trashed))
        self.assertFalse(os.path.exists(self.r.obj(op, h)))
        # (a) damaged before the purge is planned
        good = open_read(self.r.obj(spp, h))
        self.r.flip(self.r.obj(spp, h))
        plan2 = self.r.ok("cleanup-plan")
        tp = "trash/" + plan["plan_id"]
        self.assertNotIn(tp, {i["path"] for i in plan2["items"] if i["store"] == old}, plan2)
        self.assertTrue(any(n.get("object") == h and n.get("path") == tp for n in plan2["notes"]), plan2["notes"])
        self.r.ok("cleanup-apply", plan2["plan_id"])
        self.assertTrue(os.path.isfile(trashed), "the last good copy was purged")
        # (b) healthy when planned, damaged between plan and apply
        os.chmod(self.r.obj(spp, h), 0o600)
        with open(self.r.obj(spp, h), "wb") as f:
            f.write(good)
        plan3 = self.r.ok("cleanup-plan")
        self.assertIn(tp, {i["path"] for i in plan3["items"] if i["store"] == old and i["kind"] == "purge"}, plan3)
        self.r.flip(self.r.obj(spp, h))
        app = self.r.ok("cleanup-apply", plan3["plan_id"])
        self.assertGreaterEqual(app["skipped"], 1, app)
        self.assertTrue(os.path.isfile(trashed), "the last good copy was purged")
        self.assertEqual(sha(open_read(trashed)), h)
        # healthy again: the trash is real garbage and is purged
        os.chmod(self.r.obj(spp, h), 0o600)
        with open(self.r.obj(spp, h), "wb") as f:
            f.write(good)
        plan4 = self.r.ok("cleanup-plan")
        app = self.r.ok("cleanup-apply", plan4["plan_id"])
        self.assertGreaterEqual(app["purged"], 1, app)
        self.assertFalse(os.path.exists(trashed))
        self.verify(d)
        self.verify_on_stores(d)


# ======================================================================================
# Uncertain or divergent currency evidence
# ======================================================================================
class CurrencyEvidenceTest(ProofBase):
    def test_unlistable_history_is_never_a_proof(self):
        d = self.setup_dir()
        m = self.r.members(d)
        for sid in m:
            os.chmod(os.path.join(self.r.path_of(sid), "dirs", d, "commits"), 0o300)  # not listable
        try:
            doc, data = self.r.get(d, "small.txt")
            self.assertTrue(doc["ok"], doc)
            self.assertEqual(data, self.exp[d]["small.txt"])
            self.assertTrue(doc["latest_unknown"], "currency asserted without evidence: %r" % doc)
            doc, _ = self.r.get(d, "nope")
            self.assertEqual(doc["error"], "replica_unavailable", doc)
            self.r.run("delete", d, "nope", expect="replica_unavailable")
            before = self.r.stores_tree()
            self.r.put(d, "x", b"x", expect=("replica_stale", "replica_unavailable", "conflict"))
            self.assertEqual(self.r.stores_tree(), before)
        finally:
            for sid in m:
                os.chmod(os.path.join(self.r.path_of(sid), "dirs", d, "commits"), 0o700)
        self.verify(d)

    def test_unreadable_probe_is_not_absence(self):
        d = self.setup_dir()
        m = self.r.members(d)
        other = [p for p in self.r.paths if p not in [self.r.path_of(x) for x in m]][0]
        bogus = "ab" * 16
        self.r.run("list", bogus, expect="not_found")  # every store answers: really absent
        os.chmod(os.path.join(other, "catalog"), 0)
        os.chmod(os.path.join(other, "dirs"), 0)
        try:
            # an unreadable hint/dir listing cannot prove a directory absent
            self.r.run("list", bogus, expect="replica_unavailable")
            # an unreadable non-member copy might hold newer history: reads flagged, absence refused
            doc, data = self.r.get(d, "small.txt")
            self.assertTrue(doc["ok"] and doc["latest_unknown"], doc)
            self.assertEqual(self.r.get(d, "nope")[0]["error"], "replica_unavailable")
        finally:
            os.chmod(os.path.join(other, "catalog"), 0o700)
            os.chmod(os.path.join(other, "dirs"), 0o700)
        self.r.hide(other)
        self.r.run("list", bogus, expect="replica_unavailable")  # an offline store cannot answer
        self.r.unhide(other)
        self.verify(d)

    def test_file_in_place_of_layout_dir_is_not_absence(self):
        """ENOTDIR (a regular file where dirs/ or catalog/ should be) is layout damage, never proof
        that a directory is absent or that nothing newer exists."""
        d = self.setup_dir()
        m = self.r.members(d)
        other = [p for p in self.r.paths if p not in [self.r.path_of(x) for x in m]][0]
        bogus = "cd" * 16
        self.r.run("list", bogus, expect="not_found")
        for sub in ("dirs", "catalog"):
            os.rename(os.path.join(other, sub), os.path.join(other, sub + ".moved"))
            with open(os.path.join(other, sub), "wb") as f:
                f.write(b"not a directory")
        try:
            self.r.run("list", bogus, expect="replica_unavailable")
            self.assertEqual(self.r.get(bogus, "x")[0]["error"], "replica_unavailable")
            doc, data = self.r.get(d, "small.txt")
            self.assertTrue(doc["ok"] and doc["latest_unknown"], doc)
            self.assertEqual(data, self.exp[d]["small.txt"])
            self.assertEqual(self.r.get(d, "nope")[0]["error"], "replica_unavailable")
        finally:
            for sub in ("dirs", "catalog"):
                os.unlink(os.path.join(other, sub))
                os.rename(os.path.join(other, sub + ".moved"), os.path.join(other, sub))
        self.r.run("list", bogus, expect="not_found")
        self.verify(d)

    def test_divergent_head_on_every_reachable_member_refuses(self):
        d = self.setup_dir()
        m = self.r.members(d)
        head = self.r.dirstat(d)["generation"]
        self.r.hide(self.r.path_of(m[0]))
        rec = os.path.join(self.r.path_of(m[1]), "dirs", d, "commits", "%020d.json" % head)
        raw = open_read(rec)
        doc = json.loads(raw)
        doc["time"] = doc["time"] + 1  # still a valid record, different hash
        os.chmod(rec, 0o600)
        with open(rec, "wb") as f:
            f.write(raw.replace(b'"time":%d' % (doc["time"] - 1), b'"time":%d' % doc["time"]))
        self.assertNotEqual(open_read(rec), raw)
        g, _ = self.r.get(d, "small.txt")
        self.assertEqual(g.get("error"), "conflict", "observed divergence downgraded: %r" % g)
        self.r.run("list", d, expect="conflict")
        with open(rec, "wb") as f:
            f.write(raw)
        self.r.unhide(self.r.path_of(m[0]))
        self.verify(d)


# ======================================================================================
# No false negatives: legitimate operation, degraded reads and real garbage collection
# ======================================================================================
class NoFalseRefusalTest(ProofBase):
    def test_long_history_everything_proven_and_garbage_collected(self):
        d = self.setup_dir()
        d3 = self.setup_dir(r=3, name="triple", files={"t.bin": blob("t", 70000)})
        superseded = set()
        for i in range(12):
            superseded.add(sha(self.exp[d]["small.txt"]))
            self.put_ok(d, "small.txt", b"small v%d" % i)
            self.put_ok(d, "f%d" % i, blob("f%d" % i, 1000 + i), key="key-%d" % i)
            if i % 3 == 2:
                self.delete_ok(d, "f%d" % (i - 1))
        rep = self.r.ok("put", d, "f0", self.r.inp(blob("f0", 1000)), "key-0")
        self.assertTrue(rep["replayed"], rep)
        # bitrot repaired, a rebalance with the old store present, more writes
        m = self.r.members(d)
        self.r.flip(self.r.obj(self.r.path_of(m[0]), sha(self.exp[d]["big.bin"])))
        self.r.ok("repair", d)
        spare = [s for s in self.r.ids if s not in m][0]
        self.r.ok("rebalance", d, m[1], spare)
        self.put_ok(d, "after-rebalance", b"after")
        for dd in (d, d3):
            self.r.ok("preflight", dd)
            lst = self.verify(dd)
            self.assertTrue(lst["index_verified"] and lst["head_proven"], lst)
        chk = self.check_healthy()
        self.assertEqual(chk["database_integrity"], "ok")
        for x in chk["dirs"]:
            self.assertTrue(x["index_consistent"], x)
            self.assertEqual(x["index_problems"], [])
        live = {sha(v) for dd in self.exp.values() for v in dd.values()}
        need = {sid: {sha(v) for dd in self.exp if sid in self.r.members(dd) for v in self.exp[dd].values()}
                for sid in self.r.ids}
        plan = self.r.ok("cleanup-plan")
        for i in plan["items"]:
            if i["kind"] == "object":
                self.assertNotIn(os.path.basename(i["path"]), need[i["store"]], "live object planned: %r" % i)
        planned = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        self.assertTrue((superseded - live) & planned, "superseded objects are real garbage")
        retiree = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object" and i["store"] == m[1]}
        self.assertTrue(retiree & live, "a fenced retiree's copies are released")
        self.r.ok("cleanup-apply", plan["plan_id"])
        plan2 = self.r.ok("cleanup-plan")
        self.assertTrue(any(i["kind"] == "purge" for i in plan2["items"]), plan2)
        app = self.r.ok("cleanup-apply", plan2["plan_id"])
        self.assertGreaterEqual(app["purged"], 1, app)
        for dd in self.exp:
            self.verify(dd)
            self.verify_on_stores(dd)
        self.fresh_recovery()

    def test_degraded_and_in_doubt_reads_stay_available(self):
        d = self.setup_dir()
        m = self.r.members(d)
        self.r.hide(self.r.path_of(m[0]))
        doc, data = self.r.get(d, "big.bin")
        self.assertTrue(doc["ok"], doc)
        self.assertEqual(data, self.exp[d]["big.bin"])
        self.assertTrue(doc["degraded"])
        self.assertFalse(doc["latest_unknown"], doc)
        self.verify(d, allow_degraded=True)
        self.r.unhide(self.r.path_of(m[0]))
        env = {k: v for k, v in os.environ.items() if not k.startswith(("OKDISK_", "DFAULT_")) and k != "LD_PRELOAD"}
        env["OKDISK_CRASH"] = "after_commit_store"  # the record lands on the first member, then the process dies
        p = subprocess.run([dft.CLI, "--state", self.r.state, "put", d, "q.txt", self.r.inp(b"in doubt")],
                           capture_output=True, env=env, timeout=60)
        self.assertEqual(p.returncode, CRASH_EXIT, p)
        self.assertEqual(self.r.dirstat(d)["state"], "in_doubt")
        self.verify(d)  # in doubt: the catalog's own decision on the stores is not "newer history"
        self.r.ok("repair", d)
        self.exp[d]["q.txt"] = b"in doubt"
        self.verify(d)
        self.check_healthy()

    def test_live_object_in_trash_is_not_purged_until_restored(self):
        d = self.setup_dir()
        self.put_ok(d, "small.txt", b"v2")
        plan = self.r.ok("cleanup-plan")
        self.r.ok("cleanup-apply", plan["plan_id"])
        # simulate a live object that ended up in trash (e.g. trashed by an older, buggy version)
        m = self.r.members(d)
        sp = self.r.path_of(m[0])
        h = sha(self.exp[d]["big.bin"])
        tdir = os.path.join(sp, "trash", "0" * 32)
        os.makedirs(tdir)
        os.rename(self.r.obj(sp, h), os.path.join(tdir, "objects_%s_%s" % (h[:2], h)))
        plan = self.r.ok("cleanup-plan")
        self.assertNotIn("trash/" + "0" * 32, {i["path"] for i in plan["items"] if i["store"] == m[0]})
        self.assertTrue(any(n.get("object") == h for n in plan["notes"]), plan["notes"])
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.assertTrue(os.path.exists(os.path.join(tdir, "objects_%s_%s" % (h[:2], h))))
        self.verify(d, allow_degraded=True)
        self.r.ok("repair", d)       # restores objects/ from the other member
        plan = self.r.ok("cleanup-plan")
        self.assertIn("trash/" + "0" * 32, {i["path"] for i in plan["items"] if i["store"] == m[0]})
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.verify(d)
        self.verify_on_stores(d)

    def test_revived_object_trash_is_purged(self):
        d = self.setup_dir()
        old = self.exp[d]["small.txt"]
        self.put_ok(d, "small.txt", b"v2")
        plan = self.r.ok("cleanup-plan")
        self.r.ok("cleanup-apply", plan["plan_id"])
        self.put_ok(d, "revived.txt", old)   # same bytes are live again; objects/ has a fresh copy
        plan = self.r.ok("cleanup-plan")
        self.assertTrue(any(i["kind"] == "purge" for i in plan["items"]), plan)
        app = self.r.ok("cleanup-apply", plan["plan_id"])
        self.assertGreaterEqual(app["purged"], 1)
        self.verify(d)
        self.verify_on_stores(d)

    def test_reads_stay_fast_on_a_longer_history(self):
        d = self.setup_dir(files={})
        n = int(os.environ.get("OKDISK_PROOF_PERF_N", "150"))
        for i in range(n):
            self.put_ok(d, "p/%04d" % (i % 60), b"%d" % i)
        os.unlink(self.cache_path(d))
        t0 = time.monotonic()
        self.r.ok("list", d)          # cold: one replay of the whole history
        cold = time.monotonic() - t0
        t0 = time.monotonic()
        for _ in range(5):
            self.r.ok("list", d)
        warm = (time.monotonic() - t0) / 5
        t0 = time.monotonic()
        self.put_ok(d, "p/0000", b"one more")   # derives the next proof, no replay
        put = time.monotonic() - t0
        t0 = time.monotonic()
        self.r.ok("list", d)
        after = time.monotonic() - t0
        self.evidence(generations=n + 1, cold_list=cold, warm_list=warm, put=put, list_after_put=after)
        self.assertLess(warm, 2.0)
        self.assertLess(after, 2.0)
        self.verify(d)


def main():
    try:
        unittest.main()
    finally:
        if dft._SHIM.get("dir"):
            shutil.rmtree(dft._SHIM["dir"], ignore_errors=True)


if __name__ == "__main__":
    main()
