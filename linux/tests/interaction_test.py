#!/usr/bin/env python3
"""Interaction tests: catalog proof (CATALOG-FIX.md) x media errors (MEDIA-FIX.md) x hot-journal
recovery (JOURNAL-FIX.md), against the real v2 okdiskctl. Synthetic data in private mkdtemp roots.

    make -f linux/core.mk core BUILD=build/fault
    OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/interaction_test.py -v
    (or: make interaction)

Each suite was written against one fix in isolation. These tests combine them:

  * ProofEioTest        - EIO while the proof reads its evidence (head records, the proof cache,
                          the STATE DB, cleanup's replay). An unreadable piece of evidence may make a
                          read `latest_unknown` or refuse it, but never makes it provably current,
                          never turns into `not_found` / a short list, and never lets a write or a
                          cleanup move bytes.
  * JournalProofEioTest - a hot journal left by a SIGKILLed `put` (real kill points from
                          journal_recovery_test) combined with EIO: on the in-flight commit record
                          the recovered catalog's proof must not claim currency; on the journal or
                          DB during SQLite's rollback the command fails without `candidate_invalid`,
                          the journal is kept, and recovery converges once the fault clears.

Every injected fault is checked to have fired (the shim's log), so no case passes vacuously.
Strict: a missing okdiskctl, shim or compiler fails; running as root is refused.
"""
import os
import shutil
import subprocess
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import durability_fault_test as dft  # noqa: E402  (fault shim builder)
import journal_recovery_test as jrt  # noqa: E402  (Lab, crash shim, calibrated kill points)

CLI = jrt.CLI


def setUpModule():
    if os.geteuid() == 0:
        raise RuntimeError("must not run as root (permission checks are part of the tests)")
    if not os.access(CLI, os.X_OK):
        raise RuntimeError("okdiskctl not built at %s" % CLI)
    if not dft.shim_path():
        raise RuntimeError("fault shim did not build: %s" % dft._SHIM.get("error", "no C compiler"))
    jrt.setUpModule()


def tearDownModule():
    jrt.tearDownModule()
    if dft._SHIM.get("dir"):
        shutil.rmtree(dft._SHIM["dir"], ignore_errors=True)


def commit_name(gen):
    return "%020d.json" % gen


def tree(paths):
    return {p: dft.tree(p) for p in paths}


class FaultMixin:
    def fault_env(self, lab, prefix, op, match=None, errno="EIO", **extra):
        log = os.path.join(lab.root, "fault-%d.log" % lab.n)
        lab.n += 1
        e = lab.env(LD_PRELOAD=dft.shim_path(), DFAULT_PREFIX=os.path.realpath(prefix), DFAULT_OP=op,
                    DFAULT_ERRNO=errno, DFAULT_LOG=log)
        for k in ("ASAN_OPTIONS", "UBSAN_OPTIONS"):  # sanitizer builds: the shim preloads before ASan
            if k in os.environ:
                e[k] = os.environ[k]
        if match:
            e["DFAULT_MATCH"] = match
        for k, v in extra.items():
            e["DFAULT_" + k.upper()] = str(v)
        return e, log

    def fired(self, log):
        try:
            with open(log) as f:
                return [l for l in f if l.strip()]
        except FileNotFoundError:
            return []

    def run_fault(self, lab, args, prefix, op, match=None, must_fire=True, **kw):
        env, log = self.fault_env(lab, prefix, op, match, **kw)
        r = lab.run(*args, env=env)
        if must_fire:
            self.assertTrue(self.fired(log), "fault did not fire: %s %s %s %r" % (op, match, kw, r))
        return r

    def get(self, lab, path, env=None):
        out = lab.outfile()
        r = lab.run("get", lab.dir, path, out, env=env)
        data = None
        if r.rc == 0:
            with open(out, "rb") as f:
                data = f.read()
            os.unlink(out)
        return r, data

    def assert_proven_current(self, lab):
        lst = lab.ok("list", lab.dir).doc
        self.assertEqual((lst["latest_unknown"], lst["index_verified"], lst["head_proven"]), (False, True, True), lst)
        want = {p for p, v in lab.files.items() if v is not None}
        self.assertEqual({f["path"] for f in lst["files"]}, want, lst)
        for p, v in lab.files.items():
            r, data = self.get(lab, p)
            if v is None:
                self.assertEqual(r.error, "not_found", r)
            else:
                self.assertEqual((r.rc, data, r.doc["latest_unknown"]), (0, v, False), r)


class ProofEioTest(FaultMixin, unittest.TestCase):
    def lab(self):
        lab = jrt.Lab()
        self.addCleanup(lab.cleanup)
        lab.ok("list", lab.dir)  # warm the proof cache: the index is verified, only the head is read
        return lab

    def test_head_record_eio_on_every_member_is_never_proven_current(self):
        lab = self.lab()
        head = commit_name(lab.gen)
        before = tree(lab.stores)
        for p, v in lab.files.items():
            env, log = self.fault_env(lab, lab.root, "read", head)
            r, data = self.get(lab, p, env=env)
            self.assertTrue(self.fired(log), r)
            if v is None or r.rc != 0:
                # an unproven head can never prove absence; a refusal is allowed, never not_found
                self.assertNotEqual(r.rc, 0, r)
                self.assertIn(r.error, ("replica_unavailable", "conflict", "io_error"), r)
            else:
                self.assertEqual(data, v)
                self.assertTrue(r.doc["latest_unknown"] and r.doc["degraded"], r)
                self.assertFalse(r.doc["head_proven"], r)
                self.assertIn("currency_unproven", r.warnings, r)
        r = self.run_fault(lab, ["list", lab.dir], lab.root, "read", head)
        if r.rc == 0:
            self.assertTrue(r.doc["latest_unknown"], r)
            self.assertEqual({f["path"] for f in r.doc["files"]}, {"a.txt", "b.txt"}, r)
        else:
            self.assertNotEqual(r.error, "not_found", r)
        # writes are refused and change nothing
        for args in (["put", lab.dir, "new.txt", lab.infile(b"n"), "k-new"], ["delete", lab.dir, "a.txt"],
                     ["preflight", lab.dir]):
            r = self.run_fault(lab, args, lab.root, "read", head)
            self.assertNotEqual(r.rc, 0, r)
            self.assertNotIn(r.error, ("not_found",), r)
        self.assertEqual(tree(lab.stores), before, "a refused command changed store bytes")
        self.assert_proven_current(lab)

    def test_head_record_eio_on_one_member_is_still_proven(self):
        """Control: the other member proves the head, so the read is current (no false alarm)."""
        lab = self.lab()
        r = self.run_fault(lab, ["get", lab.dir, "b.txt", lab.outfile()], lab.stores[0], "read",
                           commit_name(lab.gen))
        self.assertEqual(r.rc, 0, r)
        self.assertFalse(r.doc["latest_unknown"], r)
        self.assertTrue(r.doc["head_proven"], r)

    def test_proof_cache_errors_are_advisory(self):
        """EIO reading the proof cache, or ENOSPC/EIO writing it, costs a replay, never a pass or
        a failure: reads stay proven and exact, and a damaged index is still caught afterwards."""
        lab = self.lab()
        cache_dir = os.path.join(lab.state, "proof")
        self.assertTrue(os.listdir(cache_dir), "no proof cache was written")
        # (the cache is advisory and deliberately not fsynced, so there is no fsync case)
        cases = [("read", "EIO"), ("fstat", "EIO"), ("write", "ENOSPC"), ("write", "EIO"), ("create", "ENOSPC")]
        for op, err in cases:
            with self.subTest(op=op, errno=err):
                if op in ("write", "fsync", "create"):
                    shutil.rmtree(cache_dir)  # force a replay that wants to write a fresh cache
                    os.mkdir(cache_dir, 0o700)
                r = self.run_fault(lab, ["get", lab.dir, "b.txt", lab.outfile()], cache_dir if op != "create"
                                   else lab.state, op, "proof", errno=err)
                self.assertEqual(r.rc, 0, r)
                self.assertEqual((r.doc["latest_unknown"], r.doc["index_verified"]), (False, True), r)
                r = self.run_fault(lab, ["list", lab.dir], lab.state, op, "proof", errno=err,
                                   must_fire=op in ("read", "fstat"))
                self.assertEqual((r.rc, r.doc["latest_unknown"]), (0, False), r)
        self.assert_proven_current(lab)

    def test_db_read_eio_sweep_never_short_list_or_false_absence(self):
        """EIO at every read of the STATE DB in turn: the command either fails, or answers the
        full, exact truth. A failed index read is never an empty/short list or `not_found`."""
        lab = self.lab()
        want_list = {"a.txt", "b.txt"}
        for cmd in ("list", "get", "get_gone"):
            args = {"list": ["list", lab.dir], "get": ["get", lab.dir, "b.txt", None],
                    "get_gone": ["get", lab.dir, "gone.txt", None]}[cmd]
            env, log = self.fault_env(lab, lab.state, "read", "okdisk.db", dryrun=1)
            a = [x if x is not None else lab.outfile() for x in args]
            dry = lab.run(*a, env=env)  # calibration: no fault, the true answer
            self.assertEqual(dry.error, None if cmd != "get_gone" else "not_found", dry)
            n = len(self.fired(log))
            self.assertGreater(n, 0)
            outcomes = {}
            for k, mode in [(k, m) for m in ({"count": 1}, {}) for k in range(n)]:
                a = [x if x is not None else lab.outfile() for x in args]
                env, log = self.fault_env(lab, lab.state, "read", "okdisk.db", skip=k, **mode)
                r = lab.run(*a, env=env)
                if not self.fired(log):
                    continue
                key = "ok" if r.rc == 0 else r.error
                outcomes[key] = outcomes.get(key, 0) + 1
                self.assertNotEqual(r.error, "candidate_invalid", r)
                if r.rc != 0:
                    # not_found only where it is the truth (the tombstone), never for live data
                    if cmd != "get_gone":
                        self.assertNotEqual(r.error, "not_found", (k, mode, r))
                    continue
                self.assertNotEqual(cmd, "get_gone", (k, r))
                if cmd == "list":
                    self.assertEqual({f["path"] for f in r.doc["files"]}, want_list, (k, r))
                else:
                    with open(a[3], "rb") as f:
                        self.assertEqual(f.read(), lab.files["b.txt"], (k, r))
            self.assertTrue(any(k != "ok" for k in outcomes), (cmd, outcomes))
        self.assert_proven_current(lab)

    def _db_sweep(self, lab, args, judge):
        """Run args once per STATE-DB read k, failing read k with EIO: once (a transient error;
        later reads succeed) and persistently (k and every later read); judge(k, r) each outcome."""
        env, log = self.fault_env(lab, lab.state, "read", "okdisk.db", dryrun=1)
        lab.run(*args(), env=env)
        n = len(self.fired(log))
        self.assertGreater(n, 0)
        for mode in ({"count": 1}, {}):
            failed = 0
            for k in range(n):
                env, log = self.fault_env(lab, lab.state, "read", "okdisk.db", skip=k, **mode)
                r = lab.run(*args(), env=env)
                if not self.fired(log):
                    continue
                self.assertNotEqual(r.error, "candidate_invalid", (k, mode, r))
                failed += r.rc != 0
                judge(k, r)
            self.assertGreater(failed, 0, "no injected read changed the outcome (%r)" % mode)

    def test_db_read_eio_sweep_idempotent_replay_never_reapplies(self):
        """A same-key retry whose idempotency row cannot be read must not apply the put again."""
        lab = self.lab()
        st0 = lab.ok("status").doc
        gen = {x["id"]: x for x in st0["dirs"]}[lab.dir]["generation"]
        data = lab.infile(lab.files["a.txt"])

        def judge(k, r):
            if r.rc == 0:
                self.assertTrue(r.doc["replayed"], (k, r))
                self.assertLess(r.doc["generation"], gen + 1, (k, r))
            now = {x["id"]: x for x in lab.ok("status").doc["dirs"]}[lab.dir]["generation"]
            self.assertEqual(now, gen, "an idempotent retry created a new generation at read %d: %r" % (k, r))
        self._db_sweep(lab, lambda: ["put", lab.dir, "a.txt", data, "k-a.txt"], judge)
        self.assert_proven_current(lab)

    def test_db_read_eio_sweep_status_and_check_never_hide_a_directory(self):
        lab = self.lab()

        def judge_status(k, r):
            if r.rc == 0:
                self.assertIn(lab.dir, [x["id"] for x in r.doc["dirs"]], (k, r))
                self.assertEqual(len(r.doc["stores"]), 2, (k, r))

        def judge_check(k, r):
            if r.rc == 0 and r.doc.get("healthy"):
                self.assertIn(lab.dir, [x["id"] for x in r.doc["dirs"]], (k, r))
        self._db_sweep(lab, lambda: ["status"], judge_status)
        self._db_sweep(lab, lambda: ["check"], judge_check)
        self.assertTrue(lab.ok("check").doc["healthy"])

    def test_commit_record_eio_refuses_cleanup(self):
        """Cleanup's replay with an unreadable commit record on one member is refused before
        anything moves, and works once the record reads again."""
        lab = self.lab()
        lab.ok("put", lab.dir, "b.txt", lab.infile(b"bravo v2"), "k-b2")  # superseded object = garbage
        lab.files["b.txt"] = b"bravo v2"
        lab.gen += 1
        before = tree(lab.stores)
        for g in (1, lab.gen):
            for cmd in ("cleanup-plan",):
                r = self.run_fault(lab, [cmd], lab.stores[1], "read", commit_name(g))
                self.assertNotEqual(r.rc, 0, r)
                self.assertEqual(tree(lab.stores), before)
        plan = lab.ok("cleanup-plan").doc
        self.assertTrue(plan["items"], plan)
        r = self.run_fault(lab, ["cleanup-apply", plan["plan_id"]], lab.stores[1], "read", commit_name(1))
        self.assertNotEqual(r.rc, 0, r)
        self.assertEqual(tree(lab.stores), before, "a refused apply moved bytes")
        lab.ok("cleanup-apply", plan["plan_id"])
        self.assert_proven_current(lab)
        self.assertTrue(lab.ok("check").doc["healthy"])


class JournalProofEioTest(FaultMixin, jrt.JournalBase):
    DECIDED = ("finalize_db_write", "finalize_before_unlink")
    ALL = ("decision_db_write", "decision_before_unlink", "finalize_db_write", "finalize_before_unlink")

    def test_unreadable_inflight_record_after_recovery_is_not_current(self):
        """Finalize rolled back => in_doubt at G with the decided record G+1 on the stores. If that
        record cannot be read, the recovered catalog's proof cannot match it to its pending decision
        and must not claim the head is current."""
        for point in self.DECIDED:
            with self.subTest(point=point):
                lab = self.crashed_lab(point)
                before = tree(lab.stores)
                env, log = self.fault_env(lab, lab.root, "read", commit_name(lab.gen + 1))
                r, data = self.get(lab, "b.txt", env=env)
                self.assertTrue(self.fired(log), r)
                self.assertNotEqual(r.error, "candidate_invalid", r)
                self.assertIn("catalog_recovered", r.warnings, r)
                self.assertFalse(os.path.exists(lab.journal))
                if r.rc == 0:
                    self.assertEqual(data, lab.files["b.txt"])
                    self.assertTrue(r.doc["latest_unknown"], r)
                else:
                    self.assertIn(r.error, ("conflict", "replica_unavailable", "io_error"), r)
                r = self.run_fault(lab, ["get", lab.dir, "c.txt", lab.outfile()], lab.root, "read",
                                   commit_name(lab.gen + 1))
                self.assertNotEqual(r.error, "not_found", r)  # the decided put may exist
                r = self.run_fault(lab, ["put", lab.dir, "c.txt", lab.inflight, "k-c"], lab.root, "read",
                                   commit_name(lab.gen + 1), must_fire=False)
                self.assertNotEqual(r.rc, 0, r)
                self.assertEqual(tree(lab.stores), before)
                self.assertEqual(lab.integrity(), "ok")
                self.finish_and_verify(lab)

    def _rollback_fault(self, op, match, errno="EIO"):
        for point in self.ALL:
            with self.subTest(point=point, op=op):
                lab = self.crashed_lab(point)
                j_before = jrt.file_sha(lab.journal)
                for cmd in (["status"], ["get", lab.dir, "b.txt", lab.outfile()], ["put", lab.dir, "c.txt",
                                                                                     lab.inflight, "k-c"]):
                    r = self.run_fault(lab, cmd, lab.state, op, match, errno=errno)
                    self.assertNotEqual(r.rc, 0, (cmd, r))
                    self.assertNotIn(r.error, ("candidate_invalid", "not_found"), (cmd, r))
                    self.assertNotIn("catalog_recovered", r.warnings, r)
                    self.assertTrue(os.path.exists(lab.journal), "journal lost after a failed rollback")
                    self.assertEqual(jrt.file_sha(lab.journal), j_before, "journal modified")
                # fault cleared: SQLite's own rollback completes and nothing acknowledged is lost
                r = lab.run("status")
                self.assertEqual(r.rc, 0, r)
                self.assertIn("catalog_recovered", r.warnings, r)
                self.assertFalse(os.path.exists(lab.journal))
                self.assertEqual(lab.integrity(), "ok")
                self.assert_acknowledged(lab)
                self.finish_and_verify(lab)

    def test_journal_read_eio_during_rollback(self):
        self._rollback_fault("read", "okdisk.db-journal")

    def test_db_write_eio_during_rollback(self):
        self._rollback_fault("write", "/okdisk.db")

    def test_db_write_enospc_during_rollback(self):
        self._rollback_fault("write", "/okdisk.db", errno="ENOSPC")


if __name__ == "__main__":
    unittest.main(verbosity=1)
