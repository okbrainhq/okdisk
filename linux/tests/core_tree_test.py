#!/usr/bin/env python3
"""Folders, the admin bin and directory rename/trash/restore against the real okdiskctl.

Run: OKDISK_CLI=build/okdiskctl python3 -I linux/tests/core_tree_test.py [-v] [TestClass.test_name]

Covers (FORMAT.md section 4b): nested folder create/rename/delete including empty and implied
folders, browse, file/folder collision refusals, delete into the bin and conflict-safe restore
(never overwrites), top-level directory rename / trash / restore, replication fences (an offline
member refuses every tree mutation and nothing is written anywhere), atomicity under crash points
(one commit per tree mutation; in_doubt rolls forward), proof coverage of the new index rows, a
complete store-only rebuild + promote after losing okdisk.db (bin, folders, names and the trashed
directory all come back), cleanup keeping bin payloads (also after the rebuild), rebalance copying
retained bin payloads to the new store, and the one-time v1 -> v2 catalog upgrade.
"""
import os
import shutil
import sqlite3
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from core_cli_test import CLI, CRASH_EXIT, Base, sha, tree_snapshot  # noqa: E402


def names(doc):
    return [(e["name"], e["kind"]) for e in doc["entries"]]


class TreeBase(Base):
    def setup_tree(self, r=2):
        self.e.register_all()
        d = self.e.mkdir("docs", r)
        did = d["id"]
        files = {
            "a/b/c.txt": b"c data\n",
            "a/x.txt": b"x data\n",
            "a/b/deep/d.bin": bytes(range(256)) * 5,
            "top.txt": b"top\n",
        }
        for k, v in files.items():
            self.e.put(did, k, v, expect=True)
        self.e.ok("folder-create", did, "a/empty")
        self.e.ok("folder-create", did, "solo")
        return did, files

    def gen(self, did):
        return self.e.dir_status(did)["generation"]

    def get_bytes(self, did, path, **kw):
        code, doc, data = self.e.get(did, path, **kw)
        self.assertEqual(code, 0, doc)
        return data

    def bin_items(self, state=None):
        return {i["id"]: i for i in self.e.ok("trash-list", state=state)["items"]}

    def proof_cache_head(self, did, state=None):
        p = os.path.join(state or self.e.state, "proof", did)
        with open(p) as f:
            return f.read().split()[3]

    def db_head(self, did, state=None):
        con = sqlite3.connect(os.path.join(state or self.e.state, "okdisk.db"))
        try:
            return con.execute("SELECT head_hash FROM dirs WHERE dir_id=?", (did,)).fetchone()[0]
        finally:
            con.close()


class FolderTest(TreeBase):
    def test_browse_implied_and_empty_folders(self):
        did, files = self.setup_tree()
        root = self.e.ok("browse", did)
        self.assertEqual(names(root), [("a", "folder"), ("solo", "folder"), ("top.txt", "file")])
        self.assertFalse(root["latest_unknown"])
        self.assertTrue(root["index_verified"] and root["head_proven"])
        top = [e for e in root["entries"] if e["name"] == "top.txt"][0]
        self.assertEqual((top["size"], top["sha256"], top["path"]), (4, sha(b"top\n"), "top.txt"))
        a = self.e.ok("browse", did, "a")
        self.assertEqual(names(a), [("b", "folder"), ("empty", "folder"), ("x.txt", "file")])
        self.assertEqual([e["path"] for e in a["entries"]], ["a/b", "a/empty", "a/x.txt"])
        self.assertEqual(self.e.ok("browse", did, "a/empty")["entries"], [])
        self.assertEqual(self.e.ok("browse", did, "solo")["entries"], [])
        self.assertEqual(names(self.e.ok("browse", did, "a/b")), [("deep", "folder"), ("c.txt", "file")])
        self.assertEqual(self.e.ok("browse", did, "")["entries"], root["entries"])
        self.e.err("not_found", "browse", did, "nope")
        self.e.err("invalid_argument", "browse", did, "top.txt")
        self.e.err("invalid_path", "browse", did, "a/../b")
        # list still lists files only, unchanged contract
        self.assertEqual({f["path"] for f in self.e.ok("list", did)["files"]}, set(files))

    def test_collisions_are_refused(self):
        did, _ = self.setup_tree()
        g = self.gen(did)
        self.e.err("exists", "folder-create", did, "a")         # implied folder
        self.e.err("exists", "folder-create", did, "a/empty")   # explicit folder
        self.e.err("exists", "folder-create", did, "top.txt")   # a file
        self.e.err("conflict", "folder-create", did, "top.txt/sub")
        self.assertEqual(self.e.put(did, "a", b"x", expect="conflict")[1]["error"], "conflict")
        self.e.put(did, "solo", b"x", expect="conflict")
        self.e.put(did, "top.txt/inner", b"x", expect="conflict")
        self.e.err("invalid_path", "folder-create", did, "/abs")
        self.assertEqual(self.gen(did), g, "refusals record nothing")
        # an overwrite of an existing file is still a plain put
        self.e.put(did, "top.txt", b"top v2\n", expect=True)

    def test_folder_rename_moves_subtree_in_one_generation(self):
        did, files = self.setup_tree()
        g = self.gen(did)
        doc = self.e.ok("folder-rename", did, "a", "z/moved")
        self.assertEqual(doc["generation"], g + 1)
        self.assertEqual(self.gen(did), g + 1)
        listed = {f["path"]: f["sha256"] for f in self.e.ok("list", did)["files"]}
        want = {("z/moved/" + k[2:] if k.startswith("a/") else k): sha(v) for k, v in files.items()}
        self.assertEqual(listed, want)
        self.assertEqual(self.get_bytes(did, "z/moved/b/deep/d.bin"), files["a/b/deep/d.bin"])
        self.assertEqual(self.e.get(did, "a/x.txt")[1]["error"], "not_found")
        self.assertEqual(names(self.e.ok("browse", did, "z/moved")),
                         [("b", "folder"), ("empty", "folder"), ("x.txt", "file")])
        self.assertEqual(self.e.ok("browse", did, "z/moved/empty")["entries"], [])
        self.e.err("not_found", "browse", did, "a")
        # renaming an empty explicit folder; the parent of a moved folder stays
        self.e.ok("folder-rename", did, "z/moved/empty", "solo/empty2")
        self.assertEqual(names(self.e.ok("browse", did, "solo")), [("empty2", "folder")])
        self.e.ok("folder-rename", did, "solo/empty2", "elsewhere")
        self.assertEqual(self.e.ok("browse", did, "solo")["entries"], [], "solo is kept, empty")
        # refusals: into itself, onto an existing file/folder, a file source, a missing source
        g = self.gen(did)
        self.e.err("invalid_argument", "folder-rename", did, "z", "z/inner")
        self.e.err("invalid_argument", "folder-rename", did, "z/moved", "z")
        self.e.err("conflict", "folder-rename", did, "z/moved", "top.txt")
        self.e.err("conflict", "folder-rename", did, "z/moved", "solo")
        self.e.err("conflict", "folder-rename", did, "z/moved", "top.txt/x")
        self.e.err("invalid_argument", "folder-rename", did, "top.txt", "t2")
        self.e.err("not_found", "folder-rename", did, "missing", "m2")
        self.assertEqual(self.gen(did), g)
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_proof_covers_tree_rows_and_cache_advances(self):
        did, _ = self.setup_tree()
        self.e.ok("folder-rename", did, "a", "b2")
        self.e.ok("delete", did, "top.txt")
        # the cached digest was derived for the new head without a replay
        self.assertEqual(self.proof_cache_head(did), self.db_head(did))
        self.e.ok("browse", did)
        for sql in ("DELETE FROM folders WHERE path='b2/empty'",
                    "UPDATE trash SET object='%s'" % ("0" * 64),
                    "DELETE FROM trash_items",
                    "UPDATE dirs SET name='other'"):
            saved = os.path.join(self.e.root, "db.saved")
            shutil.copy(os.path.join(self.e.state, "okdisk.db"), saved)
            con = sqlite3.connect(os.path.join(self.e.state, "okdisk.db"))
            con.execute(sql)
            con.commit()
            con.close()
            self.e.err("corrupt", "browse", did)
            self.e.err("corrupt", "folder-create", did, "q")
            ch = self.e.ok("check")
            self.assertFalse(ch["healthy"], sql)
            self.assertFalse(ch["dirs"][0]["index_consistent"], sql)
            shutil.copy(saved, os.path.join(self.e.state, "okdisk.db"))
        self.assertTrue(self.e.ok("check")["healthy"])


class BinTest(TreeBase):
    def test_delete_file_into_bin_and_restore(self):
        did, files = self.setup_tree()
        doc = self.e.ok("delete", did, "a/x.txt")
        tid = doc["trash_id"]
        self.assertEqual(self.e.get(did, "a/x.txt")[1]["error"], "not_found")
        self.assertEqual(names(self.e.ok("browse", did, "a")), [("b", "folder"), ("empty", "folder")])
        items = self.bin_items()
        self.assertEqual(set(items), {tid})
        it = items[tid]
        self.assertEqual((it["dir"], it["path"], it["kind"], it["files"], it["size"]),
                         (did, "a/x.txt", "file", 1, len(files["a/x.txt"])))
        self.assertEqual(it["dir_name"], "docs")
        self.assertEqual(it["deleted_generation"], doc["generation"])
        # the payload is still on every member
        for sid in self.e.dir_status(did)["stores"]:
            self.assertTrue(os.path.exists(self.e.obj_path(self.e.store_path(sid), sha(files["a/x.txt"]))))
        r = self.e.ok("trash-restore", tid)
        self.assertEqual((r["path"], r["kind"]), ("a/x.txt", "file"))
        self.assertEqual(self.get_bytes(did, "a/x.txt"), files["a/x.txt"])
        self.assertEqual(self.bin_items(), {})
        self.e.err("not_found", "trash-restore", tid)
        self.e.err("invalid_argument", "trash-restore", "not-an-id")
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_restore_never_overwrites(self):
        did, files = self.setup_tree()
        tid = self.e.ok("delete", did, "a/x.txt")["trash_id"]
        self.e.put(did, "a/x.txt", b"newer content", expect=True)
        g = self.gen(did)
        self.e.err("conflict", "trash-restore", tid)
        self.assertEqual(self.gen(did), g)
        self.assertEqual(self.get_bytes(did, "a/x.txt"), b"newer content")
        self.assertIn(tid, self.bin_items())
        # a folder now occupying the target, or a file as its parent, also refuses
        self.e.err("conflict", "trash-restore", tid, "a/b")
        self.e.err("conflict", "trash-restore", tid, "top.txt/x.txt")
        # restore to another path instead
        r = self.e.ok("trash-restore", tid, "a/x (restored).txt")
        self.assertEqual(r["original_path"], "a/x.txt")
        self.assertEqual(self.get_bytes(did, "a/x (restored).txt"), files["a/x.txt"])
        self.assertEqual(self.get_bytes(did, "a/x.txt"), b"newer content")
        # folders: an existing folder at the target refuses, nothing is merged
        ftid = self.e.ok("folder-delete", did, "a/b")["trash_id"]
        self.e.ok("folder-create", did, "a/b")
        self.e.err("conflict", "trash-restore", ftid)
        self.e.ok("trash-restore", ftid, "a/b-old")
        self.assertEqual(self.get_bytes(did, "a/b-old/deep/d.bin"), files["a/b/deep/d.bin"])
        self.assertEqual(self.e.ok("browse", did, "a/b")["entries"], [])

    def test_folder_delete_and_restore(self):
        did, files = self.setup_tree()
        doc = self.e.ok("folder-delete", did, "a")
        tid = doc["trash_id"]
        self.assertEqual(names(self.e.ok("browse", did)), [("solo", "folder"), ("top.txt", "file")])
        self.assertEqual({f["path"] for f in self.e.ok("list", did)["files"]}, {"top.txt"})
        it = self.bin_items()[tid]
        self.assertEqual((it["kind"], it["path"], it["files"]), ("folder", "a", 3))
        self.assertEqual(it["size"], sum(len(v) for k, v in files.items() if k.startswith("a/")))
        # deleting an empty explicit folder; its parent stays
        etid = self.e.ok("folder-delete", did, "solo")["trash_id"]
        self.assertEqual(self.bin_items()[etid]["files"], 0)
        self.e.err("not_found", "folder-delete", did, "solo")
        self.e.err("invalid_argument", "folder-delete", did, "top.txt")
        self.e.ok("trash-restore", tid)
        self.assertEqual({f["path"] for f in self.e.ok("list", did)["files"]}, set(files))
        self.assertEqual(self.e.ok("browse", did, "a/empty")["entries"], [], "empty subfolder restored")
        for k, v in files.items():
            self.assertEqual(self.get_bytes(did, k), v)
        self.e.ok("trash-restore", etid)
        self.assertEqual(self.e.ok("browse", did, "solo")["entries"], [])
        # deleting the last file keeps its folder
        self.e.ok("delete", did, "a/b/deep/d.bin")
        self.assertEqual(self.e.ok("browse", did, "a/b/deep")["entries"], [])
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_cleanup_keeps_bin_payload(self):
        did, files = self.setup_tree()
        t1 = self.e.ok("delete", did, "top.txt")["trash_id"]
        t2 = self.e.ok("folder-delete", did, "a")["trash_id"]
        self.e.put(did, "solo/v", b"v1", expect=True)
        self.e.put(did, "solo/v", b"v2", expect=True)  # v1 is now garbage
        plan = self.e.ok("cleanup-plan")
        objs = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        self.assertIn(sha(b"v1"), objs)
        for v in files.values():
            self.assertNotIn(sha(v), objs, "a bin payload must never be planned")
        self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertTrue(self.e.ok("check")["healthy"])
        self.e.ok("trash-restore", t1)
        self.e.ok("trash-restore", t2)
        for k, v in files.items():
            self.assertEqual(self.get_bytes(did, k), v)

    def test_bin_of_one_directory_is_admin_global(self):
        did, _ = self.setup_tree()
        other = self.e.mkdir("other", 1)["id"]
        self.e.put(other, "o.txt", b"o", expect=True)
        t_other = self.e.ok("delete", other, "o.txt")["trash_id"]
        t_docs = self.e.ok("delete", did, "top.txt")["trash_id"]
        items = self.bin_items()
        self.assertEqual({k: v["dir"] for k, v in items.items()}, {t_other: other, t_docs: did})
        self.e.ok("trash-restore", t_other)
        self.assertEqual(self.get_bytes(other, "o.txt"), b"o")


class DirectoryTest(TreeBase):
    def test_rename_trash_restore_directory(self):
        did, files = self.setup_tree()
        self.e.ok("dir-rename", did, "Papers")
        self.assertEqual(self.e.dir_status(did)["name"], "Papers")
        self.assertTrue(self.e.ok("dir-rename", did, "Papers")["unchanged"])
        other = self.e.mkdir("docs", 1)["id"]  # the old name is free again
        self.e.err("exists", "dir-rename", did, "docs")
        self.e.err("exists", "mkdir", "Papers", 1)
        self.e.err("invalid_argument", "dir-rename", did, "bad\nname")
        doc = self.e.ok("dir-delete", did)
        tid = doc["trash_id"]
        st = self.e.ok("status")
        self.assertNotIn(did, [d["id"] for d in st["dirs"]])
        self.assertEqual([(d["id"], d["name"], d["trash_id"]) for d in st["trashed_dirs"]], [(did, "Papers", tid)])
        for args in (["list", did], ["browse", did], ["delete", did, "top.txt"], ["folder-create", did, "q"],
                     ["dir-rename", did, "x"], ["dir-delete", did], ["preflight", did]):
            self.e.err("not_found", *args)
        self.assertEqual(self.e.get(did, "top.txt")[1]["error"], "not_found")
        self.e.put(did, "new", b"n", expect="not_found")
        it = self.bin_items()[tid]
        self.assertEqual((it["kind"], it["dir"], it["dir_name"], it["files"]), ("dir", did, "Papers", len(files)))
        # the name of a directory in the bin is free; a restore never takes a used name
        self.e.ok("dir-rename", other, "Papers")
        self.e.err("conflict", "trash-restore", tid)
        self.e.ok("trash-restore", tid, "Papers (restored)")
        self.assertEqual(self.e.dir_status(did)["name"], "Papers (restored)")
        self.assertEqual(self.e.ok("status")["trashed_dirs"], [])
        for k, v in files.items():
            self.assertEqual(self.get_bytes(did, k), v)
        self.e.put(did, "after", b"writable again", expect=True)
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_directory_trash_and_restore_roll_forward_after_crash(self):
        did, files = self.setup_tree()
        code, _ = self.e.run("dir-delete", did, env={"OKDISK_CRASH": "before_finalize"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertTrue(self.e.ok("repair", did)["resolved_in_doubt"])
        tid = self.e.ok("status")["trashed_dirs"][0]["trash_id"]
        code, _ = self.e.run("trash-restore", tid, env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertTrue(self.e.ok("repair", did)["resolved_in_doubt"])
        self.assertEqual(self.e.ok("status")["trashed_dirs"], [])
        self.assertEqual(self.get_bytes(did, "top.txt"), b"top\n")

    def test_items_inside_a_trashed_directory_wait_for_it(self):
        did, _ = self.setup_tree()
        t_file = self.e.ok("delete", did, "top.txt")["trash_id"]
        t_dir = self.e.ok("dir-delete", did)["trash_id"]
        self.assertEqual(set(self.bin_items()), {t_dir})
        self.e.err("refused", "trash-restore", t_file)
        self.e.ok("trash-restore", t_dir)
        self.assertEqual(set(self.bin_items()), {t_file})
        self.e.ok("trash-restore", t_file)
        self.assertEqual(self.get_bytes(did, "top.txt"), b"top\n")


class FenceTest(TreeBase):
    def test_offline_member_refuses_every_tree_mutation(self):
        did, _ = self.setup_tree(r=2)
        ftid = self.e.ok("folder-delete", did, "solo")["trash_id"]
        members = self.e.dir_status(did)["stores"]
        gone = self.e.store_path(members[0])
        others = [p for p in self.e.paths if p != gone]
        before = {p: tree_snapshot(p) for p in others}
        db_before = tree_snapshot(self.e.state)
        self.e.hide(gone)
        for args in (["folder-create", did, "n"], ["folder-rename", did, "a", "n"], ["folder-delete", did, "a"],
                     ["delete", did, "top.txt"], ["trash-restore", ftid], ["dir-rename", did, "nn"],
                     ["dir-delete", did]):
            doc = self.e.err("replica_unavailable", *args)
            self.assertNotIn("txid", doc)
        after = {p: tree_snapshot(p) for p in others}
        self.assertEqual(before, after, "no fallback writes to the surviving or unassigned stores")
        db_after = tree_snapshot(self.e.state)
        self.assertEqual({k: v for k, v in db_before.items() if not k.startswith("proof")},
                         {k: v for k, v in db_after.items() if not k.startswith("proof")})
        self.e.unhide(gone)
        self.e.ok("folder-rename", did, "a", "n")

    def test_injected_store_failure_before_decision_changes_nothing(self):
        did, files = self.setup_tree(r=2)
        ftid = self.e.ok("folder-delete", did, "solo")["trash_id"]
        g = self.gen(did)
        view = (self.e.ok("browse", did)["entries"], self.e.ok("list", did)["files"], self.bin_items())
        bad = self.e.dir_status(did)["stores"][1]
        for args in (["folder-create", did, "n"], ["folder-rename", did, "a", "n"], ["folder-delete", did, "a"],
                     ["delete", did, "top.txt"], ["trash-restore", ftid], ["dir-rename", did, "nn"],
                     ["dir-delete", did]):
            doc = self.e.err("replica_unavailable", *args, env={"OKDISK_FAIL_STORE": bad})
            self.assertEqual(doc.get("cause"), "io_error", doc)
        self.assertEqual(self.gen(did), g)
        self.assertEqual((self.e.ok("browse", did)["entries"], self.e.ok("list", did)["files"], self.bin_items()), view)
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_partial_after_rebuild_is_read_only(self):
        did, _ = self.setup_tree(r=2)
        members = self.e.dir_status(did)["stores"]
        keep = self.e.store_path(members[1])
        cand, rb = self.e.rebuild("partial.db", [keep])
        self.assertEqual(rb["dirs"][0]["state"], "partial")
        st2 = os.path.join(self.e.root, "state-partial")
        self.e.ok("promote", cand, state=st2)
        self.assertTrue(self.e.ok("browse", did, state=st2)["latest_unknown"])
        for args in (["folder-create", did, "n"], ["folder-delete", did, "a"], ["dir-rename", did, "x"],
                     ["dir-delete", did]):
            self.e.err("read_only", *args, state=st2)


class AtomicityTest(TreeBase):
    def test_crash_before_decision_changes_nothing(self):
        did, files = self.setup_tree()
        g = self.gen(did)
        listing = self.e.ok("list", did)["files"]
        for point in ("after_prepare",):
            for args in (["folder-rename", did, "a", "z"], ["folder-delete", did, "a"], ["dir-delete", did],
                         ["dir-rename", did, "nn"]):
                code, _ = self.e.run(*args, env={"OKDISK_CRASH": point})
                self.assertEqual(code, CRASH_EXIT)
                self.assertEqual(self.gen(did), g)
                self.assertEqual(self.e.ok("list", did)["files"], listing)
        self.assertEqual(self.bin_items(), {})

    def test_crash_after_decision_rolls_forward(self):
        did, files = self.setup_tree()
        cases = [
            (["folder-rename", did, "a", "z"], lambda: self.assertEqual(self.get_bytes(did, "z/b/c.txt"), b"c data\n")),
            (["folder-delete", did, "z"], lambda: self.assertEqual(len(self.bin_items()), 1)),
            (["dir-rename", did, "renamed"], lambda: self.assertEqual(self.e.dir_status(did)["name"], "renamed")),
        ]
        for i, (args, verify) in enumerate(cases):
            point = ("after_pending", "after_commit_store:1", "before_finalize")[i]
            g = self.gen(did)
            code, _ = self.e.run(*args, env={"OKDISK_CRASH": point})
            self.assertEqual(code, CRASH_EXIT)
            # in doubt: blocks writes, never half applied
            self.e.err("in_doubt", "folder-create", did, "blocked")
            rep = self.e.ok("repair", did)
            self.assertTrue(rep["resolved_in_doubt"], rep)
            self.assertEqual(self.gen(did), g + 1)
            verify()
        # the bin item created by a rolled-forward folder-delete restores everything, and a restore
        # that crashed after its decision rolls forward too
        tid = list(self.bin_items())[0]
        code, _ = self.e.run("trash-restore", tid, env={"OKDISK_CRASH": "after_commit_store:1"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("in_doubt", "trash-restore", tid)
        self.assertTrue(self.e.ok("repair", did)["resolved_in_doubt"])
        self.assertEqual(self.bin_items(), {})
        for k, v in files.items():
            if k.startswith("a/"):
                self.assertEqual(self.get_bytes(did, "z/" + k[2:]), v)
        self.assertTrue(self.e.ok("check")["healthy"])


class RebuildTest(TreeBase):
    def exercise(self):
        did, files = self.setup_tree(r=2)
        other = self.e.mkdir("other", 2)["id"]
        self.e.put(other, "o/p.txt", b"other file", expect=True)
        self.e.ok("folder-rename", did, "a", "z/a")
        t_file = self.e.ok("delete", did, "top.txt")["trash_id"]
        t_folder = self.e.ok("folder-delete", did, "z/a/b")["trash_id"]
        self.e.ok("dir-rename", did, "Renamed")
        t_dir = self.e.ok("dir-delete", other)["trash_id"]
        self.e.ok("mkdir", "other", 1)  # takes the trashed directory's name
        return did, other, files, {"file": t_file, "folder": t_folder, "dir": t_dir}

    def view(self, did, other, state=None):
        st = self.e.ok("status", state=state)
        return dict(
            names=sorted((d["name"], d["generation"]) for d in st["dirs"]),
            trashed=[(d["id"], d["name"], d["trash_id"]) for d in st["trashed_dirs"]],
            bin={k: (v["dir"], v["path"], v["kind"], v["files"], v["size"]) for k, v in self.bin_items(state).items()},
            root=self.e.ok("browse", did, state=state)["entries"],
            za=self.e.ok("browse", did, "z/a", state=state)["entries"],
            files=self.e.ok("list", did, state=state)["files"],
        )

    def test_store_only_rebuild_after_db_loss(self):
        did, other, files, tids = self.exercise()
        want = self.view(did, other)
        # lose the catalog entirely
        shutil.rmtree(self.e.state)
        cand, rb = self.e.rebuild("cand.db", self.e.paths)
        self.assertTrue(rb["complete"], rb)
        self.assertEqual({d["state"] for d in rb["dirs"]}, {"ok"})
        by_id = {d["id"]: d for d in rb["dirs"]}
        self.assertEqual(by_id[did]["name"], "Renamed")
        self.assertEqual(by_id[other]["trash_id"], tids["dir"])
        self.e.ok("promote", cand)
        self.assertEqual(self.view(did, other), want)
        self.assertTrue(self.e.ok("check")["healthy"])
        # cleanup on the rebuilt catalog keeps every bin payload
        plan = self.e.ok("cleanup-plan")
        objs = {os.path.basename(i["path"]) for i in plan["items"] if i["kind"] == "object"}
        for v in list(files.values()) + [b"other file"]:
            self.assertNotIn(sha(v), objs)
        self.e.ok("cleanup-apply", plan["plan_id"])
        # everything restores from the rebuilt catalog
        self.e.err("conflict", "trash-restore", tids["dir"])  # "other" is taken by the new directory
        self.e.ok("trash-restore", tids["dir"], "other-old")
        self.assertEqual(self.get_bytes(other, "o/p.txt"), b"other file")
        self.e.ok("trash-restore", tids["file"])
        self.e.ok("trash-restore", tids["folder"])
        self.assertEqual(self.get_bytes(did, "top.txt"), b"top\n")
        self.assertEqual(self.get_bytes(did, "z/a/b/deep/d.bin"), files["a/b/deep/d.bin"])
        self.assertTrue(self.e.ok("check")["healthy"])
        # and a second rebuild of the new state still equals the index
        cand2, rb2 = self.e.rebuild("cand2.db", self.e.paths)
        self.assertTrue(rb2["complete"], rb2)

    def test_rebuild_reports_missing_bin_payload(self):
        did, other, files, tids = self.exercise()
        members = self.e.dir_status(did)["stores"]
        # damage the bin payload on one member: rebuild needs repair, repair restores it
        p = self.e.obj_path(self.e.store_path(members[0]), sha(b"top\n"))
        self.e.corrupt(p)
        cand, rb = self.e.rebuild("cand.db", self.e.paths)
        self.assertEqual({d["id"]: d["state"] for d in rb["dirs"]}[did], "needs_repair")
        ch = self.e.ok("check")
        self.assertFalse(ch["healthy"])
        rep = self.e.ok("repair", did)
        self.assertTrue(rep["complete"], rep)
        self.assertTrue(self.e.ok("check")["healthy"])


class RebalanceTest(TreeBase):
    def test_rebalance_copies_bin_payload(self):
        did, files = self.setup_tree(r=2)
        t = self.e.ok("folder-delete", did, "a")["trash_id"]
        tf = self.e.ok("delete", did, "top.txt")["trash_id"]
        old, keep = self.e.dir_status(did)["stores"]
        new = [s for s in self.e.ids if s not in (old, keep)][0]
        newp = self.e.store_path(new)
        self.e.ok("rebalance", did, old, new)
        for k, v in files.items():
            self.assertTrue(os.path.exists(self.e.obj_path(newp, sha(v))), k)
        # the old store leaves; the new member alone serves restored files
        self.e.hide(self.e.store_path(old))
        self.e.ok("trash-restore", t)
        self.e.ok("trash-restore", tf)
        self.e.hide(self.e.store_path(keep))
        for k, v in files.items():
            code, doc, data = self.e.get(did, k)
            self.assertEqual((code, data), (0, v), doc)
            self.assertEqual(doc["source_store"], new)


class MigrationTest(TreeBase):
    def make_v1(self):
        db = os.path.join(self.e.state, "okdisk.db")
        con = sqlite3.connect(db)
        con.executescript("""
            CREATE TABLE dirs_v1(dir_id TEXT PRIMARY KEY, name TEXT NOT NULL UNIQUE, replicas INTEGER NOT NULL,
              epoch INTEGER NOT NULL, head_gen INTEGER NOT NULL, head_hash TEXT NOT NULL, state TEXT NOT NULL,
              detail TEXT NOT NULL DEFAULT '');
            INSERT INTO dirs_v1 SELECT dir_id,name,replicas,epoch,head_gen,head_hash,state,detail FROM dirs;
            DROP TABLE dirs; ALTER TABLE dirs_v1 RENAME TO dirs;
            DROP TABLE folders; DROP TABLE trash; DROP TABLE trash_items;
            UPDATE meta SET value='1' WHERE key='schema_version';
        """)
        con.commit()
        con.close()
        shutil.rmtree(os.path.join(self.e.state, "proof"), ignore_errors=True)
        return db

    def test_v1_catalog_is_upgraded_once(self):
        self.e.register_all()
        did = self.e.mkdir("docs", 2)["id"]
        self.e.put(did, "a.txt", b"a", expect=True)
        db = self.make_v1()
        # an injected failure of the upgrade leaves the v1 catalog exactly as it was
        before = open(db, "rb").read()
        self.e.err("io_error", "status", env={"OKDISK_FAIL": "migrate_commit"})
        self.assertEqual(open(db, "rb").read(), before)
        # a writer opening a v1 catalog upgrades it, then proceeds
        _, doc = self.e.put(did, "b.txt", b"b", expect=True)
        self.assertIn("catalog_upgraded", [w["code"] for w in doc["warnings"]])
        # a read-only command upgrades under the exclusive lock, then reopens read-only
        self.make_v1()
        st = self.e.ok("status")
        self.assertIn("catalog_upgraded", [w["code"] for w in st["warnings"]])
        self.assertNotIn("catalog_upgraded", [w["code"] for w in self.e.ok("status")["warnings"]])
        con = sqlite3.connect(db)
        self.assertEqual(con.execute("SELECT value FROM meta WHERE key='schema_version'").fetchone()[0], "2")
        con.close()
        self.assertEqual(self.get_bytes(did, "a.txt"), b"a")
        self.e.ok("folder-create", did, "f")
        self.e.ok("delete", did, "a.txt")
        self.assertEqual(names(self.e.ok("browse", did)), [("f", "folder"), ("b.txt", "file")])
        self.assertTrue(self.e.ok("check")["healthy"])


if __name__ == "__main__":
    if not os.path.exists(CLI):
        raise SystemExit("okdiskctl not built: %s" % CLI)
    unittest.main()
