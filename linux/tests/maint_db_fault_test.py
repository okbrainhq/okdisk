#!/usr/bin/env python3
"""STATE DB faults in the maintenance commands: mkdir, repair, rebalance, cleanup, rebuild, promote.

    make -f linux/core.mk core BUILD=build/fault
    OKDISK_CLI=build/fault/okdiskctl python3 -I linux/tests/maint_db_fault_test.py -v
    (or: make maint-db-fault; it is part of make durability-fault and make durability-gate)

INTEGRATION.md §7 listed SQLite scans in these commands that stopped on `sqlite3_step() != ROW`
without telling an error from the end of the rows. Each test here first runs the command once
under the fault shim in calibration mode (DFAULT_DRYRUN) to count every eligible call on the
catalog database, then fails call k with EIO (reads; writes also ENOSPC), for every k, both once
(a transient error) and from k on (persistent), each time on a fresh lab. Every run whose fault
fired is judged:

  * a failure carries the actual error class (io_error / no_space / locked, or in_doubt where a
    decision is already durable), never a false verdict: no `exists`, `not_found`, `plan_invalid`,
    `frozen`, `conflict`, `corrupt`, `candidate_invalid`, `regression_refused`, `refused`;
  * a failure moves nothing it must not (stores, the live database), and a clean rerun converges;
  * a success is the full truth: the same placement, every object actually repaired / staged,
    the same candidate rows, the live database replaced only by a valid, current candidate.

Genuine "no row" answers are kept (controls): a duplicate name is `exists`, an unknown plan
`plan_invalid`, an active rebalance blocks repair with `frozen`, a stale candidate is
`regression_refused`, a live in-doubt decision blocks promote with `refused`.

SQLite reports an EIO on a page read as SQLITE_CORRUPT ("database disk image is malformed"); the
core reports it as io_error when the database file saw an OS error (SQLITE_FCNTL_LAST_ERRNO), so
`corrupt` is a false verdict here too.

Every injected fault is checked to have fired (the shim's log). Strict: a missing okdiskctl, shim
or compiler fails; running as root is refused. Synthetic data in private mkdtemp roots only.
MAINT_STRIDE=N (default 1: every call) samples every Nth fault point for quick local runs.
"""
import hashlib
import os
import shutil
import sqlite3
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

import durability_fault_test as dft  # noqa: E402  (fault shim builder, tree())
import journal_recovery_test as jrt  # noqa: E402  (Lab: 2 stores, R=2 "docs", a/b live, gone tombstoned)

CLI = jrt.CLI
STRIDE = max(1, int(os.environ.get("MAINT_STRIDE", "1")))
DB_ERRORS = ("io_error", "no_space", "locked")
FALSE_VERDICTS = ("exists", "not_found", "plan_invalid", "frozen", "conflict", "corrupt", "candidate_invalid",
                  "regression_refused", "refused", "internal", "replica_stale")
# Negative-control aid only (never in a gate): MAINT_ACCEPT_CORRUPT=1 accepts SQLite's own
# "malformed" verdict for an EIO-failed page read as a DB error, so a binary without the error
# classification fix is judged on the semantic invariants alone (false success, partial staging,
# unknown plan, replaced live catalog, published partial candidate).
if os.environ.get("MAINT_ACCEPT_CORRUPT") == "1":
    DB_ERRORS += ("corrupt",)
    FALSE_VERDICTS = tuple(v for v in FALSE_VERDICTS if v != "corrupt")


def setUpModule():
    if os.environ.get("DFAULT_STRICT") == "1" and (STRIDE != 1 or os.environ.get("MAINT_ACCEPT_CORRUPT") == "1"):
        raise RuntimeError("the gate (DFAULT_STRICT=1) refuses MAINT_STRIDE / MAINT_ACCEPT_CORRUPT")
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


def sha(b):
    return hashlib.sha256(b).hexdigest()


def objects(store):
    """sha -> path of every object file of a store (objects/xx/<sha>)."""
    out = {}
    base = os.path.join(store, "objects")
    for dp, _, fns in os.walk(base):
        for n in fns:
            if len(n) == 64:
                out[n] = os.path.join(dp, n)
    return out


def rows(db, sql):
    con = sqlite3.connect("file:%s?mode=ro" % db, uri=True)
    try:
        return sorted(tuple(r) for r in con.execute(sql))
    finally:
        con.close()


def file_sha(p):
    return jrt.file_sha(p) if os.path.exists(p) else None


class Lab(jrt.Lab):
    def __init__(self, third_store=False):
        super().__init__()
        self.ids = [d["id"] for d in self.ok("status").doc["stores"]]
        if third_store:
            s2 = os.path.join(self.root, "s2")
            os.mkdir(s2)
            self.ids.append(self.ok("register", s2).doc["id"])
            self.stores.append(s2)

    def rows(self, sql):
        """Read the live catalog directly, after a CLI open: a command whose write failed may have
        left a hot journal, which only the core recovers (JOURNAL-FIX.md)."""
        self.ok("status")
        return rows(self.db, sql)

    def members(self, name="docs"):
        for d in self.ok("status").doc["dirs"]:
            if d["name"] == name:
                return d
        return None


class Sweep(unittest.TestCase):
    """Run a command once per eligible catalog-database call, failing that call (and, in the
    persistent mode, every later one). make() builds a fresh lab and returns (lab, args, ctx)."""

    def fault_env(self, lab, prefix, op, match, errno="EIO", **extra):
        log = os.path.join(lab.root, "fault-%d.log" % lab.n)
        lab.n += 1
        e = lab.env(LD_PRELOAD=dft.shim_path(), DFAULT_PREFIX=os.path.realpath(prefix), DFAULT_OP=op,
                    DFAULT_ERRNO=errno, DFAULT_LOG=log, DFAULT_MATCH=match)
        for k, v in extra.items():
            e["DFAULT_" + k.upper()] = str(v)
        return e, log

    @staticmethod
    def fired(log):
        try:
            with open(log) as f:
                return [l for l in f if l.strip()]
        except FileNotFoundError:
            return []

    def sweep(self, make, judge, faults=(("read", "EIO"),), where=lambda lab: (lab.state, "okdisk.db"),
              min_points=1, true_verdicts=(), may_succeed=()):
        """true_verdicts: error codes that are the truth for this fixture (e.g. a duplicate name
        is `exists`); every other code in FALSE_VERDICTS fails the run. may_succeed: fault ops
        that only hit bookkeeping after the outcome is durable (the judge checks the warning);
        for every other op some injected fault must change the outcome."""
        forbidden = tuple(v for v in FALSE_VERDICTS if v not in true_verdicts)
        stats = {}
        for op, err in faults:
            lab, args, ctx = make()
            prefix, match = where(lab)
            env, log = self.fault_env(lab, prefix, op, match, err, dryrun=1)
            dry = lab.run(*args, env=env)
            n = len(self.fired(log))
            lab.cleanup()
            self.assertGreaterEqual(n, min_points, "calibration found no %s calls (%r)" % (op, dry))
            fired = failed = 0
            outcomes = {}
            for mode in ({"count": 1}, {}):
                for k in range(0, n, STRIDE):
                    lab, args, ctx = make()
                    try:
                        prefix, match = where(lab)
                        env, log = self.fault_env(lab, prefix, op, match, err, skip=k, **mode)
                        r = lab.run(*args, env=env)
                        if not self.fired(log):
                            continue
                        fired += 1
                        failed += r.rc != 0
                        key = ("ok" + "".join("+" + w for w in sorted(r.warnings))) if r.rc == 0 else r.error
                        outcomes[key] = outcomes.get(key, 0) + 1
                        why = (op, err, k, "once" if mode else "persistent", r)
                        self.assertIsNotNone(r.doc, why)
                        if r.rc != 0:
                            self.assertNotIn(r.error, forbidden, why)
                        judge(lab, ctx, r, why)
                    finally:
                        lab.cleanup()
            self.assertGreater(fired, 0, "no %s fault fired" % op)
            if op not in may_succeed:
                self.assertGreater(failed, 0, "no injected %s %s changed the outcome: %r" % (op, err, outcomes))
            stats["%s/%s" % (op, err)] = (n, fired, outcomes)
        print("\n  %s: %s" % (self.id().rsplit(".", 1)[-1], stats), file=sys.stderr)
        return stats

    def assert_files_exact(self, lab):
        lst = lab.ok("list", lab.dir).doc
        self.assertEqual({f["path"] for f in lst["files"]}, {p for p, v in lab.files.items() if v is not None}, lst)
        for p, v in lab.files.items():
            out = lab.outfile()
            r = lab.run("get", lab.dir, p, out)
            if v is None:
                self.assertEqual(r.error, "not_found", r)
            else:
                self.assertEqual(r.rc, 0, r)
                with open(out, "rb") as f:
                    self.assertEqual(f.read(), v)


ALL_FAULTS = (("read", "EIO"), ("write", "EIO"), ("write", "ENOSPC"), ("fsync", "EIO"))


class MkdirTest(Sweep):
    def test_placement_and_duplicate_check_never_guess(self):
        """mkdir with 3 stores, s0/s1 already holding "docs": the deterministic placement is
        [s2, s0]. An unreadable load count must not become 0 (another placement), an unreadable
        name check must not create a second directory, and a failure leaves no directory behind
        unless its creation is durably decided (in_doubt, then repair completes it)."""
        def make():
            lab = Lab(third_store=True)
            return lab, ["mkdir", "new", "2"], None

        lab, args, _ = make()
        r = lab.ok(*args)
        self.assertEqual(r.doc["stores"], [lab.ids[2], lab.ids[0]], r)  # least loaded first (store ids are per lab)
        self.assertEqual(lab.run("mkdir", "docs", "2").error, "exists")  # control: a genuine duplicate
        lab.cleanup()

        def judge(lab, ctx, r, why):
            new = lab.members("new")
            expect = [lab.ids[2], lab.ids[0]]
            if r.rc == 0:
                self.assertEqual(r.doc["stores"], expect, why)
                self.assertEqual(new["state"], "ok", why)
            elif r.error == "in_doubt":
                self.assertIsNotNone(new, why)
                rr = lab.run("repair", new["id"])
                self.assertEqual(rr.rc, 0, (why, rr))
                self.assertEqual(lab.members("new")["state"], "ok", why)
            else:
                self.assertIn(r.error, DB_ERRORS, why)
                self.assertIsNone(new, "a failed mkdir left a directory: %r" % (why,))
                self.assertEqual(lab.ok("mkdir", "new", "2").doc["stores"], expect, why)
            self.assertEqual(len([d for d in lab.ok("status").doc["dirs"] if d["name"] == "new"]), 1, why)
            self.assertTrue(lab.ok("check").doc["healthy"], why)

        self.sweep(make, judge, faults=ALL_FAULTS)

    def test_duplicate_name_is_never_created(self):
        def make():
            lab = Lab()
            return lab, ["mkdir", "docs", "2"], None

        def judge(lab, ctx, r, why):
            self.assertNotEqual(r.rc, 0, why)
            self.assertEqual([d["name"] for d in lab.ok("status").doc["dirs"]], ["docs"], why)
            self.assertEqual(lab.run("mkdir", "docs", "2").error, "exists", why)

        self.sweep(make, judge, true_verdicts=("exists",))


class RepairTest(Sweep):
    def damaged_lab(self):
        lab = Lab()
        obj = objects(lab.stores[1])[sha(lab.files["b.txt"])]
        os.unlink(obj)
        return lab

    def test_repair_never_reports_an_unrepaired_member_complete(self):
        """s1 lost b.txt's object. An unreadable live-object list must not let repair answer
        complete (or mark the directory ok) without restoring it."""
        want = sha(b"bravo" * 999)

        def make():
            lab = self.damaged_lab()
            return lab, ["repair", lab.dir], None

        def judge(lab, ctx, r, why):
            if r.rc == 0 and r.doc.get("complete"):
                self.assertIn(want, objects(lab.stores[1]), "repair answered complete, object not restored: %r" % (why,))
                self.assertTrue(lab.ok("check").doc["healthy"], why)
            elif r.rc != 0:
                self.assertIn(r.error, DB_ERRORS, why)
            rr = lab.run("repair", lab.dir)  # converges once the fault is gone
            self.assertTrue(rr.rc == 0 and rr.doc["complete"], (why, rr))
            self.assertIn(want, objects(lab.stores[1]), why)
            self.assertTrue(lab.ok("check").doc["healthy"], why)
            self.assert_files_exact(lab)

        # repair of a lost object writes nothing to the catalog (the state is already ok): reads only
        self.sweep(make, judge)

    def test_repair_never_runs_during_a_rebalance(self):
        """A rebalance interrupted after its freeze: repair must refuse (`frozen`), whatever read
        of the catalog fails; an unreadable transition list is not "no rebalance"."""

        def make():
            lab = Lab(third_store=True)
            r = lab.run("rebalance", lab.dir, lab.ids[1], lab.ids[2], env=lab.env(OKDISK_CRASH="rebalance_after_freeze"))
            assert r.rc == 86, r
            before = dft.tree(lab.root)
            return lab, ["repair", lab.dir], before

        lab, args, _ = make()
        self.assertEqual(lab.run(*args).error, "frozen")  # control
        lab.cleanup()

        def judge(lab, ctx, r, why):
            self.assertNotEqual(r.rc, 0, "repair ran during a rebalance: %r" % (why,))
            self.assertIn(r.error, DB_ERRORS + ("frozen",), why)
            self.assertEqual(lab.run("repair", lab.dir).error, "frozen", why)
            self.assertEqual(lab.run("rebalance", lab.dir, lab.ids[1], lab.ids[2]).rc, 0, why)
            self.assertTrue(lab.ok("check").doc["healthy"], why)

        self.sweep(make, judge, true_verdicts=("frozen",))

    def test_retired_fence_is_recorded_only_when_written(self):
        """Rebalance s1 -> s2 while s1 is unplugged, then plug it back: repair must fence the
        retired store and record it. A failed update is reported (never counted as fenced), and an
        unreadable retired list is not "nothing to fence"."""

        def make():
            lab = Lab(third_store=True)
            away = lab.stores[1] + ".away"
            os.rename(lab.stores[1], away)
            r = lab.run("rebalance", lab.dir, lab.ids[1], lab.ids[2])
            assert r.rc == 0 and "old_store_unfenced" in r.warnings, r
            os.rename(away, lab.stores[1])
            assert not lab.ok("check").doc["healthy"]
            return lab, ["repair", lab.dir], None

        def fenced_row(lab):
            return lab.rows("SELECT store_id, fenced FROM retired")

        def judge(lab, ctx, r, why):
            on_store = os.path.exists(os.path.join(lab.stores[1], "dirs", lab.dir, "retired.json"))
            if r.rc == 0:
                self.assertEqual(r.doc["retired_fenced"], 1, why)
                self.assertEqual(fenced_row(lab), [(lab.ids[1], 1)], why)
                self.assertTrue(on_store, why)
                self.assertTrue(lab.ok("check").doc["healthy"], why)
            else:
                self.assertIn(r.error, DB_ERRORS, why)
            rr = lab.run("repair", lab.dir)
            self.assertEqual(rr.rc, 0, (why, rr))
            self.assertEqual(fenced_row(lab), [(lab.ids[1], 1)], why)
            self.assertTrue(lab.ok("check").doc["healthy"], why)
            self.assert_files_exact(lab)

        self.sweep(make, judge, faults=ALL_FAULTS)


class RebalanceTest(Sweep):
    def test_rebalance_never_cuts_over_to_an_incomplete_copy(self):
        """Rebalance s1 -> s2. An unreadable live-object list must not be staged as complete:
        success means s2 holds every live object; a failure is resumable to the same result."""
        live = {sha(b"alpha\n"), sha(b"bravo" * 999)}

        def make():
            lab = Lab(third_store=True)
            return lab, ["rebalance", lab.dir, lab.ids[1], lab.ids[2]], None

        def judge(lab, ctx, r, why):
            if r.rc == 0:
                self.assertTrue(live <= set(objects(lab.stores[2])), "cut over to an incomplete copy: %r" % (why,))
            else:
                self.assertIn(r.error, DB_ERRORS + ("in_doubt",), why)
                rr = lab.run("rebalance", lab.dir, lab.ids[1], lab.ids[2])
                self.assertEqual(rr.rc, 0, (why, rr))
            self.assertTrue(live <= set(objects(lab.stores[2])), why)
            ck = lab.ok("check").doc
            if not ck["healthy"]:
                # only an unrecorded retirement fence may remain (reported by a warning); repair records it
                self.assertTrue(r.rc != 0 or "retired_fence_not_recorded" in r.warnings, (why, ck))
                lab.ok("repair", lab.dir)
                ck = lab.ok("check").doc
            self.assertTrue(ck["healthy"], (why, ck))
            self.assert_files_exact(lab)

        self.sweep(make, judge, faults=ALL_FAULTS)


class CleanupTest(Sweep):
    def garbage_lab(self):
        lab = Lab()
        lab.ok("put", lab.dir, "b.txt", lab.infile(b"bravo v2"), "k-b2")  # the old object is garbage
        lab.files["b.txt"] = b"bravo v2"
        return lab

    def stores_tree(self, lab):
        return {s: dft.tree(s) for s in lab.stores}

    @staticmethod
    def items(doc):
        return sorted((i["store"], i["kind"], i["path"]) for i in doc["items"])

    def test_cleanup_plan(self):
        def make():
            lab = self.garbage_lab()
            return lab, ["cleanup-plan"], self.stores_tree(lab)

        def judge(lab, ctx, r, why):
            self.assertEqual(self.stores_tree(lab), ctx, "a cleanup plan changed store bytes: %r" % (why,))
            if r.rc == 0:  # the full plan: the same items as a fault-free plan of the same lab
                self.assertEqual(self.items(r.doc), self.items(lab.ok("cleanup-plan").doc), why)
            else:
                self.assertIn(r.error, DB_ERRORS, why)

        self.sweep(make, judge, faults=ALL_FAULTS)

    def test_cleanup_apply(self):
        """Apply a fresh plan under faults: a failure moves nothing; the plan is never reported
        unknown because its row could not be read; a success moved exactly the plan."""

        def make():
            lab = self.garbage_lab()
            plan = lab.ok("cleanup-plan").doc
            return lab, ["cleanup-apply", plan["plan_id"]], (self.stores_tree(lab), len(plan["items"]), plan["plan_id"])

        lab, args, ctx = make()
        self.assertEqual(lab.run("cleanup-apply", "0" * 32).error, "plan_invalid")  # control: genuinely unknown
        lab.cleanup()

        def judge(lab, ctx, r, why):
            before, nitems, plan_id = ctx
            if r.rc != 0:
                self.assertIn(r.error, DB_ERRORS, why)
                self.assertEqual(self.stores_tree(lab), before, "a failed apply moved bytes: %r" % (why,))
                rr = lab.run("cleanup-apply", plan_id)
                self.assertEqual((rr.rc, rr.doc.get("moved_to_trash", 0) + rr.doc.get("purged", 0)), (0, nitems),
                                 (why, rr))
            else:
                self.assertEqual(r.doc["moved_to_trash"] + r.doc["purged"], nitems, why)
                state = lab.rows("SELECT state FROM cleanup_plans WHERE id='%s'" % plan_id)
                if r.doc.get("plan_recorded", True):
                    self.assertEqual(state, [("applied",)], why)
                else:
                    self.assertIn("plan_state_not_recorded", r.warnings, why)
                    self.assertEqual(state, [("planned",)], why)
                    rr = lab.run("cleanup-apply", plan_id)  # revalidated: nothing more to move
                    self.assertEqual((rr.rc, rr.doc["moved_to_trash"], rr.doc["purged"]), (0, 0, 0), (why, rr))
            self.assert_files_exact(lab)
            self.assertTrue(lab.ok("check").doc["healthy"], why)

        # after the moves only the plan's own state is written: a failed write there is reported
        # (plan_recorded:false + warning), the moves stand and a re-apply moves nothing more
        self.sweep(make, judge, faults=ALL_FAULTS, may_succeed=("write", "fsync"))


CAND_TABLES = {
    "dirs": "SELECT dir_id, name, replicas, epoch, head_gen, head_hash, state, detail FROM dirs",
    "members": "SELECT dir_id, pos, store_id FROM members",
    "entries": "SELECT dir_id, path, generation, object, size, deleted FROM entries",
    "idem": "SELECT dir_id, key, generation, txid, op, path, object, size FROM idem",
    "retired": "SELECT dir_id, store_id, epoch, generation, fenced FROM retired",
    "stores": "SELECT store_id, path, root_ino, root_dev FROM stores",
    "report": "SELECT dir_id, report FROM rebuild_report",
    "meta": "SELECT key, value FROM meta WHERE key IN ('catalog_id','kind','schema_version','rebuild_complete')",
}


def cand_dump(db):
    return {k: rows(db, q) for k, q in CAND_TABLES.items()}


class RebuildTest(Sweep):
    def _rebuild(self, partial):
        """A failed candidate build is never published; a published candidate is exactly the
        candidate of a clean run (including the `partial` state when a member is not supplied)."""
        want = {}

        def make():
            lab = Lab()
            cand = os.path.join(lab.root, "cand.db")
            return lab, ["rebuild", cand] + (lab.stores[:1] if partial else lab.stores), cand

        lab, args, cand = make()
        r = lab.ok(*args)
        want["dump"] = cand_dump(cand)
        self.assertEqual({d[6] for d in want["dump"]["dirs"]}, {"partial" if partial else "ok"})
        lab.cleanup()

        def judge(lab, cand, r, why):
            if r.rc != 0:
                self.assertIn(r.error, DB_ERRORS, why)
                self.assertFalse(os.path.exists(cand), "a failed rebuild published a candidate: %r" % (why,))
                self.assertFalse(os.path.exists(cand + ".building"), why)
                self.assertFalse(os.path.exists(cand + ".building-journal"), why)
            else:
                self.assertEqual(cand_dump(cand), want["dump"], "published candidate differs: %r" % (why,))

        # the candidate is built under lab.root (outside STATE): fault its files only
        self.sweep(make, judge, faults=ALL_FAULTS, where=lambda lab: (lab.root, "cand.db"))

    def test_rebuild_complete(self):
        self._rebuild(partial=False)

    def test_rebuild_partial(self):
        self._rebuild(partial=True)


class PromoteTest(Sweep):
    def candidate_lab(self):
        lab = Lab()
        cand = os.path.join(lab.root, "cand.db")
        assert lab.ok("rebuild", cand, *lab.stores).doc["complete"]
        return lab, cand

    def test_promote_valid_candidate(self):
        """A valid, current candidate: a read/write failure on the live database or the staged
        copy is reported as itself (never candidate_invalid / regression_refused) and leaves the
        live database untouched; a success installs exactly the candidate."""

        def make():
            lab, cand = self.candidate_lab()
            return lab, ["promote", cand], (cand, file_sha(lab.db), cand_dump(cand))

        def judge(lab, ctx, r, why):
            cand, live_sha, dump = ctx
            self.assertFalse(os.path.exists(os.path.join(lab.state, "okdisk.db.promote")), why)
            if r.rc != 0:
                self.assertIn(r.error, DB_ERRORS, why)
                self.assertEqual(file_sha(lab.db), live_sha, "a failed promote changed the live database: %r" % (why,))
                self.assertEqual(lab.run("promote", cand).rc, 0, why)
            lab.ok("status")
            got = cand_dump(lab.db)
            self.assertEqual({k: v for k, v in got.items() if k != "meta"},
                             {k: v for k, v in dump.items() if k != "meta"}, why)
            self.assertIn(("kind", "authoritative"), got["meta"], why)
            self.assert_files_exact(lab)
            self.assertTrue(lab.ok("check").doc["healthy"], why)

        self.sweep(make, judge, faults=ALL_FAULTS)

    def test_promote_stale_candidate_never_installs(self):
        """The live catalog moved past the candidate: whatever read fails, promote never installs
        it (regression_refused / candidate_invalid are true verdicts here)."""

        def make():
            lab, cand = self.candidate_lab()
            lab.ok("put", lab.dir, "c.txt", lab.infile(b"charlie"), "k-c")
            lab.files["c.txt"] = b"charlie"
            return lab, ["promote", cand], file_sha(lab.db)

        lab, args, _ = make()
        self.assertEqual(lab.run(*args).error, "regression_refused")  # control
        lab.cleanup()

        def judge(lab, live_sha, r, why):
            self.assertNotEqual(r.rc, 0, "a stale candidate was installed: %r" % (why,))
            self.assertIn(r.error, DB_ERRORS + ("regression_refused", "candidate_invalid"), why)
            self.assertEqual(file_sha(lab.db), live_sha, why)
            self.assert_files_exact(lab)

        self.sweep(make, judge, faults=ALL_FAULTS, true_verdicts=("regression_refused", "candidate_invalid"))

    def test_promote_never_discards_a_live_in_doubt_decision(self):
        """A put killed right after its decision committed (pending row, nothing published):
        promote must refuse whatever read fails; an unreadable count is not "nothing in doubt"."""

        def make():
            lab, cand = self.candidate_lab()
            r = lab.run("put", lab.dir, "c.txt", lab.infile(b"charlie"), "k-c", env=lab.env(OKDISK_CRASH="after_pending"))
            assert r.rc == 86, r
            assert rows(lab.db, "SELECT COUNT(*) FROM pending") == [(1,)]
            return lab, ["promote", cand], file_sha(lab.db)

        lab, args, _ = make()
        self.assertEqual(lab.run(*args).error, "refused")  # control
        lab.cleanup()

        def judge(lab, live_sha, r, why):
            self.assertNotEqual(r.rc, 0, "promote replaced a catalog holding an in-doubt decision: %r" % (why,))
            self.assertIn(r.error, DB_ERRORS + ("refused",), why)
            self.assertEqual(file_sha(lab.db), live_sha, why)
            self.assertEqual(lab.rows("SELECT COUNT(*) FROM pending"), [(1,)], why)

        self.sweep(make, judge, faults=ALL_FAULTS, true_verdicts=("refused",))


if __name__ == "__main__":
    unittest.main(verbosity=1)
