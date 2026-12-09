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
import hashlib
import os
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Barrier
import shutil
import sqlite3
import sys
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
sys.path.insert(0, HERE)

from core_cli_test import CLI, CRASH_EXIT, Base, Env, sha, tree_snapshot  # noqa: E402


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
    def test_grouped_folder_browse_and_restore_after_rebuild(self):
        did, files = self.setup_tree()
        file_id = self.e.ok("delete", did, "a/b/c.txt")["trash_id"]
        nested_id = self.e.ok("folder-delete", did, "a/b/deep")["trash_id"]
        implied = "a/implied/empty/deep"
        self.e.ok("folder-create", did, implied)
        self.e.put(did, "ab/outside", b"outside", expect=True)
        outside = self.e.ok("delete", did, "ab/outside")["trash_id"]
        parent = self.e.ok("folder-delete", did, "a")["trash_id"]
        self.assertEqual(set(self.bin_items()), {outside, parent})
        self.assertEqual(self.bin_items()[parent]["files"], 3)
        for gone in (file_id, nested_id):
            self.e.err("not_found", "trash-restore", gone)
        self.e.err("invalid_path", "trash-browse", parent, "../ab")
        self.e.err("not_found", "trash-browse", parent, "ab")
        self.e.err("invalid_argument", "trash-browse", outside)

        candidate, _ = self.e.rebuild("grouped.db", self.e.paths)
        state = os.path.join(self.e.root, "grouped-state")
        self.e.ok("promote", candidate, state=state)
        self.assertEqual(self.bin_items(state=state), self.bin_items())
        def browse(*path):
            return self.e.ok("trash-browse", parent, *path, state=state)
        self.assertEqual(names(browse()), [("b", "folder"), ("empty", "folder"), ("implied", "folder"), ("x.txt", "file")])
        self.assertEqual(browse("empty")["entries"], [])
        self.assertEqual(names(browse("implied/empty")), [("deep", "folder")])
        self.assertEqual(names(browse("b")), [("deep", "folder"), ("c.txt", "file")])
        entry, = browse("b/deep")["entries"]
        self.assertEqual((entry["path"], entry["sha256"]), ("b/deep/d.bin", sha(files["a/b/deep/d.bin"])))
        self.e.ok("trash-restore", parent, state=state)
        for path, data in files.items():
            self.assertEqual(self.get_bytes(did, path, state=state), data)
        self.assertEqual(set(self.bin_items(state=state)), {outside})
        self.assertTrue(self.e.ok("check", state=state)["healthy"])

    def test_rebuild_preserves_legacy_folder_trash_semantics(self):
        did, files = self.setup_tree()
        file_id = self.e.ok("delete", did, "a/b/c.txt")["trash_id"]
        folder = self.e.ok("folder-delete", did, "a")
        # Synthesize the historical spelling in the final committed record. Rebuild is
        # store-only: no live DB or proof digest from the new fold is used.
        for sid in self.e.dir_status(did)["stores"]:
            commit = Path(self.e.store_path(sid), "dirs", did, "commits", f"{folder['generation']:020d}.json")
            raw = commit.read_bytes()
            self.assertIn(b'"op":"trash_subtree"', raw)
            commit.chmod(0o600)
            commit.write_bytes(raw.replace(b'"op":"trash_subtree"', b'"op":"trash_folder"'))
        candidate, _ = self.e.rebuild("legacy-grouping.db", self.e.paths)
        state = os.path.join(self.e.root, "legacy-grouping-state")
        self.e.ok("promote", candidate, state=state)
        self.assertEqual(set(self.bin_items(state=state)), {file_id, folder["trash_id"]})
        self.e.ok("trash-restore", folder["trash_id"], state=state)
        self.e.get(did, "a/b/c.txt", state=state, expect="not_found")
        self.e.ok("trash-restore", file_id, state=state)
        self.assertEqual(self.get_bytes(did, "a/b/c.txt", state=state), files["a/b/c.txt"])

    def test_grouped_folder_delete_rolls_forward_atomically(self):
        did, files = self.setup_tree()
        file_id = self.e.ok("delete", did, "a/b/c.txt")["trash_id"]
        code, _ = self.e.run("folder-delete", did, "a", env={"OKDISK_CRASH": "after_prepare"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertEqual(set(self.bin_items()), {file_id})
        code, _ = self.e.run("folder-delete", did, "a", env={"OKDISK_CRASH": "before_finalize"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertTrue(self.e.ok("repair", did)["resolved_in_doubt"])
        item, = self.bin_items().values()
        self.assertEqual((item["path"], item["files"]), ("a", 3))
        self.e.ok("trash-restore", item["id"])
        for path, data in files.items():
            self.assertEqual(self.get_bytes(did, path), data)

    def test_grouped_rmdir_and_conflicts_preserve_other_versions(self):
        did, _ = self.setup_tree()
        self.e.put(did, "solo/old", b"old", expect=True)
        self.e.ok("delete", did, "solo/old")
        tid = self.e.ok("rmdir", did, "solo")["trash_id"]
        self.assertEqual(names(self.e.ok("trash-browse", tid)), [("old", "file")])
        self.e.ok("trash-restore", tid)
        self.assertEqual(self.get_bytes(did, "solo/old"), b"old")

        for path in ("test/duplicate", "test/branch", "test/leaf/inner", "test/shared/old"):
            self.e.put(did, path, path.encode(), expect=True)
        dup = self.e.ok("delete", did, "test/duplicate")["trash_id"]
        branch = self.e.ok("delete", did, "test/branch")["trash_id"]
        leaf = self.e.ok("folder-delete", did, "test/leaf")["trash_id"]
        self.e.ok("folder-delete", did, "test/shared")
        for path in ("test/duplicate", "test/branch/new", "test/leaf", "test/shared/new"):
            self.e.put(did, path, b"new", expect=True)
        parent = self.e.ok("folder-delete", did, "test")["trash_id"]
        self.assertEqual(set(self.bin_items()), {dup, branch, leaf, parent})
        self.assertEqual(names(self.e.ok("trash-browse", parent, "shared")), [("new", "file"), ("old", "file")])
        self.e.ok("trash-restore", parent)
        self.assertEqual(self.get_bytes(did, "test/shared/old"), b"test/shared/old")
        self.assertEqual(self.get_bytes(did, "test/shared/new"), b"new")
        self.assertEqual(self.get_bytes(did, "test/duplicate"), b"new")
        for item, target, original in ((dup, "older-duplicate", "test/duplicate"),
                                       (branch, "older-branch", "test/branch"),
                                       (leaf, "older-leaf", "test/leaf/inner")):
            self.e.ok("trash-restore", item, target)
            self.assertEqual(self.get_bytes(did, target + ("/inner" if item == leaf else "")), original.encode())
        self.assertFalse(self.bin_items())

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


class PurgeTest(TreeBase):
    def test_single_purge_cleanup_rebuild_and_unregister(self):
        self.e.register_all()
        a = self.e.mkdir("archive", 1)["id"]
        b = self.e.mkdir("live", 1)["id"]
        shared, unique = b"shared", b"unique"
        self.e.put(a, "group/shared", shared, expect=True)
        self.e.put(a, "group/unique", unique, expect=True)
        self.e.put(b, "replacement", shared, expect=True)
        obsolete = self.e.ok("delete", b, "replacement")["trash_id"]
        self.e.put(b, "replacement", shared, expect=True)
        self.e.ok("trash-purge", obsolete)
        self.assertEqual(self.get_bytes(b, "replacement"), shared)
        nested = self.e.ok("folder-delete", a, "group")["trash_id"]
        whole = self.e.ok("dir-delete", a)["trash_id"]
        self.e.err("not_found", "trash-purge", nested)
        self.e.ok("trash-purge", whole)
        self.assertEqual(self.bin_items(), {})
        self.e.err("not_found", "browse", a)
        self.e.err("not_found", "trash-browse", whole)
        for item in (obsolete, nested, whole):
            self.e.err("not_found", "trash-restore", item)
        status = self.e.ok("status")
        self.assertEqual(status["trashed_dirs"], [])
        dead = status["purged_dirs"][0]
        self.assertEqual(dead["id"], a)
        for _ in range(2):  # normal cleanup quarantine, then physical purge
            plan = self.e.ok("cleanup-plan")
            self.e.ok("cleanup-apply", plan["plan_id"])
        for path in self.e.paths:
            self.assertFalse(os.path.exists(self.e.obj_path(path, sha(unique))))
        self.assertEqual(self.get_bytes(b, "replacement"), shared)

        cand, _ = self.e.rebuild("purged.db", self.e.paths)
        self.e.ok("promote", cand)
        self.assertEqual(self.bin_items(), {})
        self.e.err("not_found", "browse", a)
        for item in (obsolete, nested, whole):
            self.e.err("not_found", "trash-restore", item)
        self.assertEqual(self.get_bytes(b, "replacement"), shared)

        old = dead["stores"][0]
        path = self.e.store_path(old)
        before = tree_snapshot(path)
        self.e.ok("unregister", old)
        self.assertEqual(tree_snapshot(path), before)
        self.assertEqual(self.bin_items(), {})
        self.assertEqual(self.e.ok("status")["purged_dirs"][0]["stores"], [old])
        plan = self.e.ok("cleanup-plan")
        self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertEqual(self.get_bytes(b, "replacement"), shared)

    def test_purged_replicas_can_be_removed_one_by_one(self):
        self.e.add_store_dir("s3")
        self.e.register_all()
        directory = self.e.mkdir("archive", 2)
        did = directory["id"]
        retired, survivor = directory["stores"]
        target, other = (s for s in self.e.ids if s not in directory["stores"])
        data = b"shared across directories"
        self.e.put(did, "shared", data, expect=True)
        self.e.ok("rebalance", did, retired, target)
        # Put a live reference on the unaffected store before releasing the archive's replicas.
        hidden = [self.e.store_path(sid) for sid in (retired, survivor, target)]
        for path in hidden:
            self.e.hide(path)
        live = self.e.mkdir("live", 1)["id"]
        self.assertEqual(self.e.dir_status(live)["stores"], [other])
        self.e.put(live, "shared", data, expect=True)
        for path in hidden:
            self.e.unhide(path)
        deleted = self.e.ok("dir-delete", did)["trash_id"]
        self.e.err("conflict", "unregister", survivor)
        self.e.ok("trash-purge", deleted)

        for sid in (survivor, target):
            self.e.ok("unregister", sid)
            plan = self.e.ok("cleanup-plan")
            self.e.ok("cleanup-apply", plan["plan_id"])
            self.assertEqual(self.get_bytes(live, "shared"), data)

        retired_path = Path(self.e.store_path(retired)) / "dirs" / did / "commits"
        self.assertTrue(list(retired_path.glob("*.json")))
        other_tmp = Path(self.e.store_path(other)) / "tmp" / "discard-me"
        other_tmp.write_bytes(b"unused temp")
        plan = self.e.ok("cleanup-plan")
        self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertFalse(other_tmp.exists())
        self.assertTrue(list(retired_path.glob("*.json")))
        self.assertEqual(self.get_bytes(live, "shared"), data)

        # Losing the entire retired tree (including its fence) must not expose the
        # store's objects or quarantine. A store with only the broadcast hint is safe.
        shutil.rmtree(retired_path.parent)
        seeds = {}
        for sid in (retired, other):
            store = Path(self.e.store_path(sid))
            self.assertTrue((store / "catalog" / f"{did}.json").is_file())
            self.assertFalse((store / "dirs" / did).exists())
            digest = sha(b"unattributed after tree loss")
            obj = Path(self.e.obj_path(store, digest))
            obj.parent.mkdir(parents=True, exist_ok=True)
            obj.write_bytes(b"unattributed after tree loss")
            q = store / "trash" / ("a" * 32) / f"objects_{digest[:2]}_{digest}"
            q.parent.mkdir(parents=True)
            q.write_bytes(b"unattributed after tree loss")
            seeds[sid] = (obj, q)
        plan = self.e.ok("cleanup-plan")
        self.assertFalse(any(i["store"] == retired and i["kind"] in ("object", "purge") for i in plan["items"]))
        self.assertEqual({i["kind"] for i in plan["items"] if i["store"] == other}, {"object", "purge"})
        self.e.ok("cleanup-apply", plan["plan_id"])
        self.assertTrue(all(p.exists() for p in seeds[retired]))
        self.assertTrue(all(not p.exists() for p in seeds[other]))
        self.assertEqual(self.get_bytes(live, "shared"), data)

    def test_empty_after_last_store_removed_requires_durable_purge_evidence(self):
        self.e.register_all()
        gone = self.e.mkdir("z-archive", 1)
        live = self.e.mkdir("a-live", 1)
        self.assertNotEqual(gone["stores"], live["stores"])
        did = gone["id"]
        self.e.ok("trash-purge", self.e.ok("dir-delete", did)["trash_id"])
        self.e.ok("unregister", gone["stores"][0])
        self.e.put(live["id"], "file", b"live", expect=True)
        item = self.e.ok("delete", live["id"], "file")["trash_id"]
        shutil.rmtree(Path(self.e.state) / "proof")

        db_path = Path(self.e.state) / "okdisk.db"
        key = f"detached_purge/{did}"
        with sqlite3.connect(db_path) as db:
            (receipt,) = db.execute("SELECT value FROM meta WHERE key=?", (key,)).fetchone()
            db.execute("DELETE FROM meta WHERE key=?", (key,))
        self.assertEqual(self.e.err("corrupt", "trash-empty")["purged"], 0)
        self.assertIn(item, self.bin_items())
        with sqlite3.connect(db_path) as db:
            db.execute("INSERT INTO meta VALUES(?,?)", (key, receipt))
            db.execute("UPDATE dirs SET name='damaged' WHERE dir_id=?", (did,))
        self.assertEqual(self.e.err("corrupt", "trash-empty")["purged"], 0)
        self.e.err("corrupt", "cleanup-plan")
        self.assertIn(item, self.bin_items())
        with sqlite3.connect(db_path) as db:
            db.execute("UPDATE dirs SET name='z-archive' WHERE dir_id=?", (did,))
        self.assertEqual(self.e.ok("trash-empty")["purged"], 1)
        self.assertEqual(self.bin_items(), {})

    def test_corrupt_purge_flag_does_not_release_live_assignment(self):
        self.e.register_all()
        directory = self.e.mkdir("live", 1)
        with sqlite3.connect(os.path.join(self.e.state, "okdisk.db")) as db:
            db.execute("UPDATE dirs SET trash_id='purged' WHERE dir_id=?", (directory["id"],))
        self.e.err("corrupt", "unregister", directory["stores"][0])

    def test_empty_groups_by_directory_and_reports_partial_failure(self):
        self.e.register_all()
        a = self.e.mkdir("a-first", 1)["id"]
        b = self.e.mkdir("b-second", 2)["id"]
        for directory in (a, b):
            self.e.put(directory, "file", b"data", expect=True)
            self.e.ok("delete", directory, "file")
            self.e.ok("folder-create", directory, "folder")
            self.e.ok("folder-delete", directory, "folder")
        whole = self.e.ok("dir-delete", b)["trash_id"]
        self.assertEqual(len(self.bin_items()), 3)
        member = self.e.dir_status(a)["stores"][0]
        with sqlite3.connect(os.path.join(self.e.state, "okdisk.db")) as db:
            fail = db.execute("SELECT store_id FROM members WHERE dir_id=? AND store_id!=?", (b, member)).fetchone()[0]
        result = self.e.err("replica_unavailable", "trash-empty", env={"OKDISK_FAIL_STORE": fail})
        self.assertEqual(result["purged"], 2)
        self.assertEqual(list(self.bin_items()), [whole])
        self.assertEqual(self.e.ok("trash-empty")["purged"], 1)
        self.assertEqual(self.e.ok("trash-empty")["purged"], 0)
        self.assertEqual(self.bin_items(), {})

    def test_empty_recovers_in_doubt_and_replays_from_stores(self):
        did, _ = self.setup_tree()
        f = self.e.ok("delete", did, "top.txt")["trash_id"]
        group = self.e.ok("folder-delete", did, "a")["trash_id"]
        code, _ = self.e.run("trash-empty", env={"OKDISK_CRASH": "after_pending"})
        self.assertEqual(code, CRASH_EXIT)
        error = self.e.err("in_doubt", "trash-empty")
        self.assertEqual(error["purged"], 0)
        self.assertEqual(len(error["txid"]), 32)
        self.e.ok("repair", did)
        self.assertEqual(self.bin_items(), {})
        candidate, _ = self.e.rebuild("empty.db", self.e.paths)
        self.e.ok("promote", candidate)
        self.assertEqual(self.bin_items(), {})
        for item in (f, group):
            self.e.err("not_found", "trash-restore", item)
        self.assertIn(("solo", "folder"), names(self.e.ok("browse", did)))

    def test_empty_checks_missing_item_and_stale_head(self):
        self.e.register_all()
        d = self.e.mkdir("docs", 1)["id"]
        self.e.put(d, "file", b"data", expect=True)
        before_delete = os.path.join(self.e.root, "before-delete.db")
        dbpath = os.path.join(self.e.state, "okdisk.db")
        with sqlite3.connect(dbpath) as db, sqlite3.connect(before_delete) as backup:
            db.backup(backup)
        item = self.e.ok("delete", d, "file")["trash_id"]
        with sqlite3.connect(dbpath) as db:
            db.execute("DELETE FROM trash_items WHERE trash_id=?", (item,))
        self.assertEqual(self.e.err("corrupt", "trash-empty")["purged"], 0)
        with sqlite3.connect(dbpath) as db:
            db.execute("DELETE FROM dirs WHERE dir_id=?", (d,))
        self.assertEqual(self.e.err("conflict", "trash-empty")["purged"], 0)
        with sqlite3.connect(dbpath) as db, sqlite3.connect(before_delete) as backup:
            backup.backup(db)
        self.assertEqual(self.e.err("conflict", "trash-empty")["purged"], 0)


    def test_empty_refuses_hint_only_missing_directory(self):
        self.e.register_all()
        missing = self.e.mkdir("missing", 1)["id"]
        store = self.e.store_path(self.e.dir_status(missing)["stores"][0])
        self.e.ok("dir-delete", missing)
        self.assertTrue(Path(store, "catalog", missing + ".json").is_file())
        shutil.rmtree(Path(store, "dirs", missing))
        present = self.e.mkdir("present", 1)["id"]
        self.e.ok("folder-create", present, "safe")
        keep = self.e.ok("folder-delete", present, "safe")["trash_id"]
        with sqlite3.connect(os.path.join(self.e.state, "okdisk.db")) as db:
            db.execute("DELETE FROM dirs WHERE dir_id=?", (missing,))
        self.assertEqual(self.e.err("conflict", "trash-empty")["purged"], 0)
        self.assertEqual(set(self.bin_items()), {keep})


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


class NativeWriteTest(TreeBase):
    def setUp(self):
        self.e = Env(self, nstores=2)
        self.e.register_all()
        self.did = self.e.mkdir("native", 2)["id"]
        self.scratch = Path(self.e.root, "scratch")
        self.scratch.mkdir()
        self.e.put(self.did, "f", b"abcdefgh", expect=True)

    def write_args(self, path, offset, body, cap=1 << 20):
        return ("write-at", self.did, path, offset, cap, self.scratch, self.e.write(f"patch-{offset}", body))

    def resize_args(self, path, n, cap=1 << 20):
        return ("resize", self.did, path, n, cap, self.scratch)

    def assert_replicated(self, path, data, generation):
        for store in self.e.paths:
            self.assertEqual(Path(self.e.obj_path(store, sha(data))).read_bytes(), data)
            commit = Path(store, "dirs", self.did, "commits", f"{generation:020d}.json")
            self.assertTrue(commit.is_file())
        self.assertEqual(self.get_bytes(self.did, path), data)
        self.assertEqual(list(self.scratch.iterdir()), [])

    def assert_sparse_objects(self, digest):
        # Physical hole reporting/allocation is filesystem-specific. Check it on filesystems
        # that preserve holes created by seek/write through fsync (as ext4 and XFS do).
        probe = self.scratch / "sparse-probe"
        with probe.open("wb") as f:
            f.write(b"x")
            f.seek(1 << 18)
            f.write(b"x")
            f.flush()
            os.fsync(f.fileno())
            st = os.fstat(f.fileno())
        probe.unlink()
        if st.st_blocks * 512 < st.st_size:
            for store in self.e.paths:
                obj = Path(self.e.obj_path(store, digest)).stat()
                self.assertLess(obj.st_blocks * 512, obj.st_size)

    def test_concurrent_disjoint_writes_and_sparse_resize(self):
        d = self.did
        args = [self.write_args("f", 1, b"AA"), self.write_args("f", 5, b"ZZ")]
        barrier = Barrier(2)

        def write(args):
            barrier.wait(timeout=5)
            return self.e.ok(*args)

        g = self.gen(d)
        with ThreadPoolExecutor(2) as pool:
            results = list(pool.map(write, args))
        self.assertEqual(sorted(r["generation"] for r in results), [g + 1, g + 2])
        self.assert_replicated("f", b"aAAdeZZh", g + 2)
        sparse_end = 1 << 18
        r = self.e.ok(*self.write_args("f", sparse_end, b"!"))
        data = b"aAAdeZZh" + bytes(sparse_end - 8) + b"!"
        self.assertEqual((r["size"], r["sha256"]), (len(data), sha(data)))
        self.assert_replicated("f", data, g + 3)
        self.assert_sparse_objects(sha(data))
        r = self.e.ok(*self.resize_args("f", 2))
        self.assert_replicated("f", b"aA", r["generation"])
        r = self.e.ok(*self.resize_args("f", sparse_end))
        self.assert_replicated("f", b"aA" + bytes(sparse_end - 2), r["generation"])
        self.assert_sparse_objects(r["sha256"])
        self.assertEqual(self.e.ok(*self.write_args("f", sparse_end + 1, b""))["generation"], r["generation"])
        self.assertEqual(self.e.ok(*self.resize_args("f", sparse_end))["generation"], r["generation"])
        self.assertEqual(self.gen(d), r["generation"])

    def test_create_move_replacement_and_rebuild(self):
        d = self.did
        input_file = self.e.write("new", b"new")
        self.e.err("precondition_failed", "put-if-absent", d, "f", input_file)
        self.e.ok("folder-create", d, "parent")
        self.e.ok("put-if-absent", d, "parent/source", input_file)
        self.e.ok("folder-create", d, "empty")
        self.e.ok("folder-create", d, "busy/empty-child")
        self.e.put(d, "branch/sub/x", b"x", expect=True)
        self.e.ok("folder-create", d, "branch/kept")
        g = self.gen(d)
        for code, old, new in (("not_found", "missing", "f"), ("not_found", "f", "nonexistent/f"),
                               ("not_empty", "branch", "busy"), ("is_directory", "f", "empty"),
                               ("not_directory", "branch", "f"), ("invalid_argument", "branch", "branch/new"),
                               ("not_empty", "branch/sub", "branch"), ("not_directory", "branch", "f/new")):
            self.e.err(code, "move", d, old, new)
        longer = "/".join(["\u00e9" * 127] * 4)
        self.e.ok("folder-create", d, longer.rsplit("/", 1)[0])
        g += 1
        self.e.err("invalid_path", "move", d, "branch", longer)
        self.assertEqual(self.e.ok("move", d, "f", "f")["generation"], g)
        before = [tree_snapshot(Path(s, "objects")) for s in self.e.paths]
        r = self.e.ok("move", d, "parent/source", "f")
        self.assertEqual((r["kind"], r["generation"]), ("file", g + 1))
        r = self.e.ok("move", d, "branch", "empty")
        self.assertEqual((r["kind"], r["generation"]), ("folder", g + 2))
        self.assertEqual(before, [tree_snapshot(Path(s, "objects")) for s in self.e.paths])
        self.assertEqual(self.get_bytes(d, "f"), b"new")
        self.assertEqual(self.get_bytes(d, "empty/sub/x"), b"x")
        self.assertEqual(self.e.get(d, "parent/source")[1]["error"], "not_found")
        self.assertEqual(names(self.e.ok("browse", d, "parent")), [])
        self.assertEqual(names(self.e.ok("browse", d, "empty")), [("kept", "folder"), ("sub", "folder")])
        self.assertEqual(self.bin_items(), {})
        candidate, _ = self.e.rebuild("candidate.db", self.e.paths)
        state = Path(self.e.root, "rebuilt")
        self.e.ok("promote", candidate, state=state)
        self.assertEqual(self.get_bytes(d, "f", state=state), b"new")
        self.assertEqual(self.get_bytes(d, "empty/sub/x", state=state), b"x")
        self.assertTrue(self.e.ok("check", state=state)["healthy"])

    def test_exclusive_verifier_survives_repair_and_rebuild_but_not_replacement(self):
        d = self.did
        empty = self.e.write("empty", b"")
        args = ("put-if-absent", d, "exclusive", empty, "verifier")
        g = self.gen(d)
        self.e.err("replica_unavailable", *args, env={"OKDISK_FAIL_STORE": self.e.ids[1]})
        self.assertEqual(self.gen(d), g)
        self.assertEqual(self.e.run(*args, env={"OKDISK_CRASH": "after_pending"})[0], CRASH_EXIT)
        self.e.err("in_doubt", *args)
        # Pending repair must know exclusive records carry a payload, even for an empty file.
        os.unlink(self.e.obj_path(self.e.paths[1], sha(b"")))
        self.assertTrue(self.e.ok("repair", d)["resolved_in_doubt"])
        self.assertTrue(self.e.ok(*args)["replayed"])
        w = self.e.ok(*self.write_args("exclusive", 0, b"changed"))
        replay = self.e.ok(*args)
        self.assertEqual((replay["generation"], replay["sha256"], replay["size"], replay["replayed"]),
                         (w["generation"], sha(b"changed"), 7, True))
        self.assertEqual(self.gen(d), w["generation"])
        self.e.err("precondition_failed", *args[:-1], "different")
        other = ("put-if-absent", d, "other", empty, "verifier")
        self.assertFalse(self.e.ok(*other)["replayed"], "verifiers are scoped to a path")
        self.e.ok("move", d, "f", "exclusive")
        self.e.err("precondition_failed", *args)
        self.e.ok("delete", d, "exclusive")
        self.e.err("precondition_failed", *args)
        self.assertEqual(self.e.get(d, "exclusive")[1]["error"], "not_found")
        candidate, _ = self.e.rebuild("exclusive.db", self.e.paths)
        state = Path(self.e.root, "replayed")
        self.e.ok("promote", candidate, state=state)
        self.e.err("precondition_failed", *args, state=state)
        self.assertTrue(self.e.ok(*other, state=state)["replayed"])
        self.assertTrue(self.e.ok("check", state=state)["healthy"])

    def test_rmdir_emptiness_race_and_pending_recovery(self):
        d = self.did
        self.e.ok("folder-create", d, "parent/child")
        self.e.err("not_empty", "rmdir", d, "parent")
        self.e.err("not_directory", "rmdir", d, "f")
        self.e.ok("rmdir", d, "parent/child")
        self.assertEqual(names(self.e.ok("browse", d, "parent")), [])
        before = self.gen(d)
        self.assertEqual(self.e.run("rmdir", d, "parent", env={"OKDISK_CRASH": "after_prepare"})[0], CRASH_EXIT)
        self.assertEqual(self.gen(d), before)
        self.assertEqual(names(self.e.ok("browse", d, "parent")), [])
        barrier = Barrier(2)
        empty = self.e.write("child", b"")

        def race(args):
            barrier.wait(timeout=5)
            return self.e.run(*args)[1]

        with ThreadPoolExecutor(2) as pool:
            remove, create = pool.map(race, [("rmdir", d, "parent"),
                                            ("put-if-absent", d, "parent/file", empty, "verifier")])
        self.assertNotEqual(remove["ok"], create["ok"], (remove, create))
        if remove["ok"]:
            self.assertEqual(create["error"], "not_found")
            self.e.err("not_found", "browse", d, "parent")
            self.e.ok("folder-create", d, "parent")
        else:
            self.assertEqual(remove["error"], "not_empty")
            self.assertEqual(self.get_bytes(d, "parent/file"), b"")
            self.e.ok("delete", d, "parent/file")
        self.assertEqual(self.e.run("rmdir", d, "parent", env={"OKDISK_CRASH": "after_commit_store:1"})[0], CRASH_EXIT)
        self.e.err("in_doubt", "rmdir", d, "parent")
        self.assertTrue(self.e.ok("repair", d)["resolved_in_doubt"])
        self.e.err("not_found", "browse", d, "parent")
        self.assertTrue(self.e.ok("check")["healthy"])

    def test_patch_overlay_preserves_old_objects(self):
        d = self.did
        data = hashlib.shake_256(b"dense PATCH base").digest(3 * 65536)
        self.e.put(d, "f", data, expect=True)
        old = []
        for offset, payload, size in (
            (65527, bytes(65557), None),  # overwrite with zeros across two stream boundaries
            (len(data), b"append", None),
            (None, None, 100003),  # truncate through a block
            (None, None, 270012),  # grow without resurrecting truncated data
        ):
            old.append((data, [Path(self.e.obj_path(s, sha(data))).stat().st_ino for s in self.e.paths]))
            if offset is not None:
                result = self.e.ok(*self.write_args("f", offset, payload))
                data = data[:offset] + payload + data[offset + len(payload):]
            else:
                result = self.e.ok(*self.resize_args("f", size))
                data = data[:size].ljust(size, b"\0")
            self.assertEqual((result["size"], result["sha256"]), (len(data), sha(data)))
            self.assert_replicated("f", data, result["generation"])
        for data, inodes in old:
            for store, inode in zip(self.e.paths, inodes):
                p = Path(self.e.obj_path(store, sha(data)))
                st = p.stat()
                self.assertEqual((st.st_ino, st.st_mode & 0o777, st.st_nlink), (inode, 0o400, 1))
                self.assertEqual(p.read_bytes(), data)

    def test_patch_uses_verified_replica_when_another_base_is_bad(self):
        for bad_index, corrupt in ((0, False), (1, True), (1, False), (0, True)):
            with self.subTest(bad_index=bad_index, corrupt=corrupt):
                original = f"{bad_index} {corrupt} ".encode() * 4096
                self.e.put(self.did, "f", original, expect=True)
                good = Path(self.e.obj_path(self.e.paths[1 - bad_index], sha(original)))
                bad = Path(self.e.obj_path(self.e.paths[bad_index], sha(original)))
                if corrupt:
                    self.e.corrupt(str(bad))
                    damaged = bad.read_bytes()
                else:
                    bad.unlink()
                # Do not bless a no-op when it would still reference an invalid current copy.
                self.e.err("corrupt" if corrupt else "replica_unavailable", *self.resize_args("f", len(original)))
                r = self.e.ok(*self.write_args("f", 8, b"replacement"))
                self.assert_replicated("f", original[:8] + b"replacement" + original[19:], r["generation"])
                self.assertEqual(good.read_bytes(), original)
                if corrupt:
                    self.assertEqual(bad.read_bytes(), damaged)
                else:
                    self.assertFalse(bad.exists())

    def test_patch_failures_and_in_doubt_move(self):
        d = self.did
        g = self.gen(d)
        arg = self.write_args("f", 3, b"XY")
        original = b"abcdefgh"
        bases = [Path(self.e.obj_path(s, sha(original))) for s in self.e.paths]
        for f in bases:
            f.rename(f.with_suffix(".saved"))
        self.e.err("replica_unavailable", *arg)
        for f in bases:
            f.with_suffix(".saved").rename(f)
            self.e.corrupt(str(f))
        self.e.err("corrupt", *self.resize_args("f", 0))
        self.e.err("corrupt", *self.write_args("f", 0, b"a"))  # even if the bad byte would be overwritten
        self.assertEqual(self.gen(d), g)
        for f in bases:
            f.write_bytes(original)
            f.chmod(0o400)
        self.e.err("too_large", *self.resize_args("f", 0, cap=4))
        self.e.err("too_large", *self.write_args("f", 7, b"too long", cap=8))
        failure = self.e.err("replica_unavailable", *arg, env={"OKDISK_FAIL_STORE": self.e.ids[1]})
        self.assertEqual(failure["cause"], "io_error")
        code, _ = self.e.run(*arg, env={"OKDISK_CRASH": "after_objects"})
        self.assertEqual(code, CRASH_EXIT)
        self.assertEqual(self.gen(d), g)
        self.assert_replicated("f", b"abcdefgh", g)
        r = self.e.ok(*arg)
        self.assert_replicated("f", b"abcXYfgh", r["generation"])
        g = r["generation"]
        code, _ = self.e.run(*self.write_args("f", 8, b"!"), env={"OKDISK_CRASH": "after_commit_store:1"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("in_doubt", *arg)
        self.assertTrue(self.e.ok("repair", d)["resolved_in_doubt"])
        self.assert_replicated("f", b"abcXYfgh!", g + 1)
        self.e.put(d, "replacement", b"different", expect=True)
        g = self.gen(d)
        code, _ = self.e.run("move", d, "f", "replacement", env={"OKDISK_CRASH": "after_commit_store:1"})
        self.assertEqual(code, CRASH_EXIT)
        self.e.err("in_doubt", *self.resize_args("replacement", 0))
        self.assertTrue(self.e.ok("repair", d)["resolved_in_doubt"])
        self.assertEqual(self.gen(d), g + 1)
        self.assertEqual(self.e.get(d, "f")[1]["error"], "not_found")
        self.assert_replicated("replacement", b"abcXYfgh!", g + 1)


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
            ALTER TABLE entries DROP COLUMN attrs;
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
        self.assertEqual(con.execute("SELECT value FROM meta WHERE key='schema_version'").fetchone()[0], "3")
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
