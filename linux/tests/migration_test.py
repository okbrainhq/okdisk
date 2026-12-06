#!/usr/bin/env python3
"""Tests for linux/migration (okdisk-migrate) against Swift-format legacy fixtures and a fake v2 CLI.

Run:  python3 -B -m unittest discover -s linux/tests -p 'migration_test*.py' -v
"""

from __future__ import annotations

import hashlib
import importlib.util
import json
import os
import shutil
import stat
import subprocess
import sys
import tempfile
import unittest

sys.dont_write_bytecode = True  # keep linux/migration free of __pycache__ when loading the tool

HERE = os.path.dirname(os.path.abspath(__file__))
LINUX = os.path.dirname(HERE)
TOOL = os.path.join(LINUX, "migration", "okdisk_migrate.py")
WRAPPER = os.path.join(LINUX, "migration", "okdisk-migrate")
FAKE = os.path.join(HERE, "migration_fake_okdiskctl.py")
FIXTURES = os.path.join(HERE, "migration_fixtures", "legacy_swift")

HOST = "studio-mac.local"
DOCS = f"{HOST}/ed0bcf7529a4ae454065dce2e95b20cccd5a8f1585b69bfa2c7802d4a116b6be"
PHOTOS = f"{HOST}/eec8ec7f7bd63a71058c0ce40ca37c62e50cb461a42412909185d6a5cfb25fd9"
LEGACY = f"{HOST}/5f4aac482530279cc6c0d620ece78ecf9688a59b2b1efce38403780163a5c1fa"
OTHER = "old-laptop/c878fe0fb36b512e32e3d59c62005579f56818e79a7208938f161428790c6bde"
STORE_A = "6F1C2C1E-3B0A-4D7E-9C51-2A9E2B7F0A11"
STORE_B = "B3D5E8A2-91C4-4F20-8E6B-5C7A9D1E3F22"

DOCS_FILES = {
    "readme.txt": b"OKDisk legacy fixture\n",
    "notes/2026/plan.md": b"# Plan\n\n- migrate to v2\n",
    "empty.bin": b"",
    "Café ünïcode.txt": b"unicode name\n",
    "data/tmp/user-data.txt": b"user top-level data/ and tmp/ are real data\n",
}


def sha(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def load_module():
    spec = importlib.util.spec_from_file_location("okdisk_migrate", TOOL)
    mod = importlib.util.module_from_spec(spec)
    spec.loader.exec_module(mod)
    return mod


def snapshot(root: str) -> dict:
    """Everything observable about a legacy tree, including ctime (proves no metadata writes)."""
    out = {}
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        for name in dirnames + filenames + [""]:
            p = os.path.join(dirpath, name) if name else dirpath
            st = os.lstat(p)
            entry = (stat.S_IFMT(st.st_mode), stat.S_IMODE(st.st_mode), st.st_size, st.st_mtime_ns, st.st_ctime_ns, st.st_ino)
            if stat.S_ISREG(st.st_mode):
                with open(p, "rb") as fh:
                    entry += (sha(fh.read()),)
            elif stat.S_ISLNK(st.st_mode):
                entry += (os.readlink(p),)
            out[os.path.relpath(p, root)] = entry
    return out


def set_tree_writable(root: str, writable: bool) -> None:
    for dirpath, dirnames, filenames in os.walk(root, followlinks=False):
        for name in filenames:
            p = os.path.join(dirpath, name)
            if not os.path.islink(p) and os.path.isfile(p):
                os.chmod(p, 0o644 if writable else 0o444)
        os.chmod(dirpath, 0o755 if writable else 0o555)


class MigrationTestCase(unittest.TestCase):
    def setUp(self):
        self.tmp = tempfile.mkdtemp(prefix="okdisk-migration-test-")
        self.legacy = os.path.join(self.tmp, "legacy")
        shutil.copytree(FIXTURES, self.legacy, symlinks=True)
        self.dest_a = os.path.join(self.legacy, "destA")
        self.dest_b = os.path.join(self.legacy, "destB")
        self.v2 = os.path.join(self.tmp, "v2")
        self.state = os.path.join(self.v2, "state")
        self.journal = os.path.join(self.v2, "journal.json")
        self.work = os.path.join(self.v2, "work")
        os.makedirs(self.v2)

    def tearDown(self):
        set_tree_writable(self.legacy, True)
        shutil.rmtree(self.tmp, ignore_errors=True)

    # -- helpers ---------------------------------------------------------------------------

    def tree(self, dest: str, key: str) -> str:
        host, fid = key.split("/")
        return os.path.join(dest, "data", "hosts", host, fid, "tree")

    def run_tool(self, *args: str, env: dict | None = None, dests=None, exe=None):
        dests = [self.dest_a, self.dest_b] if dests is None else dests
        dest_args = [a for d in dests for a in ("--dest", d)]
        cmd = (exe or [sys.executable, "-I", TOOL]) + [args[0], *dest_args, *args[1:]]
        proc = subprocess.run(cmd, capture_output=True, timeout=120, env={**os.environ, **(env or {})})
        report = json.loads(proc.stdout) if proc.stdout.strip() else None
        return proc.returncode, report, proc.stderr.decode()

    def write_mapping(self, folders: dict, migration_id: str = "test-mig-1") -> str:
        path = os.path.join(self.tmp, "mapping.json")
        with open(path, "w") as fh:
            json.dump({"migration_id": migration_id, "folders": folders}, fh)
        return path

    def migrate(self, mapping: str, apply: bool = False, env=None, extra=(), dests=None):
        args = ["migrate", "--mapping", mapping, "--state", self.state, "--journal", self.journal, "--work-dir", self.work]
        if apply:
            args += ["--apply", "--okdiskctl", FAKE]
        return self.run_tool(*args, *extra, env=env, dests=dests)

    def review_and_pin(self, folders: dict) -> str:
        """Dry-run, then copy each reported plan_digest into the mapping (the operator's review)."""
        mapping = self.write_mapping(folders)
        code, report, err = self.migrate(mapping)
        self.assertEqual(code, 0, err + json.dumps(report.get("plans") if report else None, indent=1))
        for key, plan in report["plans"].items():
            folders[key]["plan_digest"] = plan["plan_digest"]
        return self.write_mapping(folders)

    def calls(self) -> list:
        path = os.path.join(self.state, "calls.jsonl")
        if not os.path.exists(path):
            return []
        with open(path) as fh:
            return [json.loads(line) for line in fh]

    def v2_dirs(self) -> dict:
        with open(os.path.join(self.state, "dirs.json")) as fh:
            return json.load(fh)

    def v2_get(self, dir_id: str, path: str) -> bytes:
        out = os.path.join(self.tmp, "got")
        subprocess.run([FAKE, "--state", self.state, "get", dir_id, path, out], check=True, capture_output=True)
        with open(out, "rb") as fh:
            return fh.read()

    def full_mapping(self) -> dict:
        return {
            DOCS: {"v2_name": "docs", "accept_skipped": True},
            PHOTOS: {"v2_name": "photos"},
            LEGACY: {"v2_name": "old-projects", "accept_no_marker": True},
            OTHER: {"v2_name": "old-laptop-desktop"},
        }


class InventoryTests(MigrationTestCase):
    def test_inventory_of_real_fixture_is_read_only_and_complete(self):
        before = snapshot(self.legacy)
        code, report, err = self.run_tool("inventory", "--list-files")
        self.assertEqual(code, 2, err)  # issues exist (symlink, marker-less legacy folder)
        self.assertEqual(report["errors"], [])
        self.assertEqual([d["store_id"] for d in report["destinations"]], [STORE_A, STORE_B])
        self.assertEqual(report["destinations"][1]["legacy_metadata_log"], {"folders": 2, "unparseable_lines": 0})
        self.assertEqual(sorted(report["folders"]), sorted([DOCS, PHOTOS, LEGACY, OTHER]))

        docs = report["folders"][DOCS]
        self.assertEqual(docs["replica_count"], 2)
        self.assertEqual(docs["source_paths"], ["/Users/alex/Documents"])
        self.assertEqual({p: f["sha256"] for p, f in docs["files"].items()}, {p: sha(c) for p, c in DOCS_FILES.items()})
        self.assertEqual([(i["code"], i["path"]) for i in docs["issues"]], [("skipped_symlink", "link-to-readme")])
        self.assertEqual(docs["replicas"][0]["replica_digest"], docs["replicas"][1]["replica_digest"])
        self.assertEqual([r["last_synced_at"] for r in docs["replicas"]], ["2026-11-30T22:00:03.118Z", "2026-11-30T22:00:04.907Z"])

        legacy = report["folders"][LEGACY]
        self.assertEqual([i["code"] for i in legacy["issues"]], ["legacy_log_only"])
        self.assertEqual(legacy["source_paths"], ["/Users/alex/OldProjects"])
        self.assertEqual(report["folders"][PHOTOS]["issues"], [])
        self.assertEqual(report["folders"][OTHER]["issues"], [])
        self.assertEqual(snapshot(self.legacy), before)

    def test_wrapper_runs_in_isolated_mode(self):
        code, report, err = self.run_tool("inventory", exe=[WRAPPER])
        self.assertEqual(code, 2, err)
        self.assertEqual(len(report["folders"]), 4)

    def test_not_an_okdisk_destination_is_an_error(self):
        bogus = os.path.join(self.tmp, "bogus")
        os.makedirs(os.path.join(bogus, "data", "hosts"))
        code, report, _ = self.run_tool("inventory", dests=[self.dest_a, bogus])
        self.assertEqual(code, 1)
        self.assertTrue(any("okdisk.store.json missing" in e for e in report["errors"]))

    def test_duplicate_store_id_blocks_apply(self):
        clone = os.path.join(self.legacy, "destC")
        shutil.copytree(self.dest_a, clone, symlinks=True)
        code, report, _ = self.run_tool("inventory", dests=[self.dest_a, clone])
        self.assertEqual(code, 1)
        self.assertTrue(any("also found" in e for e in report["errors"]))
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos", "plan_digest": "x"}})
        code, _, err = self.migrate(mapping, apply=True, dests=[self.dest_a, clone])
        self.assertEqual(code, 1)
        self.assertIn("inventory has errors", err)
        self.assertEqual(self.calls(), [])

    def test_symlinked_tree_and_marker_are_never_followed(self):
        outside = os.path.join(self.tmp, "outside")
        os.makedirs(os.path.join(outside, "secret-dir"))
        with open(os.path.join(outside, "secret.txt"), "w") as fh:
            fh.write("must never be read\n")
        photos_dir = os.path.dirname(self.tree(self.dest_a, PHOTOS))
        shutil.rmtree(os.path.join(photos_dir, "tree"))
        os.symlink(outside, os.path.join(photos_dir, "tree"))
        os.unlink(os.path.join(photos_dir, "folder.json"))
        os.symlink(os.path.join(outside, "secret.txt"), os.path.join(photos_dir, "folder.json"))
        # a symlinked directory *inside* a tree is reported, not traversed
        for d in (self.dest_a, self.dest_b):
            os.symlink(outside, os.path.join(self.tree(d, DOCS), "notes", "escape"))

        code, report, err = self.run_tool("inventory", "--list-files")
        photos = report["folders"][PHOTOS]
        self.assertEqual(photos["replicas"][0]["tree"], "not_a_plain_directory")
        codes = [i["code"] for i in photos["issues"]]
        self.assertIn("read_error", codes)
        self.assertIn("marker_problem", codes)
        docs = report["folders"][DOCS]
        self.assertIn(("skipped_symlink", "notes/escape"), [(i["code"], i.get("path")) for i in docs["issues"]])
        self.assertNotIn("secret", json.dumps(report["folders"][DOCS]["files"]))
        self.assertNotIn("notes/escape/secret.txt", json.dumps(report))

    def test_fifo_empty_dir_and_bad_names_are_reported_not_migrated(self):
        for d in (self.dest_a, self.dest_b):
            t = self.tree(d, DOCS)
            os.mkfifo(os.path.join(t, "a.fifo"))
            os.makedirs(os.path.join(t, "empty-dir"))
            with open(os.path.join(os.fsencode(t), b"bad\xffname.txt"), "wb") as fh:
                fh.write(b"x")
            with open(os.path.join(t, "line\nbreak.txt"), "wb") as fh:
                fh.write(b"y")
        code, report, err = self.run_tool("inventory")
        self.assertEqual(code, 2, err)
        issues = {(i["code"], i.get("path")) for i in report["folders"][DOCS]["issues"]}
        self.assertIn(("skipped_fifo", "a.fifo"), issues)
        self.assertIn(("skipped_empty_dir", "empty-dir"), issues)
        self.assertIn(("skipped_unsupported_name", "bad\\xffname.txt"), issues)
        self.assertIn(("skipped_unsupported_name", "line\nbreak.txt"), issues)
        self.assertEqual(report["folders"][DOCS]["agreed_files"], len(DOCS_FILES))


class ReplicaComparisonTests(MigrationTestCase):
    def diverge(self):
        b = self.tree(self.dest_b, DOCS)
        with open(os.path.join(b, "readme.txt"), "wb") as fh:
            fh.write(b"edited on B\n")
        os.unlink(os.path.join(b, "notes", "2026", "plan.md"))

    def test_missing_and_disagreeing_files_block_until_resolved(self):
        self.diverge()
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True}})
        code, report, err = self.migrate(mapping)
        self.assertEqual(code, 2, err)
        blocking = {(b["code"], b.get("path")) for b in report["plans"][DOCS]["blocking"]}
        self.assertEqual(blocking, {("disagreement", "readme.txt"), ("missing", "notes/2026/plan.md")})
        # B now has an empty notes/2026 directory: reported, but it carries no data
        issues = {(i["code"], i.get("path")) for i in report["folders"][DOCS]["issues"]}
        self.assertIn(("skipped_empty_dir", "notes/2026"), issues)
        dis = next(b for b in report["plans"][DOCS]["blocking"] if b["code"] == "disagreement")
        self.assertEqual({o["sha256"]: o["store_ids"] for o in dis["observed"]},
                         {sha(b"OKDisk legacy fixture\n"): [STORE_A], sha(b"edited on B\n"): [STORE_B]})
        self.assertEqual(self.calls(), [])

        # A hash nobody observed is refused (no guessing).
        bad = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True, "paths": {
            "readme.txt": {"sha256": "0" * 64}, "notes/2026/plan.md": {"skip": True}}}})
        code, report, _ = self.migrate(bad)
        self.assertEqual(code, 2)
        self.assertIn("resolution_hash_not_observed", [b["code"] for b in report["plans"][DOCS]["blocking"]])

        folders = {DOCS: {"v2_name": "docs", "accept_skipped": True, "paths": {
            "readme.txt": {"sha256": sha(b"edited on B\n")},
            "notes/2026/plan.md": {"sha256": sha(DOCS_FILES["notes/2026/plan.md"])}}}}
        pinned = self.review_and_pin(folders)
        before = snapshot(self.legacy)
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        dir_id = report["results"][DOCS]["dir_id"]
        self.assertEqual(self.v2_get(dir_id, "readme.txt"), b"edited on B\n")
        self.assertEqual(self.v2_get(dir_id, "notes/2026/plan.md"), DOCS_FILES["notes/2026/plan.md"])
        self.assertEqual(snapshot(self.legacy), before)

    def test_authoritative_replica_is_bound_to_its_reviewed_digest(self):
        self.diverge()
        code, inv, _ = self.run_tool("inventory")
        digest_a = next(r["replica_digest"] for r in inv["folders"][DOCS]["replicas"] if r["store_id"] == STORE_A)
        wrong = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True,
                                           "authoritative": {"store_id": STORE_A, "replica_digest": "f" * 64}}})
        code, report, _ = self.migrate(wrong)
        self.assertEqual(code, 2)
        self.assertEqual(report["plans"][DOCS]["blocking"][0]["code"], "authoritative_changed")

        folders = {DOCS: {"v2_name": "docs", "accept_skipped": True,
                          "authoritative": {"store_id": STORE_A, "replica_digest": digest_a}}}
        pinned = self.review_and_pin(folders)
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        dir_id = report["results"][DOCS]["dir_id"]
        self.assertEqual(sorted(self.v2_dirs()[dir_id]["files"]), sorted(DOCS_FILES))
        self.assertEqual(self.v2_get(dir_id, "readme.txt"), DOCS_FILES["readme.txt"])

    def test_authoritative_still_requires_symlink_acknowledgement(self):
        code, inv, _ = self.run_tool("inventory")
        digest_a = inv["folders"][DOCS]["replicas"][0]["replica_digest"]
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "authoritative": {"store_id": STORE_A, "replica_digest": digest_a}}})
        code, report, _ = self.migrate(mapping)
        self.assertEqual(code, 2)
        self.assertEqual([(b["code"], b["path"]) for b in report["plans"][DOCS]["blocking"]], [("skipped_symlink", "link-to-readme")])

    def test_missing_replica_requires_acknowledgement(self):
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True}})
        code, report, _ = self.migrate(mapping, dests=[self.dest_a])
        self.assertEqual(code, 2)
        self.assertEqual([b["code"] for b in report["plans"][DOCS]["blocking"]], ["replica_shortfall"])
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True, "accept_missing_replicas": True}})
        code, report, _ = self.migrate(mapping, dests=[self.dest_a])
        self.assertEqual(code, 0)

    def test_marker_without_tree_is_distinct_from_empty_tree(self):
        shutil.rmtree(self.tree(self.dest_b, DOCS))
        code, report, _ = self.run_tool("inventory")
        issues = report["folders"][DOCS]["issues"]
        self.assertIn(("replica_without_tree", STORE_B), [(i["code"], i.get("store_id")) for i in issues])
        self.assertIn("replica_shortfall", [i["code"] for i in issues])
        # files are only in A now but that is a missing *replica*, not per-file "missing"
        self.assertNotIn("missing", [i["code"] for i in issues])
        os.makedirs(self.tree(self.dest_b, DOCS))
        code, report, _ = self.run_tool("inventory")
        codes = [i["code"] for i in report["folders"][DOCS]["issues"]]
        self.assertNotIn("replica_without_tree", codes)
        self.assertIn("missing", codes)


class ApplyTests(MigrationTestCase):
    def test_full_apply_is_verified_idempotent_and_leaves_legacy_untouched(self):
        pinned = self.review_and_pin(self.full_mapping())
        self.assertEqual(self.calls(), [], "dry-run must not call the v2 CLI")
        before = snapshot(self.legacy)
        set_tree_writable(self.legacy, False)  # legacy is never written, so read-only must be fine
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        dirs = self.v2_dirs()
        ids = {k: r["dir_id"] for k, r in report["results"].items()}
        self.assertEqual(len(set(ids.values())), 4, "each folder gets its own fresh v2 directory")
        self.assertEqual({dirs[ids[k]]["name"] for k in ids}, {"docs", "photos", "old-projects", "old-laptop-desktop"})
        self.assertEqual(dirs[ids[DOCS]]["replicas"], 2)
        self.assertEqual(dirs[ids[DOCS]]["files"], {p: sha(c) for p, c in DOCS_FILES.items()})
        self.assertNotIn("link-to-readme", dirs[ids[DOCS]]["files"])
        self.assertEqual(self.v2_get(ids[LEGACY], "old.txt"), b"pre-redesign backup\n")
        self.assertEqual(self.v2_get(ids[PHOTOS], "img/a.jpg"), bytes(range(256)) * 64)
        mkdirs = [c for c in self.calls() if c[0] == "mkdir"]
        self.assertEqual(len(mkdirs), 4)
        self.assertTrue(all(c[0] in ("mkdir", "put", "get") for c in self.calls()))
        self.assertTrue(all(len(c) == 5 and c[4].startswith("okmig1-") for c in self.calls() if c[0] == "put"))
        set_tree_writable(self.legacy, True)
        # chmod changes ctime; compare everything else for the read-only phase, then all fields after
        strip = lambda s: {k: v[:4] + v[5:] for k, v in s.items()}
        self.assertEqual(strip(snapshot(self.legacy)), strip(before))

        n_calls = len(self.calls())
        before = snapshot(self.legacy)
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(self.calls()), n_calls, "a completed migration makes no further v2 calls")
        self.assertTrue(all(r["uploaded_this_run"] == 0 for r in report["results"].values()))
        self.assertEqual(snapshot(self.legacy), before)

        code, report, _ = self.migrate(pinned)  # dry-run shows journal progress
        self.assertEqual(report["journal"][DOCS]["status"], "complete")
        self.assertEqual(report["journal"][DOCS]["verified"], len(DOCS_FILES))

    def test_apply_requires_reviewed_plan_digest(self):
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos"}})
        code, report, _ = self.migrate(mapping, apply=True)
        self.assertEqual(code, 2)
        self.assertEqual([b["code"] for b in report["plans"][PHOTOS]["blocking"]], ["plan_digest_mismatch"])
        self.assertEqual(self.calls(), [])

    def test_content_changed_after_review_is_refused(self):
        pinned = self.review_and_pin({DOCS: {"v2_name": "docs", "accept_skipped": True}})
        for d in (self.dest_a, self.dest_b):
            with open(os.path.join(self.tree(d, DOCS), "readme.txt"), "ab") as fh:
                fh.write(b"late edit\n")
        code, report, _ = self.migrate(pinned, apply=True)
        self.assertEqual(code, 2)
        self.assertEqual([b["code"] for b in report["plans"][DOCS]["blocking"]], ["plan_digest_mismatch"])
        self.assertEqual(self.calls(), [])

    def test_staging_rejects_bytes_that_differ_from_inventory(self):
        mod = load_module()
        inv = mod.build_inventory([self.dest_a])
        mod.attach_roots(inv)
        folder = inv["folders"][PHOTOS]
        item = {"path": "img/a.jpg", "sha256": folder["_agreed"]["img/a.jpg"]["sha256"], "size": 0}
        staging = tempfile.mkdtemp(dir=self.tmp)
        staged = mod.stage_file(folder, item, None, staging)
        with open(staged, "rb") as fh:
            self.assertEqual(fh.read(), bytes(range(256)) * 64)
        with open(os.path.join(self.tree(self.dest_a, PHOTOS), "img", "a.jpg"), "ab") as fh:
            fh.write(b"!")
        with self.assertRaises(mod.MigrationError):
            mod.stage_file(folder, item, None, staging)
        # swapping the file for a symlink between inventory and staging is not followed
        p = os.path.join(self.tree(self.dest_a, PHOTOS), "img", "a.jpg")
        os.unlink(p)
        os.symlink(staged, p)
        with self.assertRaises(mod.MigrationError):
            mod.stage_file(folder, item, None, staging)

    def test_crash_after_put_resumes_with_same_idempotency_key(self):
        pinned = self.review_and_pin({DOCS: {"v2_name": "docs", "accept_skipped": True}})
        code, report, err = self.migrate(pinned, apply=True, env={"FAKE_PUT_CRASH_AT": "2"})
        self.assertEqual(code, 1, err)
        with open(self.journal) as fh:
            jf = json.load(fh)["folders"][DOCS]
        self.assertEqual(sorted(jf["files"].values()), ["putting", "verified"])
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        dir_id = report["results"][DOCS]["dir_id"]
        d = self.v2_dirs()[dir_id]
        self.assertEqual(d["files"], {p: sha(c) for p, c in DOCS_FILES.items()})
        self.assertEqual(d.get("dedup_hits"), 1, "the retried put reused the original idempotency key")
        self.assertEqual(len([c for c in self.calls() if c[0] == "mkdir"]), 1)

    def test_put_failure_then_retry(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        code, _, err = self.migrate(pinned, apply=True, env={"FAKE_PUT_FAIL_AT": "1"})
        self.assertEqual(code, 1)
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)
        self.assertEqual(len(self.v2_dirs()), 1)

    def test_readback_mismatch_stops_for_operator(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        code, report, err = self.migrate(pinned, apply=True, env={"FAKE_GET_CORRUPT": "img/a.jpg"})
        self.assertEqual(code, 2, err)
        self.assertEqual(report["results"][PHOTOS]["status"], "action_required")
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 2)
        self.assertIn("operator action", report["results"][PHOTOS]["error"])

    def test_lost_mkdir_result_needs_explicit_recovery(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        code, _, err = self.migrate(pinned, apply=True, env={"FAKE_MKDIR_CRASH": "1"})
        self.assertEqual(code, 1)
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 1)
        self.assertIn("--recover-dir", report["results"][PHOTOS]["error"])
        self.assertEqual(len([c for c in self.calls() if c[0] == "mkdir"]), 1, "never re-mkdir or adopt by name")
        (dir_id,) = self.v2_dirs()
        code, report, err = self.migrate(pinned, apply=True, extra=("--recover-dir", f"{PHOTOS}={dir_id}"))
        self.assertEqual(code, 0, err)
        self.assertEqual(report["results"][PHOTOS]["dir_id"], dir_id)

    def test_forgotten_pending_mkdir_needs_a_new_name(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        self.migrate(pinned, apply=True, env={"FAKE_MKDIR_CRASH": "1"})
        code, report, _ = self.migrate(pinned, apply=True, extra=("--forget-pending", PHOTOS))
        self.assertEqual(code, 2)
        self.assertIn("already used", report["results"][PHOTOS]["error"])
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos-2"}})
        code, report, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)

    def test_missing_cli_binary_leaves_no_pending_mkdir(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        code, _, err = self.run_tool("migrate", "--mapping", pinned, "--state", self.state, "--journal", self.journal,
                                     "--work-dir", self.work, "--apply", "--okdiskctl", os.path.join(self.tmp, "nope"))
        self.assertEqual(code, 1)
        with open(self.journal) as fh:
            self.assertEqual(json.load(fh)["folders"], {})
        code, _, err = self.migrate(pinned, apply=True)
        self.assertEqual(code, 0, err)


class SafetyTests(MigrationTestCase):
    def test_v2_paths_must_be_isolated_from_legacy_roots(self):
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos"}})
        cases = [
            ["--state", os.path.join(self.dest_a, "v2state"), "--journal", self.journal],
            ["--state", self.legacy, "--journal", self.journal],  # legacy root inside v2 state
            ["--state", self.state, "--journal", os.path.join(self.dest_b, "data", "j.json")],
            ["--state", self.state, "--journal", self.journal, "--work-dir", os.path.join(self.dest_a, "tmp")],
        ]
        before = snapshot(self.legacy)
        for extra in cases:
            code, _, err = self.run_tool("migrate", "--mapping", mapping, "--apply", "--okdiskctl", FAKE, *extra)
            self.assertEqual(code, 1, extra)
            self.assertIn("legacy", err)
        self.assertEqual(snapshot(self.legacy), before)
        self.assertFalse(os.path.exists(os.path.join(self.state, "calls.jsonl")))

    def test_report_output_never_writes_into_legacy_roots(self):
        legacy_file = os.path.join(self.tree(self.dest_a, PHOTOS), "img", "a.jpg")
        before = snapshot(self.legacy)
        link_parent = os.path.join(self.tmp, "sneaky")
        os.symlink(os.path.dirname(legacy_file), link_parent)
        for out in (legacy_file, os.path.join(self.dest_a, "report.json"), os.path.join(link_parent, "a.jpg"), os.path.join(link_parent, "new.json")):
            code, _, err = self.run_tool("inventory", "--output", out)
            self.assertEqual(code, 1, out)
            self.assertIn("inside legacy destination", err)
        self.assertEqual(snapshot(self.legacy), before)
        # An external hard link to a legacy file is refused: replacing it would still change the
        # legacy inode's link count and ctime.
        hard = os.path.join(self.tmp, "hardlinked-report.json")
        os.link(legacy_file, hard)
        before = snapshot(self.legacy)
        nlink = os.stat(legacy_file).st_nlink
        code, _, err = self.run_tool("inventory", "--output", hard)
        self.assertEqual(code, 1, err)
        self.assertIn("hard links", err)
        self.assertEqual(os.stat(legacy_file).st_nlink, nlink)
        self.assertEqual(os.stat(hard).st_ino, os.stat(legacy_file).st_ino)
        self.assertEqual(snapshot(self.legacy), before)
        # Same protection for the journal.
        hard_journal = os.path.join(self.v2, "hard-journal.json")
        os.link(legacy_file, hard_journal)
        before = snapshot(self.legacy)
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos", "plan_digest": "x"}})
        code, _, err = self.run_tool("migrate", "--mapping", mapping, "--state", self.state, "--journal", hard_journal,
                                     "--apply", "--okdiskctl", FAKE)
        self.assertEqual(code, 1, err)
        self.assertIn("hard links", err)
        self.assertEqual(snapshot(self.legacy), before)
        self.assertEqual(self.calls(), [])
        # The report may not clobber the mapping or journal either.
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos"}})
        code, _, err = self.migrate(mapping, extra=("--output", mapping))
        self.assertEqual(code, 1)
        self.assertIn("same file", err)

    def test_symlink_dotdot_paths_are_resolved_physically(self):
        # tmp/hop -> destA/data/hosts ; "tmp/hop/../j.json" is physically destA/data/j.json,
        # although a lexical normalisation would say tmp/j.json.
        hop = os.path.join(self.tmp, "hop")
        os.symlink(os.path.join(self.dest_a, "data", "hosts"), hop)
        tricky = hop + "/../j.json"
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        before = snapshot(self.legacy)
        for extra in (["--journal", tricky], ["--journal", self.journal, "--work-dir", hop + "/../stage"],
                      ["--journal", self.journal, "--output", tricky]):
            code, _, err = self.run_tool("migrate", "--mapping", pinned, "--state", self.state, "--apply", "--okdiskctl", FAKE, *extra)
            self.assertEqual(code, 1, extra)
            self.assertIn("inside legacy destination", err)
        code, _, err = self.run_tool("inventory", "--output", tricky)
        self.assertEqual(code, 1)
        self.assertEqual(snapshot(self.legacy), before)
        self.assertEqual(self.calls(), [])
        self.assertFalse(os.path.exists(os.path.join(self.dest_a, "data", "j.json")))

    def test_tmpdir_inside_legacy_root_is_never_used(self):
        pinned = self.review_and_pin({PHOTOS: {"v2_name": "photos"}})
        before = snapshot(self.legacy)
        bad_tmp = os.path.join(self.dest_a, "tmp")
        args = ["migrate", "--mapping", pinned, "--state", self.state, "--journal", self.journal, "--apply", "--okdiskctl", FAKE]
        code, report, err = self.run_tool(*args, env={"TMPDIR": bad_tmp, "TEMP": bad_tmp, "TMP": bad_tmp})
        self.assertEqual(code, 0, err)
        self.assertEqual(snapshot(self.legacy), before)

    def test_accept_flags_must_be_booleans(self):
        code, _, err = self.migrate(self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": "false"}}))
        self.assertEqual(code, 1)
        self.assertIn("JSON boolean", err)

    def test_conflicting_replica_counts_need_explicit_v2_replicas(self):
        marker = os.path.join(os.path.dirname(self.tree(self.dest_b, DOCS)), "folder.json")
        with open(marker) as fh:
            doc = json.load(fh)
        doc["replica_count"] = 3
        with open(marker, "w") as fh:
            json.dump(doc, fh)
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True, "accept_missing_replicas": True}})
        code, report, _ = self.migrate(mapping)
        self.assertEqual(code, 2)
        self.assertEqual([b["code"] for b in report["plans"][DOCS]["blocking"]], ["v2_replicas_required"])
        mapping = self.write_mapping({DOCS: {"v2_name": "docs", "accept_skipped": True, "accept_missing_replicas": True, "v2_replicas": 2}})
        code, report, _ = self.migrate(mapping)
        self.assertEqual(code, 0)
        self.assertEqual(report["plans"][DOCS]["v2_replicas"], 2)

    def test_file_directory_collision_blocks_before_mkdir(self):
        a, b = self.tree(self.dest_a, DOCS), self.tree(self.dest_b, DOCS)
        with open(os.path.join(a, "x"), "wb") as fh:
            fh.write(b"file x on A")
        os.makedirs(os.path.join(b, "x"))
        with open(os.path.join(b, "x", "y"), "wb") as fh:
            fh.write(b"file x/y on B")
        for t in (a, b):
            with open(os.path.join(t, "x.txt"), "wb") as fh:  # sorts between "x" and "x/y"
                fh.write(b"between")
        folders = {DOCS: {"v2_name": "docs", "accept_skipped": True, "paths": {
            "x": {"sha256": sha(b"file x on A")}, "x/y": {"sha256": sha(b"file x/y on B")}}}}
        code, report, _ = self.migrate(self.write_mapping(folders))
        self.assertEqual(code, 2)
        self.assertEqual([(b["code"], b["path"], b["other"]) for b in report["plans"][DOCS]["blocking"]], [("file_directory_collision", "x", "x/y")])
        folders[DOCS]["plan_digest"] = report["plans"][DOCS]["plan_digest"]
        code, report, _ = self.migrate(self.write_mapping(folders), apply=True)
        self.assertEqual(code, 2)
        self.assertEqual(self.calls(), [])

    def test_mapping_rejects_shared_v2_names_and_unknown_keys(self):
        for folders in (
            {DOCS: {"v2_name": "same"}, PHOTOS: {"v2_name": "same"}},
            {PHOTOS: {"v2_name": "photos", "dir_id": "existing"}},
            {PHOTOS: {"v2_name": "../escape"}},
        ):
            code, _, err = self.migrate(self.write_mapping(folders))
            self.assertEqual(code, 1, folders)

    def test_unmapped_and_unknown_folders(self):
        mapping = self.write_mapping({PHOTOS: {"v2_name": "photos"}, f"{HOST}/{'a' * 64}": {"v2_name": "ghost"}})
        code, report, _ = self.migrate(mapping)
        self.assertEqual(code, 2)
        self.assertEqual(report["unmapped_folders"], sorted([DOCS, LEGACY, OTHER]))
        self.assertEqual(report["plans"][f"{HOST}/{'a' * 64}"]["blocking"][0]["code"], "folder_not_found")


@unittest.skipUnless(os.environ.get("OKDISK_CLI"), "set OKDISK_CLI=build/okdiskctl for the real-core migration")
class RealCoreMigrationTest(MigrationTestCase):
    """A small legacy folder migrated through the real C core (make test-integration)."""

    def test_small_legacy_file_round_trip(self):
        cli = os.path.abspath(os.environ["OKDISK_CLI"])

        def ctl(*args):
            proc = subprocess.run([cli, "--state", self.state, *args], capture_output=True, timeout=60)
            self.assertEqual(proc.returncode, 0, proc.stdout + proc.stderr)
            return json.loads(proc.stdout)

        for name in ("s1", "s2"):
            os.makedirs(os.path.join(self.v2, name))
            ctl("register", os.path.join(self.v2, name))
        set_tree_writable(self.legacy, False)
        before = snapshot(self.dest_a)
        folders = {OTHER: {"v2_name": "old-laptop-desktop"}}
        mapping = self.write_mapping(folders)
        args = ["migrate", "--mapping", mapping, "--state", self.state, "--journal", self.journal, "--work-dir", self.work]
        code, report, err = self.run_tool(*args, dests=[self.dest_a])
        self.assertEqual(code, 0, err)
        folders[OTHER]["plan_digest"] = report["plans"][OTHER]["plan_digest"]
        mapping = self.write_mapping(folders)
        for _ in range(2):  # the rerun must make no further v2 changes
            code, report, err = self.run_tool(*args, "--apply", "--okdiskctl", cli, dests=[self.dest_a])
            self.assertEqual(code, 0, err + json.dumps(report))
        dirs = [d for d in ctl("status")["dirs"] if d["name"] == "old-laptop-desktop"]
        self.assertEqual(len(dirs), 1)
        self.assertEqual((dirs[0]["replicas"], dirs[0]["generation"], dirs[0]["state"]), (1, 2, "ok"))
        listing = ctl("list", dirs[0]["id"])["files"]
        self.assertEqual([(f["path"], f["sha256"]) for f in listing], [("x.txt", sha(b"from the old laptop\n"))])
        out = os.path.join(self.tmp, "got")
        ctl("get", dirs[0]["id"], "x.txt", out)
        with open(out, "rb") as fh:
            self.assertEqual(fh.read(), b"from the old laptop\n")
        self.assertEqual(snapshot(self.dest_a), before)


if __name__ == "__main__":
    unittest.main()
