#!/usr/bin/env python3
"""Deterministic process-crash and restart/recovery tests for the real C core and the daemon.

Run from the repository root (see linux/testing/CRASH.md for the full procedure):

    make -f linux/core.mk core
    OKDISK_CLI=build/okdiskctl python3 -I linux/tests/durability_crash_test.py -v

Knobs (environment):
    OKDISK_CLI            okdiskctl under test (default build/okdiskctl)
    OKDCS_STRIDE=n        sweep every n-th syscall boundary instead of all (default 1 = exhaustive)
    OKDCS_SEED=n          seed of the acknowledged-history test (default 20261206)
    OKDCS_HISTORY_STEPS=n steps of the acknowledged-history test (default 40)
    OKDCS_REPORT=path     write a JSON report (every exercised point, its label and outcome)

How crashes are produced (no production code is modified):
  * named phase failpoints already in the core: OKDISK_CRASH=point[:n] (_exit(86));
  * a real SIGKILL at the k-th durability boundary (fsync, fdatasync, link*, rename*, unlink*,
    mkdir*, ftruncate, write/pwrite to regular files - including libsqlite3's own journal and
    database I/O) by the test-only LD_PRELOAD shim linux/tests/durability_crash_shim.c, either
    *before* the call executes or *after* it returned;
  * an external SIGKILL of the okdiskctl process, of the daemon only, or of the daemon's whole
    process group while the child is parked at a chosen boundary (pause / hold handshake).

Every sweep first calibrates the operation on an identical throw-away lab, then replays it once
per (k, before|after) on a fresh lab, checks that the process really died by SIGKILL at exactly
the calibrated boundary (the trace prefix must match), and then checks with *fresh processes* and an
*independent* reader of the store files (commit chain hashes, objects, tombstones, assignment)
that: nothing acknowledged is lost or mixed, an outcome is either the old or the new version,
writes fail closed while anything is undecided, a durable decision is never rolled back, and a
retry with the same idempotency key yields exactly one generation. Violations are collected per
point and reported together; any violation fails the run (nonzero exit, no expected failures).

Only disposable directories below the system temp dir are used. No root, no mounts.
"""
import hashlib
import http.client
import json
import os
import random
import re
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
import traceback
import unittest

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
CLI = os.path.abspath(os.environ.get("OKDISK_CLI") or os.path.join(ROOT, "build", "okdiskctl"))
SHIM_SRC = os.path.join(HERE, "durability_crash_shim.c")
DAEMON = os.path.abspath(os.environ.get("OKDISK_DAEMON", os.path.join(ROOT, "build", "okdiskd")))
STRIDE = max(1, int(os.environ.get("OKDCS_STRIDE", "1")))
SEED = int(os.environ.get("OKDCS_SEED", "20261206"))
HISTORY_STEPS = int(os.environ.get("OKDCS_HISTORY_STEPS", "40"))
REPORT_PATH = os.environ.get("OKDCS_REPORT")
CRASH_EXIT = 86
KILLED = -signal.SIGKILL
TMP_BASE = os.path.realpath(tempfile.gettempdir())

REPORT = {"cli": CLI, "stride": STRIDE, "seed": SEED, "history_steps": HISTORY_STEPS, "tests": {}}
SHIM = None
_SHIM_DIR = None


def sha(b):
    return hashlib.sha256(b).hexdigest()


def setUpModule():
    global SHIM, _SHIM_DIR
    if not os.access(CLI, os.X_OK):
        raise RuntimeError("okdiskctl not found at %s (make -f linux/core.mk core)" % CLI)
    _SHIM_DIR = tempfile.mkdtemp(prefix="okdisk-crash-shim-")
    SHIM = os.path.join(_SHIM_DIR, "durability_crash_shim.so")
    cc = os.environ.get("CC", "cc")
    subprocess.run([cc, "-shared", "-fPIC", "-O1", "-Wall", "-Wextra", "-o", SHIM, SHIM_SRC, "-ldl"], check=True)


def tearDownModule():
    if _SHIM_DIR:
        shutil.rmtree(_SHIM_DIR, ignore_errors=True)
    if REPORT_PATH:
        with open(REPORT_PATH, "w") as f:
            json.dump(REPORT, f, indent=1, sort_keys=True)


def tree_snapshot(root):
    snap = {}
    for dirpath, dirnames, filenames in os.walk(root):
        for name in dirnames + filenames:
            p = os.path.join(dirpath, name)
            st = os.lstat(p)
            digest = None
            if stat.S_ISREG(st.st_mode):
                with open(p, "rb") as f:
                    digest = sha(f.read())
            snap[os.path.relpath(p, root)] = (stat.S_IFMT(st.st_mode), st.st_size if digest else 0, digest)
    return snap


# ----------------------------------------------------------------------------------------------
# lab: one disposable catalog + stores, fresh okdiskctl process per command
# ----------------------------------------------------------------------------------------------

class Res:
    def __init__(self, rc, doc, out, err):
        self.rc, self.doc, self.out, self.err = rc, doc, out, err

    @property
    def error(self):
        return (self.doc or {}).get("error") if self.rc != 0 else None

    def __repr__(self):
        return "Res(rc=%r, doc=%s, err=%r)" % (self.rc, json.dumps(self.doc)[:600] if self.doc else None,
                                               self.err[-300:])


class Lab:
    def __init__(self, nstores=4):
        self.root = tempfile.mkdtemp(prefix="okdisk-crash-")
        real = os.path.realpath(self.root)
        if not real.startswith(TMP_BASE + os.sep):
            raise RuntimeError("refusing a lab outside the temp dir: %s" % real)
        self.state = os.path.join(self.root, "state")
        self.paths = []
        for i in range(nstores):
            p = os.path.join(self.root, "s%d" % i)
            os.mkdir(p)
            self.paths.append(p)
        for sub in ("in", "out", "logs"):
            os.mkdir(os.path.join(self.root, sub))
        self.ids = {}       # store id -> path
        self.alias = {}     # path -> stable alias used to compare traces between labs
        self.seq = 0

    def cleanup(self):
        for dirpath, dirnames, filenames in os.walk(self.root):
            for n in dirnames + filenames:
                try:
                    os.chmod(os.path.join(dirpath, n), 0o700, follow_symlinks=False)
                except (OSError, NotImplementedError):
                    pass
        shutil.rmtree(self.root, ignore_errors=True)

    def nseq(self):
        self.seq += 1
        return self.seq

    def base_env(self):
        e = {k: v for k, v in os.environ.items()
             if not k.startswith("OKDISK_") and not k.startswith("OKDCS_") and k != "LD_PRELOAD"}
        e["OKDISK_LOCK_TIMEOUT_MS"] = "5000"
        return e

    def run(self, *args, state=None, env=None, timeout=120):
        e = self.base_env()
        if env:
            e.update(env)
        argv = [CLI]
        st = self.state if state is None else state
        if st:
            argv += ["--state", st]
        argv += [str(a) for a in args]
        p = subprocess.run(argv, capture_output=True, timeout=timeout, env=e)
        out = p.stdout.decode("utf-8", "replace")
        lines = [l for l in out.splitlines() if l.strip()]
        doc = None
        if len(lines) == 1:
            try:
                doc = json.loads(lines[0])
            except ValueError:
                doc = None
        return Res(p.returncode, doc, out, p.stderr.decode("utf-8", "replace"))

    def ok(self, *args, **kw):
        r = self.run(*args, **kw)
        if r.rc != 0 or not r.doc or r.doc.get("ok") is not True:
            raise AssertionError("expected success: %s -> %r" % (args, r))
        return r.doc

    def infile(self, data):
        p = os.path.join(self.root, "in", "f%d" % self.nseq())
        with open(p, "wb") as f:
            f.write(data)
        return p

    def register(self, idx, alias=None):
        doc = self.ok("register", self.paths[idx])
        self.ids[doc["id"]] = self.paths[idx]
        if alias:
            self.alias[self.paths[idx]] = alias
        return doc["id"]

    def get(self, did, path, state=None, env=None):
        out = os.path.join(self.root, "out", "o%d" % self.nseq())
        r = self.run("get", did, path, out, state=state, env=env)
        data = None
        if r.rc == 0 and os.path.exists(out):
            with open(out, "rb") as f:
                data = f.read()
            os.unlink(out)
        return r, data

    def status_dir(self, did, state=None):
        r = self.run("status", state=state)
        if r.rc != 0 or not r.doc:
            return r, None
        for d in r.doc.get("dirs", []):
            if d["id"] == did:
                return r, d
        return r, None

    def stores_snapshot(self):
        return {p: tree_snapshot(p) for p in self.paths if os.path.isdir(p)}

    # -- shim-driven runs --
    def shim_env(self, log, k=None, when=None, extra=None):
        e = {"LD_PRELOAD": SHIM, "OKDCS_LOG": log}
        if k is not None:
            e["OKDCS_AT"] = str(k)
            e["OKDCS_WHEN"] = when
        if extra:
            e.update(extra)
        return e

    def read_trace(self, log):
        if not os.path.exists(log):
            return []
        with open(log, "r", errors="replace") as f:
            return [self.normalize(line.rstrip("\n").split(" ", 1)[1]) for line in f if line.strip()]

    def trace(self, args, state=None):
        log = os.path.join(self.root, "logs", "trace%d" % self.nseq())
        r = self.run(*args, state=state, env=self.shim_env(log))
        return r, self.read_trace(log)

    def crash(self, args, k, when, state=None):
        log = os.path.join(self.root, "logs", "crash%d" % self.nseq())
        r = self.run(*args, state=state, env=self.shim_env(log, k, when))
        return r, self.read_trace(log)

    def normalize(self, s):
        for p in sorted(self.alias, key=len, reverse=True):
            s = s.replace(p, "<" + self.alias[p] + ">")
        s = s.replace(self.root, "<ROOT>")
        s = re.sub(r"okdisk-\d+-[0-9a-f]+\.db", "okdisk-<time>-<rand>.db", s)
        s = re.sub(r"[0-9a-f]{64}", "<sha>", s)
        s = re.sub(r"[0-9a-f]{32}", "<id>", s)
        return s


# ----------------------------------------------------------------------------------------------
# independent oracle: reads store files directly, never through okdiskctl
# ----------------------------------------------------------------------------------------------

COMMIT_NAME = re.compile(r"^(\d{20})\.json$")


def read_chain(store_path, did):
    """Returns (records, problems). Each record: dict(json) + raw + hash. Verifies naming,
    contiguity from generation 1, parent hash links, dir id and single-line canonical form."""
    cdir = os.path.join(store_path, "dirs", did, "commits")
    recs, problems = [], []
    if not os.path.isdir(cdir):
        return recs, problems
    names = sorted(os.listdir(cdir))
    gens = []
    for n in names:
        m = COMMIT_NAME.match(n)
        if not m:
            problems.append("stray entry in commits/: %s" % n)
            continue
        gens.append(int(m.group(1)))
    if gens != list(range(1, len(gens) + 1)):
        problems.append("non-contiguous generations %s" % gens[:20])
    prev = None
    for g in sorted(gens):
        with open(os.path.join(cdir, "%020d.json" % g), "rb") as f:
            raw = f.read()
        try:
            if not raw.endswith(b"\n") or raw.count(b"\n") != 1:
                raise ValueError("not a single line")
            rec = json.loads(raw)
        except ValueError as exc:
            problems.append("generation %d unparsable (%s): %r" % (g, exc, raw[:80]))
            break
        rec["raw"], rec["hash"] = raw, sha(raw)
        if rec.get("generation") != g or rec.get("dir_id") != did:
            problems.append("generation %d: record names generation %r dir %r" % (g, rec.get("generation"),
                                                                                  rec.get("dir_id")))
        want_parent = "" if prev is None else prev["hash"]
        if rec.get("parent") != want_parent:
            problems.append("generation %d: parent hash does not link" % g)
        if len(rec.get("stores", [])) != rec.get("replicas"):
            problems.append("generation %d: len(stores) != replicas" % g)
        recs.append(rec)
        prev = rec
    return recs, problems


def rop(r):
    """The mutation a record stands for: v2 `delete` writes a bin record (op "trash") whose effect on
    the live file set is the tombstone of v1 "delete" (the payload is kept for trash-restore)."""
    return "delete" if r["op"] == "trash" else r["op"]


def fold(chain):
    files, keys = {}, {}
    stores, epoch = [], 0
    for r in chain:
        stores, epoch = r["stores"], r["epoch"]
        if r["op"] == "put":
            files[r["path"]] = dict(object=r["object"], size=r["size"], gen=r["generation"], deleted=False)
        elif rop(r) == "delete":
            files[r["path"]] = dict(object="", size=0, gen=r["generation"], deleted=True)
        elif r["op"] in ("folder_rename", "trash_folder", "trash_subtree"):
            # schema v2 tree records: every live file below the folder moves (or goes to the bin)
            # in this one generation; the old paths become tombstones
            pre = r["path"] + "/"
            moved = [(p, e) for p, e in files.items() if p.startswith(pre) and not e["deleted"]]
            for p, e in moved:
                files[p] = dict(object="", size=0, gen=r["generation"], deleted=True)
            if r["op"] == "folder_rename":
                for p, e in moved:
                    files[r["new_path"] + p[len(r["path"]):]] = dict(object=e["object"], size=e["size"],
                                                                     gen=r["generation"], deleted=False)
        if r.get("idempotency_key"):
            keys.setdefault(r["idempotency_key"], []).append(r["generation"])
    return dict(files=files, stores=stores, epoch=epoch, keys=keys)


def object_verified(store_path, digest, size):
    p = os.path.join(store_path, "objects", digest[:2], digest)
    try:
        with open(p, "rb") as f:
            data = f.read()
    except OSError:
        return False
    return len(data) == size and sha(data) == digest


def store_marker_id(path):
    try:
        with open(os.path.join(path, "okdisk-store.json")) as f:
            return json.load(f)["store_id"]
    except (OSError, ValueError, KeyError):
        return None


# ----------------------------------------------------------------------------------------------
# acknowledged model + violation collector
# ----------------------------------------------------------------------------------------------

class DirModel:
    def __init__(self, did, name, stores):
        self.id, self.name = did, name
        self.stores = list(stores)  # expected assignment (positional)
        self.epoch = 1
        self.gen = 1
        self.files = {}             # path -> bytes, or None once deleted (tombstone expected)
        self.history = []           # acknowledged (generation, op, path, sha|None)

    def ack(self, gen, op, path, data):
        self.gen = gen
        self.files[path] = data
        self.history.append((gen, op, path, sha(data) if data is not None else None))

    def tree_image(self, op):
        """The acknowledged live files after tree op dict(kind='folder_rename'|'trash_subtree', path, new)."""
        pre = op["path"] + "/"
        out = {}
        for p, v in self.files.items():
            if v is None:
                continue
            if p.startswith(pre):
                if op["kind"] == "folder_rename":
                    out[op["new"] + p[len(op["path"]):]] = v
            else:
                out[p] = v
        return out

    def ack_tree(self, gen, op):
        after = self.tree_image(op)
        for p in list(self.files):
            if p not in after:
                self.files[p] = None
        self.files.update(after)
        self.gen = gen
        self.history.append((gen, op["kind"], op["path"], None))


class Checker:
    def __init__(self, point):
        self.point = point
        self.v = []
        self.notes = []

    def expect(self, cond, code, detail=""):
        if not cond:
            self.v.append(dict(point=self.point, code=code, detail=str(detail)[:900]))
        return cond

    def codes(self):
        return sorted({x["code"] for x in self.v})


def summarize(violations, limit=60):
    by = {}
    for v in violations:
        by.setdefault(v["code"], []).append(v)
    lines = ["%d violation(s) in %d class(es):" % (len(violations), len(by))]
    for code, vs in sorted(by.items(), key=lambda kv: -len(kv[1])):
        pts = sorted({v["point"] for v in vs})
        lines.append("  [%s] x%d at %d point(s): %s" % (code, len(vs), len(pts), ", ".join(pts[:12]) +
                                                       (" ..." if len(pts) > 12 else "")))
        d = vs[0]["detail"]
        lines.append("      e.g. %s" % (d[-500:] if code == "exception" else d[:400]))
    return "\n".join(lines[:limit])


# ----------------------------------------------------------------------------------------------
# shared checks
# ----------------------------------------------------------------------------------------------

def check_read(lab, ck, did, path, expected, code, state=None):
    r, data = lab.get(did, path, state=state)
    if expected is None:
        return ck.expect(r.rc == 3 and r.error == "not_found", code,
                         "%s: expected not_found, got %r data=%r" % (path, r, (data or b"")[:40]))
    return ck.expect(r.rc == 0 and data == expected and (r.doc or {}).get("sha256") == sha(expected), code,
                     "%s: expected %d bytes sha %s, got %r len=%s" % (path, len(expected), sha(expected)[:12], r,
                                                                    None if data is None else len(data)))


def verify_all(lab, ck, models, state=None, check_health=True, tag="final"):
    """Everything acknowledged is present, exact, replicated on every assigned store, and the
    live index agrees with an independent fold of the on-store history."""
    st = lab.run("status", state=state)
    if not ck.expect(st.rc == 0 and st.doc, tag + ":status_failed", st):
        return
    dirs = {d["id"]: d for d in st.doc["dirs"]}
    for m in models:
        d = dirs.get(m.id)
        if not ck.expect(d is not None, tag + ":dir_missing", m.name):
            continue
        ck.expect(d["state"] == "ok" and d["writable"], tag + ":dir_not_ok", d)
        ck.expect(d["stores"] == m.stores, tag + ":assignment_mismatch", "status %s model %s" % (d["stores"], m.stores))
        ck.expect(d["generation"] == m.gen and d["epoch"] == m.epoch, tag + ":generation_mismatch",
                  "status gen %s epoch %s, model gen %s epoch %s" % (d["generation"], d["epoch"], m.gen, m.epoch))
        chains = {}
        for sid in d["stores"]:
            p = lab.ids.get(sid)
            if not ck.expect(p and os.path.isdir(p), tag + ":assigned_store_missing", sid):
                continue
            recs, probs = read_chain(p, m.id)
            ck.expect(not probs, tag + ":store_chain_invalid", "%s: %s" % (sid, probs))
            chains[sid] = recs
        if not chains:
            continue
        ref = next(iter(chains.values()))
        for sid, recs in chains.items():
            ck.expect([r["raw"] for r in recs] == [r["raw"] for r in ref], tag + ":replicas_differ",
                      "%s has %d records, other %d" % (sid, len(recs), len(ref)))
        ck.expect(len(ref) == d["generation"], tag + ":store_head_mismatch",
                  "stores hold %d generations, index %d" % (len(ref), d["generation"]))
        f = fold(ref)
        ck.expect(f["stores"] == d["stores"] and f["epoch"] == d["epoch"], tag + ":chain_assignment_mismatch",
                  "chain %s/%s status %s/%s" % (f["stores"], f["epoch"], d["stores"], d["epoch"]))
        live = {p: e for p, e in f["files"].items() if not e["deleted"]}
        want = {p: v for p, v in m.files.items() if v is not None}
        ck.expect(set(live) == set(want), tag + ":live_set_mismatch",
                  "chain %s model %s" % (sorted(live), sorted(want)))
        for p, v in want.items():
            e = live.get(p)
            ck.expect(e is not None and e["object"] == sha(v) and e["size"] == len(v), tag + ":chain_entry_mismatch", p)
            for sid in d["stores"]:
                sp = lab.ids.get(sid)
                if sp:
                    ck.expect(object_verified(sp, sha(v), len(v)), tag + ":object_missing_or_corrupt",
                              "%s on %s" % (p, sid))
        for p, v in m.files.items():
            if v is None:
                e = f["files"].get(p)
                ck.expect(e is not None and e["deleted"], tag + ":tombstone_missing", p)
        # history: every acknowledged mutation is at its acknowledged generation; nothing else wrote
        acked = {g: (op, p, h) for g, op, p, h in m.history}
        for g, (op, p, h) in acked.items():
            r = ref[g - 1] if g <= len(ref) else None
            ok = r is not None and rop(r) == op and r["path"] == p and (op != "put" or r["object"] == h)
            ck.expect(ok, tag + ":acknowledged_history_lost", "gen %d %s %s" % (g, op, p))
        for r in ref:
            if rop(r) in ("put", "delete"):
                ck.expect(r["generation"] in acked, tag + ":unacknowledged_generation",
                          "gen %d %s %s" % (r["generation"], r["op"], r["path"]))
        for key, gens in f["keys"].items():
            ck.expect(len(gens) == 1, tag + ":idempotency_key_duplicated", "%s at %s" % (key, gens))
        # fresh-process reads and list
        ls = lab.run("list", m.id, state=state)
        if ck.expect(ls.rc == 0, tag + ":list_failed", ls):
            got = {x["path"]: (x["sha256"], x["size"]) for x in ls.doc["files"]}
            ck.expect(got == {p: (sha(v), len(v)) for p, v in want.items()}, tag + ":list_mismatch",
                      "%s vs %s" % (sorted(got), sorted(want)))
        for p, v in m.files.items():
            check_read(lab, ck, m.id, p, v, tag + ":read_mismatch", state=state)
    if check_health:
        ch = lab.run("check", state=state)
        ck.expect(ch.rc == 0 and ch.doc and ch.doc.get("healthy") is True, tag + ":check_unhealthy", ch)
    leftovers = [n for n in os.listdir(os.path.join(lab.root, "out"))]
    ck.expect(not leftovers, tag + ":get_output_leftovers", leftovers)


def setup_basic(lab):
    """Deterministic lab: R=2 directory on s0,s1 (spares s2,s3), with history incl. a tombstone."""
    a = lab.register(0)
    b = lab.register(1)
    doc = lab.ok("mkdir", "docs", 2)
    m = DirModel(doc["id"], "docs", doc["stores"])
    for i, sid in enumerate(m.stores):
        lab.alias[lab.ids[sid]] = "A%d" % i
    lab.register(2, "X0")
    lab.register(3, "X1")
    lab.alias[lab.state] = "STATE"
    for path, data, key in (("a.txt", b"alpha v1\n", "ka1"), ("b.bin", bytes(range(256)) * 40, "kb"),
                            ("a.txt", b"alpha v2 (overwrite)\n", "ka2"), ("gone", b"to be deleted", "kg")):
        r = lab.ok("put", m.id, path, lab.infile(data), key)
        m.ack(r["generation"], "put", path, data)
    r = lab.ok("delete", m.id, "gone")
    m.ack(r["generation"], "delete", "gone", None)
    return dict(model=m, spares=[s for s in lab.ids if s not in m.stores])


# ----------------------------------------------------------------------------------------------
# recovery probes (one interrupted operation; then recover, retry, verify)
# ----------------------------------------------------------------------------------------------

JOURNAL_COMMIT = "unlink <STATE>/okdisk.db-journal"


def completed_db_commits(labels, k, when):
    """Catalog transactions durably committed before the kill (journal_mode=DELETE commits when
    the rollback journal is deleted). 'before' kills at k completed events 1..k-1."""
    done = labels[:k] if when == "after" else labels[:k - 1]
    return sum(1 for l in done if l == JOURNAL_COMMIT)


def readonly_probe(lab, ck, state=None):
    """Fresh read-only process right after the crash. Returns status doc or None."""
    st = lab.run("status", state=state)
    if st.rc == 0 and st.doc:
        return st.doc
    hot = os.path.exists(os.path.join(state or lab.state, "okdisk.db-journal"))
    ck.expect(False, "readonly_refused_after_crash" + ("(hot_journal)" if hot else ""),
              "status -> rc %s %s" % (st.rc, (st.doc or {}).get("error")) + (" [hot journal present]" if hot else ""))
    return None


def probe_mutation(lab, ck, models, m, op, decided=None):
    """op: dict(kind='put'|'delete', path, data, key). The op was interrupted. `decided` is what the
    injection point proves about the commit decision (True / False / None = unknown, e.g. random
    history steps). Returns outcome."""
    G = m.gen
    path = op["path"]
    old = m.files.get(path)
    new = op["data"] if op["kind"] == "put" else None
    # 1. independent view of the stores
    heads, g1 = {}, {}
    for sid in m.stores:
        recs, probs = read_chain(lab.ids[sid], m.id)
        ck.expect(not probs, "store_chain_invalid", "%s: %s" % (sid, probs))
        heads[sid] = len(recs)
        if len(recs) == G + 1:
            g1[sid] = recs[G]
    ck.expect(all(h in (G, G + 1) for h in heads.values()), "unexpected_store_head", heads)
    evidence = bool(g1)
    if evidence:
        raws = {r["raw"] for r in g1.values()}
        ck.expect(len(raws) == 1, "divergent_inflight_record", g1.keys())
        r = next(iter(g1.values()))
        ck.expect(rop(r) == op["kind"] and r["path"] == path and
                  (new is None or r["object"] == sha(new)) and r.get("idempotency_key", "") == (op.get("key") or ""),
                  "foreign_inflight_record", r["raw"][:200])
    # 2. fresh read-only processes
    sdoc = readonly_probe(lab, ck)
    state0 = None
    if sdoc:
        d = {x["id"]: x for x in sdoc["dirs"]}.get(m.id)
        if ck.expect(d is not None, "dir_vanished", m.id):
            state0 = d["state"]
            ck.expect(state0 in ("ok", "in_doubt"), "unexpected_state", d)
            if state0 == "ok":
                ck.expect(d["generation"] in (G, G + 1), "unexpected_generation", d)
                if d["generation"] == G:
                    ck.expect(not evidence, "decision_lost", "stores hold G+1 but index is ok at G")
                else:
                    ck.expect(all(h == G + 1 for h in heads.values()), "acknowledgeable_without_full_replication",
                              heads)
            pf = lab.run("preflight", m.id)
            if state0 == "in_doubt":
                ck.expect(pf.error == "in_doubt", "write_not_fenced_preflight", pf)
                snap = lab.stores_snapshot()
                w = lab.run("put", m.id, "probe-unrelated", lab.infile(b"must not land"))
                ck.expect(w.error == "in_doubt", "write_not_fenced", w)
                ck.expect(lab.stores_snapshot() == snap, "refused_write_changed_stores")
            else:
                ck.expect(pf.rc == 0, "wedged_after_crash", pf)
            # acknowledged state readable, exact; the in-flight path is old or new, never mixed
            for p, v in m.files.items():
                if p != path:
                    check_read(lab, ck, m.id, p, v, "acknowledged_read_wrong")
            r, data = lab.get(m.id, path)
            seen = data if r.rc == 0 else (None if r.error == "not_found" else "ERR:%s" % r.error)
            ck.expect(seen in (old, new), "inflight_read_mixed", "%r" % (seen if not isinstance(seen, bytes)
                                                                           else seen[:40]))
            if state0 == "ok":
                expect_now = new if d["generation"] == G + 1 else old
                ck.expect(seen == expect_now, "inflight_read_disagrees_with_index", seen)
    # 3. recovery: roll forward whatever was decided (never back)
    if state0 != "ok":
        rep = lab.run("repair", m.id)
        ck.expect(rep.rc == 0, "repair_failed", rep)
        if state0 == "in_doubt" and rep.rc == 0:
            ck.expect(rep.doc.get("resolved_in_doubt") is True, "in_doubt_not_resolved", rep)
    st, d = lab.status_dir(m.id)
    if not ck.expect(d is not None and d["state"] == "ok", "not_ok_after_recovery", st):
        return "unrecovered"
    applied = d["generation"] == G + 1
    ck.expect(d["generation"] in (G, G + 1), "unexpected_generation_after_recovery", d)
    if evidence:
        ck.expect(applied, "decision_rolled_back", "a store held G+1 but recovery ended at G")
    if state0 == "in_doubt":
        ck.expect(applied, "decision_rolled_back", "in_doubt resolved to G")
    if decided is True:
        ck.expect(applied, "decision_rolled_back", "the kill point is after the durable decision, recovery ended at G")
    elif decided is False:
        ck.expect(not applied and not evidence, "undecided_operation_applied",
                  "the kill point is before the decision, yet G+1 exists")
    outcome = ("not_applied" if not applied else
               "committed" if state0 == "ok" else
               "rolled_forward" if state0 == "in_doubt" else "applied_after_readonly_refusal")
    # 4. retry exactly as a client would after a lost acknowledgement
    if op["kind"] == "put":
        r = lab.run("put", m.id, path, lab.infile(new), *([op["key"]] if op.get("key") else []))
        if ck.expect(r.rc == 0, "retry_failed", r):
            ck.expect(r.doc["generation"] == G + 1, "retry_duplicate_or_wrong_generation", r)
            if op.get("key"):
                ck.expect(r.doc["replayed"] == applied, "retry_replay_mismatch", "applied=%s %r" % (applied, r))
    else:
        r = lab.run("delete", m.id, path)
        if applied:
            ck.expect(r.error == "not_found", "delete_retry_after_apply", r)
        else:
            ck.expect(r.rc == 0 and r.doc["generation"] == G + 1, "retry_failed", r)
    m.ack(G + 1, op["kind"], path, new)
    verify_all(lab, ck, models)
    return outcome


def setup_tree(lab):
    """setup_basic plus a folder with a nested subfolder (schema v2 tree operations)."""
    ctx = setup_basic(lab)
    m = ctx["model"]
    for path, data in (("f/x.txt", b"folder file x\n"), ("f/sub/y.bin", bytes(range(200)) * 7)):
        r = lab.ok("put", m.id, path, lab.infile(data))
        m.ack(r["generation"], "put", path, data)
    return ctx


def tree_args(m, op):
    if op["kind"] == "folder_rename":
        return ["folder-rename", m.id, op["path"], op["new"]]
    return ["folder-delete", m.id, op["path"]]


def probe_tree(lab, ck, m, op, decided=None):
    """A folder rename / folder delete (one commit moving several files) was interrupted. Besides
    everything probe_mutation checks, the directory must show either the complete old tree or the
    complete new tree, never a part of the move."""
    G = m.gen
    before = {p: v for p, v in m.files.items() if v is not None}
    after = m.tree_image(op)
    heads, g1 = {}, {}
    for sid in m.stores:
        recs, probs = read_chain(lab.ids[sid], m.id)
        ck.expect(not probs, "store_chain_invalid", "%s: %s" % (sid, probs))
        heads[sid] = len(recs)
        if len(recs) == G + 1:
            g1[sid] = recs[G]
    ck.expect(all(h in (G, G + 1) for h in heads.values()), "unexpected_store_head", heads)
    evidence = bool(g1)
    if evidence:
        ck.expect(len({r["raw"] for r in g1.values()}) == 1, "divergent_inflight_record", g1.keys())
        r = next(iter(g1.values()))
        ck.expect(r["op"] == op["kind"] and r["path"] == op["path"] and r.get("new_path") == op.get("new"),
                  "foreign_inflight_record", r["raw"][:200])

    def image():
        ls = lab.run("list", m.id)
        if not ck.expect(ls.rc == 0, "list_failed", ls):
            return None
        return {x["path"]: x["sha256"] for x in ls.doc["files"]}

    want_before = {p: sha(v) for p, v in before.items()}
    want_after = {p: sha(v) for p, v in after.items()}
    sdoc = readonly_probe(lab, ck)
    state0 = None
    if sdoc:
        d = {x["id"]: x for x in sdoc["dirs"]}.get(m.id)
        if ck.expect(d is not None, "dir_vanished", m.id):
            state0 = d["state"]
            ck.expect(state0 in ("ok", "in_doubt"), "unexpected_state", d)
            img = image()
            ck.expect(img in (want_before, want_after), "tree_partially_applied", img)
            if state0 == "ok":
                ck.expect(d["generation"] in (G, G + 1), "unexpected_generation", d)
                if d["generation"] == G:
                    ck.expect(not evidence, "decision_lost", "stores hold G+1 but index is ok at G")
                    ck.expect(img == want_before, "tree_disagrees_with_index", img)
                else:
                    ck.expect(all(h == G + 1 for h in heads.values()), "acknowledgeable_without_full_replication",
                              heads)
                    ck.expect(img == want_after, "tree_disagrees_with_index", img)
            else:
                snap = lab.stores_snapshot()
                w = lab.run("folder-create", m.id, "probe-unrelated")
                ck.expect(w.error == "in_doubt", "write_not_fenced", w)
                ck.expect(lab.stores_snapshot() == snap, "refused_write_changed_stores")
    if state0 != "ok":
        rep = lab.run("repair", m.id)
        ck.expect(rep.rc == 0, "repair_failed", rep)
        if state0 == "in_doubt" and rep.rc == 0:
            ck.expect(rep.doc.get("resolved_in_doubt") is True, "in_doubt_not_resolved", rep)
    st, d = lab.status_dir(m.id)
    if not ck.expect(d is not None and d["state"] == "ok", "not_ok_after_recovery", st):
        return "unrecovered"
    applied = d["generation"] == G + 1
    ck.expect(d["generation"] in (G, G + 1), "unexpected_generation_after_recovery", d)
    ck.expect(image() == (want_after if applied else want_before), "tree_after_recovery_mixed")
    if evidence or state0 == "in_doubt":
        ck.expect(applied, "decision_rolled_back", "G+1 was decided but recovery ended at G")
    if decided is True:
        ck.expect(applied, "decision_rolled_back", "the kill point is after the durable decision, recovery ended at G")
    elif decided is False:
        ck.expect(not applied and not evidence, "undecided_operation_applied",
                  "the kill point is before the decision, yet G+1 exists")
    outcome = ("not_applied" if not applied else "committed" if state0 == "ok" else "rolled_forward")
    # retry as a client whose acknowledgement was lost: the source is gone once applied
    r = lab.run(*tree_args(m, op))
    if applied:
        ck.expect(r.error == "not_found", "tree_retry_after_apply", r)
    else:
        ck.expect(r.rc == 0 and r.doc["generation"] == G + 1, "retry_failed", r)
    m.ack_tree(G + 1, op)
    verify_all(lab, ck, [m])
    if op["kind"] == "trash_subtree":
        # the bin keeps the payload: one item restores the whole folder exactly
        items = lab.run("trash-list")
        its = [i for i in (items.doc or {}).get("items", []) if i["path"] == op["path"]]
        if ck.expect(items.rc == 0 and len(its) == 1, "bin_item_missing", items):
            rr = lab.run("trash-restore", its[0]["id"])
            ck.expect(rr.rc == 0, "restore_failed", rr)
            ck.expect(image() == want_before, "restore_mismatch")
    return outcome


def probe_rebalance(lab, ck, models, m, old, new, spare, redirect, decided_known=None):
    G = m.gen
    old_pos = m.stores.index(old)
    expect_new_set = [new if s == old else s for s in m.stores]
    heads, assign = {}, {}
    for sid, p in lab.ids.items():
        recs, probs = read_chain(p, m.id)
        ck.expect(not probs, "store_chain_invalid", "%s: %s" % (sid, probs))
        heads[sid] = len(recs)
        if len(recs) > G:
            assign[sid] = recs[G]
    ck.expect(all(h <= G + 1 for h in heads.values()), "unexpected_store_head", heads)
    for sid, r in assign.items():
        ck.expect(r["op"] == "assign" and r["stores"] == expect_new_set and r["epoch"] == m.epoch + 1,
                  "foreign_assign_record", r["raw"][:200])
    evidence = bool(assign)
    sdoc = readonly_probe(lab, ck)
    state0 = None
    if sdoc:
        d = {x["id"]: x for x in sdoc["dirs"]}.get(m.id)
        state0 = d["state"]
        ck.expect(state0 in ("ok", "frozen", "in_doubt"), "unexpected_state", d)
        if state0 == "ok":
            ck.expect((d["stores"] == m.stores and d["generation"] == G and not evidence) or
                      (d["stores"] == expect_new_set and d["generation"] == G + 1),
                      "ok_with_inconsistent_assignment", d)
            if d["stores"] == expect_new_set:
                ck.expect(all(heads[s] == G + 1 for s in expect_new_set), "acknowledgeable_without_full_replication",
                          heads)
        else:
            pf = lab.run("preflight", m.id)
            ck.expect(pf.rc != 0, "write_not_fenced_preflight", pf)
            snap = lab.stores_snapshot()
            w = lab.run("put", m.id, "probe-unrelated", lab.infile(b"must not land"))
            ck.expect(w.rc != 0 and w.error in ("frozen", "in_doubt"), "write_not_fenced", w)
            ck.expect(lab.stores_snapshot() == snap, "refused_write_changed_stores")
        for p, v in m.files.items():
            check_read(lab, ck, m.id, p, v, "acknowledged_read_wrong")
    target = new
    if decided_known is not None:
        ck.expect(not (decided_known is False and evidence), "undecided_cutover_published", heads)
    decided = evidence or state0 == "in_doubt" or decided_known is True
    if redirect:
        r = lab.run("rebalance", m.id, old, spare)
        if decided:
            ck.expect(r.rc != 0, "decision_redirected", "cutover was decided but redirect succeeded: %r" % r)
        elif decided_known is False:
            ck.expect(r.rc == 0, "pre_cutover_redirect_refused", r)
        if not decided and r.rc == 0:
            target = spare
            ck.expect(r.doc["stores"] == [spare if s == old else s for s in m.stores], "redirect_wrong_set", r)
    final_set = [target if s == old else s for s in m.stores]
    st, d = lab.status_dir(m.id)
    if not (d and d["state"] == "ok" and d["stores"] == final_set):
        r = lab.run("rebalance", m.id, old, target)
        ck.expect(r.rc == 0, "resume_failed", r)
        if r.rc == 0:
            ck.expect(r.doc["stores"] == final_set, "resume_wrong_set", r)
    else:
        # finished enough to be ok; re-running must still converge (resume or refuse as done)
        r = lab.run("rebalance", m.id, old, target)
        ck.expect(r.rc == 0 or r.error == "invalid_argument", "rerun_after_done", r)
    st, d = lab.status_dir(m.id)
    if decided:
        ck.expect(d is not None and d["stores"] == expect_new_set, "decision_rolled_back",
                  "decided cutover to %s ended as %s" % (expect_new_set, d and d["stores"]))
    outcome = "pre_cutover" if not decided else "rolled_forward"
    if redirect and target == spare and spare != new:
        outcome = "redirected"
    if state0 == "ok" and sdoc and evidence:
        outcome = "completed_before_kill"
    m.stores, m.epoch, m.gen = final_set, m.epoch + 1, G + 1
    verify_all(lab, ck, models, tag="after_resume")
    # the replaced store is really gone from the data path: hide it, everything still reads
    hidden = lab.ids[old] + ".hidden"
    os.rename(lab.ids[old], hidden)
    try:
        for p, v in m.files.items():
            check_read(lab, ck, m.id, p, v, "read_needs_retired_store")
        data = b"written after rebalance %d" % G
        r = lab.run("put", m.id, "after-rebalance", lab.infile(data), "kafter%d" % G)
        if ck.expect(r.rc == 0, "write_after_rebalance_failed", r):
            m.ack(r.doc["generation"], "put", "after-rebalance", data)
    finally:
        os.rename(hidden, lab.ids[old])
    verify_all(lab, ck, models, tag="after_reconnect")
    return outcome


# ----------------------------------------------------------------------------------------------
# sweep driver
# ----------------------------------------------------------------------------------------------

class CrashBase(unittest.TestCase):
    maxDiff = None

    def record(self, name, data):
        REPORT["tests"][name] = data

    def run_points(self, name, points, trial, extra=None):
        """points: list of point specs; trial(spec) -> (outcome, Checker). Collect, then fail once."""
        results, violations = [], []
        t0 = time.time()
        for spec in points:
            ck = Checker(spec["id"])
            outcome = "error"
            try:
                outcome = trial(spec, ck)
            except Exception:
                ck.expect(False, "exception", traceback.format_exc()[-900:])
            results.append(dict(spec, outcome=outcome, violations=ck.codes(), notes=ck.notes))
            violations += ck.v
        counts = {}
        for r in results:
            counts[r["outcome"]] = counts.get(r["outcome"], 0) + 1
        self.record(name, dict(points=len(results), outcomes=counts, seconds=round(time.time() - t0, 1),
                               violations=len(violations), violation_classes=sorted({v["code"] for v in violations}),
                               results=results, **(extra or {})))
        sys.stderr.write("\n[%s] %d points, outcomes %s, %d violation(s)\n" % (name, len(results), counts,
                                                                            len(violations)))
        if violations:
            self.fail(summarize(violations))

    def calibrate(self, setup, make_args, state_of=None):
        lab = Lab()
        try:
            ctx = setup(lab)
            args = make_args(lab, ctx)
            r, labels = lab.trace(args, state=state_of(lab, ctx) if state_of else None)
            self.assertEqual(r.rc, 0, "calibration run failed: %r" % r)
            # determinism of the trace itself: an identical second lab must give the same labels
            lab2 = Lab()
            try:
                ctx2 = setup(lab2)
                r2, labels2 = lab2.trace(make_args(lab2, ctx2), state=state_of(lab2, ctx2) if state_of else None)
                self.assertEqual(r2.rc, 0)
                self.assertEqual(labels, labels2, "operation trace is not deterministic between identical labs")
            finally:
                lab2.cleanup()
            return labels
        finally:
            lab.cleanup()

    def shim_points(self, labels, prefix):
        ks = list(range(1, len(labels) + 1, STRIDE))
        if ks[-1] != len(labels):
            ks.append(len(labels))
        return [dict(id="%s@%d:%s" % (prefix, k, w), k=k, when=w, label=labels[k - 1])
                for k in ks for w in ("before", "after")]

    def sweep(self, name, setup, make_args, probe, state_of=None):
        labels = self.calibrate(setup, make_args, state_of)

        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup(lab)
                args = make_args(lab, ctx)
                st = state_of(lab, ctx) if state_of else None
                ctx["_db_commits"] = completed_db_commits(labels, spec["k"], spec["when"])
                r, got = lab.crash(args, spec["k"], spec["when"], state=st)
                ck.expect(r.rc == KILLED, "not_killed_at_point", r)
                ck.expect(got == labels[:spec["k"]], "trace_diverged_from_calibration",
                          "first difference at %s" % next((i + 1 for i, (a, b) in enumerate(zip(got, labels))
                                                           if a != b), min(len(got), len(labels))))
                return probe(lab, ctx, ck, spec)
            finally:
                lab.cleanup()

        self.run_points(name, self.shim_points(labels, name), trial,
                        extra=dict(calibrated_events=len(labels), labels=labels))


# ----------------------------------------------------------------------------------------------
# 1. named phase failpoints (existing OKDISK_CRASH hooks), with the same recovery oracle
# ----------------------------------------------------------------------------------------------

BEFORE_DECISION = {"after_objects", "after_prepare"}
BEFORE_CUTOVER = {"rebalance_after_freeze", "rebalance_after_stage"}


class NamedFailpointTest(CrashBase):
    def test_named_failpoints_mutations(self):
        ops = [("put_new", dict(kind="put", path="new/file.dat", data=b"N" * 5000, key="kn")),
               ("overwrite", dict(kind="put", path="a.txt", data=b"alpha v3\n", key="ka3")),
               ("delete", dict(kind="delete", path="b.bin", data=None, key=None))]
        names = ["after_objects", "after_prepare", "after_pending", "after_commit_store:1", "after_commit_store:2",
                 "before_finalize"]
        points = [dict(id="%s/%s" % (o, n), op=o, point=n) for o, _ in ops for n in names
                  if not (o == "delete" and n == "after_objects")]
        opmap = dict(ops)

        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup_basic(lab)
                m, op = ctx["model"], opmap[spec["op"]]
                args = (["put", m.id, op["path"], lab.infile(op["data"]), op["key"]] if op["kind"] == "put"
                        else ["delete", m.id, op["path"]])
                r = lab.run(*args, env={"OKDISK_CRASH": spec["point"]})
                ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                return probe_mutation(lab, ck, [m], m, op, decided=spec["point"] not in BEFORE_DECISION)
            finally:
                lab.cleanup()

        self.run_points("named_mutations", points, trial)

    def test_named_failpoints_mkdir_register(self):
        points = [dict(id="mkdir/" + p, point=p) for p in ("after_pending", "after_commit_store:1",
                                                            "after_commit_store:2", "before_finalize")]
        points.append(dict(id="register/register_after_marker", point="register_after_marker"))

        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup_basic(lab)
                m = ctx["model"]
                if spec["id"].startswith("register"):
                    extra = os.path.join(lab.root, "s-extra")
                    os.mkdir(extra)
                    r = lab.run("register", extra, env={"OKDISK_CRASH": spec["point"]})
                    ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                    r = lab.run("register", extra)
                    ck.expect(r.rc == 0 and r.doc.get("adopted") is True, "register_not_adopted", r)
                    verify_all(lab, ck, [m])
                    return "adopted" if r.rc == 0 else "failed"
                r = lab.run("mkdir", "second", 2, env={"OKDISK_CRASH": spec["point"]})
                ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                return probe_mkdir(lab, ck, m, decided=spec["point"] not in BEFORE_DECISION)
            finally:
                lab.cleanup()

        self.run_points("named_mkdir_register", points, trial)

    def test_named_failpoints_rebalance(self):
        names = ["rebalance_after_freeze", "rebalance_after_stage", "rebalance_after_decision",
                 "rebalance_after_old_record", "after_commit_store:1", "after_commit_store:2",
                 "before_finalize", "rebalance_after_publish"]
        points = [dict(id="%s/%s" % (mode, n), point=n, redirect=(mode == "redirect"))
                  for mode in ("resume", "redirect") for n in names]

        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup_basic(lab)
                m = ctx["model"]
                old, new, spare = m.stores[0], ctx["spares"][0], ctx["spares"][1]
                r = lab.run("rebalance", m.id, old, new, env={"OKDISK_CRASH": spec["point"]})
                ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                return probe_rebalance(lab, ck, [m], m, old, new, spare, spec["redirect"],
                                       decided_known=spec["point"] not in BEFORE_CUTOVER)
            finally:
                lab.cleanup()

        self.run_points("named_rebalance", points, trial)

    def test_named_failpoint_cleanup_apply(self):
        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup_basic(lab)
                m = ctx["model"]
                # garbage: an overwritten object and an undecided payload
                r = lab.run("put", m.id, "x", lab.infile(b"never decided"), "kx", env={"OKDISK_CRASH": "after_prepare"})
                ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                plan = lab.ok("cleanup-plan")
                ck.notes.append("plan items %d" % len(plan["items"]))
                r = lab.run("cleanup-apply", plan["plan_id"], env={"OKDISK_CRASH": spec["point"]})
                ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                verify_all(lab, ck, [m], tag="after_crash")
                r = lab.run("cleanup-apply", plan["plan_id"])
                if r.rc != 0:
                    plan = lab.ok("cleanup-plan")
                    r = lab.run("cleanup-apply", plan["plan_id"])
                ck.expect(r.rc == 0, "cleanup_retry_failed", r)
                verify_all(lab, ck, [m])
                return "ok"
            finally:
                lab.cleanup()

        self.run_points("named_cleanup", [dict(id="cleanup/cleanup_after_move:%d" % n, point="cleanup_after_move:%d" % n)
                                          for n in (1, 2, 3)], trial)


def probe_mkdir(lab, ck, m, decided=None):
    def find():
        st = lab.run("status")
        if st.rc != 0:
            return st, None
        return st, [d for d in st.doc["dirs"] if d["name"] == "second"]
    st, found = find()
    if st.rc != 0:
        hot = os.path.exists(os.path.join(lab.state, "okdisk.db-journal"))
        ck.expect(False, "readonly_refused_after_crash" + ("(hot_journal)" if hot else ""), st)
        lab.run("repair", m.id)  # any read-write open recovers the journal
        st, found = find()
    state0 = found[0]["state"] if found else "absent"
    if decided is not None:
        ck.expect(bool(found) == decided, "decision_rolled_back" if decided else "undecided_operation_applied",
                  "decided=%s, directory %s after crash" % (decided, state0))
    if found and state0 == "in_doubt":
        w = lab.run("put", found[0]["id"], "f", lab.infile(b"f"))
        ck.expect(w.error == "in_doubt", "write_not_fenced", w)
        rep = lab.run("repair", found[0]["id"])
        ck.expect(rep.rc == 0, "repair_failed", rep)
    r = lab.run("mkdir", "second", 2)
    if found:
        ck.expect(r.error == "exists", "mkdir_retry_after_apply", r)
    else:
        ck.expect(r.rc == 0, "mkdir_retry_failed", r)
    st, found2 = find()
    if not ck.expect(found2 and len(found2) == 1 and found2[0]["state"] == "ok", "mkdir_not_ok", st):
        return "unrecovered"
    d = found2[0]
    # no orphan directory records on any store
    known = {x["id"] for x in st.doc["dirs"]}
    for p in lab.paths:
        dd = os.path.join(p, "dirs")
        for did in (os.listdir(dd) if os.path.isdir(dd) else []):
            if os.path.isdir(os.path.join(dd, did, "commits")) and os.listdir(os.path.join(dd, did, "commits")):
                ck.expect(did in known, "orphan_directory_history", "%s on %s" % (did, p))
    m2 = DirModel(d["id"], "second", d["stores"])
    m2.gen = d["generation"]
    data = b"in second"
    r = lab.run("put", d["id"], "f", lab.infile(data), "ks")
    if ck.expect(r.rc == 0, "write_after_mkdir_failed", r):
        m2.ack(r.doc["generation"], "put", "f", data)
    verify_all(lab, ck, [m, m2])
    return {"absent": "not_applied", "ok": "committed", "in_doubt": "rolled_forward"}.get(state0, state0)


# ----------------------------------------------------------------------------------------------
# 2. exhaustive SIGKILL sweeps at every durability boundary
# ----------------------------------------------------------------------------------------------

class SigkillSweepTest(CrashBase):
    def _mutation_sweep(self, name, op):
        def make_args(lab, ctx):
            m = ctx["model"]
            if op["kind"] == "put":
                return ["put", m.id, op["path"], lab.infile(op["data"]), op["key"]]
            return ["delete", m.id, op["path"]]

        def probe(lab, ctx, ck, spec):
            m = ctx["model"]
            # the first catalog transaction of put/delete is the decision
            return probe_mutation(lab, ck, [m], m, dict(op), decided=ctx["_db_commits"] >= 1)

        self.sweep(name, setup_basic, make_args, probe)

    def test_sigkill_put_new_file(self):
        self._mutation_sweep("sigkill_put_new", dict(kind="put", path="new/file.dat", data=b"N" * 5000, key="kn"))

    def test_sigkill_put_overwrite(self):
        self._mutation_sweep("sigkill_put_overwrite", dict(kind="put", path="a.txt", data=b"alpha v3\n", key="ka3"))

    def test_sigkill_delete(self):
        self._mutation_sweep("sigkill_delete", dict(kind="delete", path="b.bin", data=None, key=None))

    def _tree_sweep(self, name, op):
        def probe(lab, ctx, ck, spec):
            return probe_tree(lab, ck, ctx["model"], dict(op), decided=ctx["_db_commits"] >= 1)

        self.sweep(name, setup_tree, lambda lab, ctx: tree_args(ctx["model"], op), probe)

    def test_sigkill_folder_rename(self):
        self._tree_sweep("sigkill_folder_rename", dict(kind="folder_rename", path="f", new="g/moved"))

    def test_sigkill_folder_delete(self):
        self._tree_sweep("sigkill_folder_delete", dict(kind="trash_subtree", path="f"))

    def test_sigkill_mkdir(self):
        def probe(lab, ctx, ck, spec):
            return probe_mkdir(lab, ck, ctx["model"], decided=ctx["_db_commits"] >= 1)
        self.sweep("sigkill_mkdir", setup_basic, lambda lab, ctx: ["mkdir", "second", 2], probe)

    def test_sigkill_rebalance(self):
        def make_args(lab, ctx):
            m = ctx["model"]
            return ["rebalance", m.id, m.stores[0], ctx["spares"][0]]

        def probe(lab, ctx, ck, spec):
            m = ctx["model"]
            # "after" points additionally try to redirect the transition to the other spare first
            # catalog transactions of rebalance: 1 transition+freeze, 2 staged, 3 cutover decision, ...
            return probe_rebalance(lab, ck, [m], m, m.stores[0], ctx["spares"][0], ctx["spares"][1],
                                   redirect=(spec["when"] == "after"), decided_known=ctx["_db_commits"] >= 3)

        self.sweep("sigkill_rebalance", setup_basic, make_args, probe)

    def test_sigkill_get_output_is_atomic(self):
        def make_args(lab, ctx):
            ctx["out"] = os.path.join(lab.root, "out", "final.bin")
            ctx["snap"] = lab.stores_snapshot()
            return ["get", ctx["model"].id, "b.bin", ctx["out"]]

        def probe(lab, ctx, ck, spec):
            m = ctx["model"]
            want = m.files["b.bin"]
            if os.path.exists(ctx["out"]):
                with open(ctx["out"], "rb") as f:
                    ck.expect(f.read() == want, "get_output_partial")
                os.unlink(ctx["out"])
            tmp = [n for n in os.listdir(os.path.dirname(ctx["out"])) if ".okdisk-" in n]
            if tmp:
                ck.notes.append("temp left next to OUTPUTFILE: %d" % len(tmp))
                for n in tmp:
                    with open(os.path.join(os.path.dirname(ctx["out"]), n), "rb") as f:
                        ck.expect(want.startswith(f.read()), "get_temp_not_prefix")
                    os.unlink(os.path.join(os.path.dirname(ctx["out"]), n))
            ck.expect(lab.stores_snapshot() == ctx["snap"], "read_changed_stores")
            verify_all(lab, ck, [m])
            return "temp_left" if tmp else "clean"

        self.sweep("sigkill_get", setup_basic, make_args, probe)


# ----------------------------------------------------------------------------------------------
# 3. DB lost + in-doubt write: partial candidate, then all-store rebuild -> promote -> repair
# ----------------------------------------------------------------------------------------------

def setup_dbless(lab):
    ctx = setup_basic(lab)
    m = ctx["model"]
    ctx["d_data"] = b"decided but only on one replica"
    r = lab.run("put", m.id, "d.txt", lab.infile(ctx["d_data"]), "kd", env={"OKDISK_CRASH": "after_commit_store:1"})
    if r.rc != CRASH_EXIT:
        raise AssertionError("setup crash not hit: %r" % r)
    # the authoritative DB is lost; keep the old one aside (never used again)
    os.rename(lab.state, lab.state + ".lost")
    ctx["state2"] = os.path.join(lab.root, "state2")
    lab.alias[ctx["state2"]] = "STATE2"
    first = m.stores[0]
    ctx["lagging"] = lab.ids[m.stores[1]]
    ctx["ahead"] = lab.ids[first]
    ctx["partial_paths"] = [ctx["lagging"], lab.paths[2]]
    ctx["cand_p"] = os.path.join(lab.root, "cand-partial.db")
    ctx["cand_f"] = os.path.join(lab.root, "cand-full.db")
    lab.alias[ctx["cand_p"]] = "CAND_P"
    lab.alias[ctx["cand_f"]] = "CAND_F"
    return ctx


DBLESS_STAGES = ["rebuild_partial", "promote_partial", "rebuild_full", "promote_full", "repair"]


def dbless_args(lab, ctx, stage):
    m = ctx["model"]
    return {"rebuild_partial": ["rebuild", ctx["cand_p"]] + ctx["partial_paths"],
            "promote_partial": ["promote", ctx["cand_p"]],
            "rebuild_full": ["rebuild", ctx["cand_f"]] + lab.paths,
            "promote_full": ["promote", ctx["cand_f"]],
            "repair": ["repair", m.id]}[stage]


def dbless_state(lab, ctx, stage):
    return "" if stage.startswith("rebuild") else ctx["state2"]


def dbless_stage(lab, ck, ctx, stage):
    """Run one stage normally and check its contract. Returns nothing; violations go to ck."""
    m = ctx["model"]
    G = m.gen
    if stage == "rebuild_partial":
        snap = lab.stores_snapshot()
        r = lab.run(*dbless_args(lab, ctx, stage), state="")
        ck.expect(lab.stores_snapshot() == snap, "rebuild_changed_stores")
        if ck.expect(r.rc == 0, "rebuild_failed", r):
            d = r.doc["dirs"][0]
            ck.expect(d["state"] == "partial" and d["latest_unknown"] and not r.doc["complete"],
                      "partial_candidate_claims_latest", d)
            ck.expect(d["generation"] == G, "partial_candidate_generation", d)
    elif stage == "promote_partial":
        r = lab.run(*dbless_args(lab, ctx, stage), state=ctx["state2"])
        ck.expect(r.rc == 0, "promote_failed", r)
        check_partial_state(lab, ck, ctx)
    elif stage == "rebuild_full":
        snap = lab.stores_snapshot()
        r = lab.run(*dbless_args(lab, ctx, stage), state="")
        ck.expect(lab.stores_snapshot() == snap, "rebuild_changed_stores")
        if ck.expect(r.rc == 0, "rebuild_failed", r):
            d = r.doc["dirs"][0]
            ck.expect(d["state"] == "needs_repair" and d["generation"] == G + 1, "full_candidate_wrong", d)
    elif stage == "promote_full":
        r = lab.run(*dbless_args(lab, ctx, stage), state=ctx["state2"])
        ck.expect(r.rc == 0, "promote_failed", r)
    elif stage == "repair":
        r = lab.run(*dbless_args(lab, ctx, stage), state=ctx["state2"])
        ck.expect(r.rc == 0 and r.doc.get("complete") is True, "repair_failed", r)


def check_partial_state(lab, ck, ctx):
    m = ctx["model"]
    s2 = ctx["state2"]
    st, d = lab.status_dir(m.id, state=s2)
    if not ck.expect(d is not None and d["state"] == "partial" and d["latest_unknown"] and not d["writable"],
                     "partial_state_wrong", st):
        return
    for p, v in m.files.items():
        r, data = lab.get(m.id, p, state=s2)
        if v is None:
            ck.expect(r.error == "not_found", "partial_tombstone_resurrected", r)
        else:
            ck.expect(r.rc == 0 and data == v and r.doc["latest_unknown"] is True, "partial_read_wrong", r)
    r, _ = lab.get(m.id, "d.txt", state=s2)
    ck.expect(r.error == "not_found", "partial_shows_unverified_generation", r)
    snap = lab.stores_snapshot()
    w = lab.run("put", m.id, "x", lab.infile(b"x"), state=s2)
    ck.expect(w.error == "read_only", "partial_accepts_write", w)
    w = lab.run("delete", m.id, "a.txt", state=s2)
    ck.expect(w.error == "read_only", "partial_accepts_delete", w)
    w = lab.run("repair", m.id, state=s2)
    ck.expect(w.rc != 0, "partial_accepts_repair", w)
    ck.expect(lab.stores_snapshot() == snap, "refused_write_changed_stores")


def dbless_finish(lab, ck, ctx):
    """After the last stage: the decided write is rolled forward, its retry replays, history intact."""
    m = ctx["model"]
    s2 = ctx["state2"]
    G = m.gen
    r = lab.run("put", m.id, "d.txt", lab.infile(ctx["d_data"]), "kd", state=s2)
    if ck.expect(r.rc == 0, "retry_failed", r):
        ck.expect(r.doc["replayed"] is True and r.doc["generation"] == G + 1, "retry_after_rebuild_not_replayed", r)
    m.ack(G + 1, "put", "d.txt", ctx["d_data"])
    verify_all(lab, ck, [m], state=s2)
    data = b"new write after recovery"
    r = lab.run("put", m.id, "e.txt", lab.infile(data), "ke", state=s2)
    if ck.expect(r.rc == 0, "write_after_recovery_failed", r):
        m.ack(r.doc["generation"], "put", "e.txt", data)
    verify_all(lab, ck, [m], state=s2, tag="after_new_write")


class DblessRecoveryTest(CrashBase):
    def test_dbless_recovery_without_crash(self):
        lab = Lab()
        ck = Checker("dbless/clean")
        try:
            ctx = setup_dbless(lab)
            for stage in DBLESS_STAGES:
                dbless_stage(lab, ck, ctx, stage)
            dbless_finish(lab, ck, ctx)
        finally:
            lab.cleanup()
        self.record("dbless_clean", dict(violations=ck.v))
        if ck.v:
            self.fail(summarize(ck.v))

    def test_dbless_named_promote_failpoint(self):
        def trial(spec, ck):
            lab = Lab()
            try:
                ctx = setup_dbless(lab)
                for stage in DBLESS_STAGES:
                    if stage == spec["stage"]:
                        r = lab.run(*dbless_args(lab, ctx, stage), state=dbless_state(lab, ctx, stage),
                                    env={"OKDISK_CRASH": "promote_before_rename"})
                        ck.expect(r.rc == CRASH_EXIT, "failpoint_not_hit", r)
                        return self._after_stage_crash(lab, ck, ctx, stage)
                    dbless_stage(lab, ck, ctx, stage)
            finally:
                lab.cleanup()
        self.run_points("dbless_named", [dict(id="%s/promote_before_rename" % s, stage=s)
                                         for s in ("promote_partial", "promote_full")], trial)

    def _after_stage_crash(self, lab, ck, ctx, stage):
        """Post-crash checks for one DB-less stage, then retry it and run the rest to the end."""
        m = ctx["model"]
        s2 = ctx["state2"]
        outcome = "retried"
        if stage.startswith("rebuild"):
            cand = ctx["cand_p"] if stage == "rebuild_partial" else ctx["cand_f"]
            if os.path.exists(cand):
                # a candidate at the final path must be complete and valid
                try:
                    con = sqlite3.connect("file:%s?mode=ro" % cand, uri=True)
                    ok = con.execute("PRAGMA integrity_check").fetchone()[0] == "ok"
                    kind = con.execute("SELECT value FROM meta WHERE key='kind'").fetchone()
                    con.close()
                except sqlite3.Error as exc:
                    ok, kind = False, str(exc)
                ck.expect(ok and kind and kind[0] == "candidate", "partial_candidate_published", kind)
                os.rename(cand, cand + ".crashed")
                outcome = "candidate_published"
            left = [n for n in os.listdir(lab.root) if n.startswith(os.path.basename(cand)) and n != os.path.basename(cand)
                    and not n.endswith(".crashed")]
            if left:
                ck.notes.append("rebuild leftovers: %s" % left)
                outcome = "leftover_temp" if outcome == "retried" else outcome
        else:
            sdoc = readonly_probe(lab, ck, state=s2)
            if sdoc:
                d = {x["id"]: x for x in sdoc["dirs"]}.get(m.id)
                if stage == "promote_partial":
                    ck.expect(d is None or d["state"] == "partial", "promote_crash_wrong_state", d)
                    outcome = "installed" if d else "not_installed"
                elif stage == "promote_full":
                    ck.expect(d is not None and (d["state"] == "partial" or
                                                 (d["state"] == "needs_repair" and d["generation"] == m.gen + 1)),
                              "promote_crash_wrong_state", d)
                    outcome = "installed" if d and d["state"] == "needs_repair" else "not_installed"
                else:
                    ck.expect(d is not None and d["state"] in ("needs_repair", "ok"), "repair_crash_wrong_state", d)
                    outcome = d["state"] if d else "?"
                if d and d["state"] != "ok":
                    snap = lab.stores_snapshot()
                    w = lab.run("put", m.id, "x", lab.infile(b"x"), state=s2)
                    ck.expect(w.rc != 0, "write_not_fenced", w)
                    ck.expect(lab.stores_snapshot() == snap, "refused_write_changed_stores")
                if d and d["state"] == "partial":
                    check_partial_state(lab, ck, ctx)
            if stage == "promote_full" and outcome == "installed":
                # already installed: re-promoting the same candidate is allowed or refused, never harmful
                r = lab.run("promote", ctx["cand_f"], state=s2)
                ck.notes.append("re-promote -> %s" % ("ok" if r.rc == 0 else r.error))
                idx = DBLESS_STAGES.index(stage) + 1
                for st_ in DBLESS_STAGES[idx:]:
                    dbless_stage(lab, ck, ctx, st_)
                dbless_finish(lab, ck, ctx)
                return outcome
        for st_ in DBLESS_STAGES[DBLESS_STAGES.index(stage):]:
            dbless_stage(lab, ck, ctx, st_)
        dbless_finish(lab, ck, ctx)
        return outcome

    def _stage_sweep(self, stage):
        def setup(lab):
            ctx = setup_dbless(lab)
            ck = Checker("setup")
            for st_ in DBLESS_STAGES[:DBLESS_STAGES.index(stage)]:
                dbless_stage(lab, ck, ctx, st_)
            if ck.v:
                raise AssertionError("setup stages failed: %s" % ck.v)
            return ctx

        def probe(lab, ctx, ck, spec):
            return self._after_stage_crash(lab, ck, ctx, stage)

        self.sweep("dbless_" + stage, setup, lambda lab, ctx: dbless_args(lab, ctx, stage), probe,
                   state_of=lambda lab, ctx: dbless_state(lab, ctx, stage))

    def test_sigkill_dbless_rebuild_partial(self):
        self._stage_sweep("rebuild_partial")

    def test_sigkill_dbless_promote_partial(self):
        self._stage_sweep("promote_partial")

    def test_sigkill_dbless_rebuild_full(self):
        self._stage_sweep("rebuild_full")

    def test_sigkill_dbless_promote_full(self):
        self._stage_sweep("promote_full")

    def test_sigkill_dbless_repair(self):
        self._stage_sweep("repair")

    def test_sigkill_promote_partial_then_promote_other_candidate(self):
        """A crashed promotion can leave okdisk.db.promote(-journal) behind; the next promotion
        of a *different* candidate must install exactly that candidate (or refuse), never a hybrid."""
        def setup(lab):
            ctx = setup_dbless(lab)
            ck = Checker("setup")
            dbless_stage(lab, ck, ctx, "rebuild_partial")
            dbless_stage(lab, ck, ctx, "rebuild_full")
            if ck.v:
                raise AssertionError(ck.v)
            return ctx

        def probe(lab, ctx, ck, spec):
            left = sorted(n for n in (os.listdir(ctx["state2"]) if os.path.isdir(ctx["state2"]) else [])
                          if n.startswith("okdisk.db.promote"))
            if left:
                ck.notes.append("left in STATE: %s" % left)
            r = lab.run("promote", ctx["cand_f"], state=ctx["state2"])
            ck.expect(r.rc == 0, "promote_after_crashed_promote_refused", r)
            if r.rc != 0:
                r = lab.run("promote", ctx["cand_f"], state=ctx["state2"])
                ck.expect(r.rc == 0, "promote_retry_failed", r)
            st, d = lab.status_dir(ctx["model"].id, state=ctx["state2"])
            ck.expect(d is not None and d["state"] == "needs_repair" and d["generation"] == ctx["model"].gen + 1,
                      "hybrid_or_wrong_candidate_installed", d)
            dbless_stage(lab, ck, ctx, "repair")
            dbless_finish(lab, ck, ctx)
            return "stale_journal_left" if any(n.endswith("-journal") for n in left) else (
                "stale_copy_left" if left else "clean")

        self.sweep("dbless_promote_other_candidate", setup, lambda lab, ctx: ["promote", ctx["cand_p"]], probe,
                   state_of=lambda lab, ctx: ctx["state2"])


class MinimalReproTest(CrashBase):
    """Smallest reproduction of the read-availability finding (see linux/testing/CRASH.md, F1)."""

    def test_readonly_commands_after_kill_inside_finalize_transaction(self):
        lab = Lab()
        ck = Checker("minimal/finalize-journal")
        try:
            ctx = setup_basic(lab)
            m = ctx["model"]
            args = ["put", m.id, "n.txt", lab.infile(b"n"), "kn"]
            # calibrate on this lab's twin: find the finalize transaction's journal sync
            twin = Lab()
            try:
                tctx = setup_basic(twin)
                r, labels = twin.trace(["put", tctx["model"].id, "n.txt", twin.infile(b"n"), "kn"])
            finally:
                twin.cleanup()
            syncs = [i + 1 for i, l in enumerate(labels) if l == "fdatasync <STATE>/okdisk.db-journal"]
            k = syncs[-1]  # last journal sync: the finalize transaction (decision already durable)
            r, _ = lab.crash(args, k, "after")
            ck.expect(r.rc == KILLED, "not_killed_at_point", r)
            ck.notes.append("killed after event %d: %s" % (k, labels[k - 1]))
            ck.expect(os.path.exists(os.path.join(lab.state, "okdisk.db-journal")), "no_hot_journal")
            out = os.path.join(lab.root, "out", "a")
            for cmd in (["status"], ["list", m.id], ["get", m.id, "a.txt", out], ["preflight", m.id], ["check"]):
                r = lab.run(*cmd)
                ck.expect(r.rc in (0, 5) and r.error in (None, "in_doubt"),
                          "readonly_refused_after_crash(hot_journal)",
                          "%s -> rc %s %s: %s" % (cmd[0], r.rc, r.error, (r.doc or {}).get("message")))
                if os.path.exists(out):
                    os.unlink(out)
            # nothing acknowledged is lost: one read-write open recovers, the decision rolls forward
            rep = lab.run("repair", m.id)
            ck.expect(rep.rc == 0 and rep.doc["resolved_in_doubt"] is True, "repair_failed", rep)
            r = lab.run(*args[:3], lab.infile(b"n"), "kn")
            ck.expect(r.rc == 0 and r.doc["replayed"] is True, "retry_not_replayed", r)
            m.ack(r.doc["generation"], "put", "n.txt", b"n")
            verify_all(lab, ck, [m])
        finally:
            lab.cleanup()
        self.record("minimal_repro_F1", dict(point=ck.point, notes=ck.notes, violations=ck.v))
        if ck.v:
            self.fail(summarize(ck.v))


# ----------------------------------------------------------------------------------------------
# 4. seeded acknowledged history across many interrupted mutations in one catalog
# ----------------------------------------------------------------------------------------------

class AcknowledgedHistoryTest(CrashBase):
    def test_acknowledged_history_under_interruptions(self):
        rng = random.Random(SEED)
        lab = Lab()
        violations, steps = [], []
        try:
            lab.alias[lab.state] = "STATE"
            for i in range(4):
                lab.register(i)
            models = []
            for name, r in (("docs", 2), ("triple", 3)):
                d = lab.ok("mkdir", name, r)
                models.append(DirModel(d["id"], name, d["stores"]))
            n = 0
            for step in range(HISTORY_STEPS):
                m = rng.choice(models)
                live = sorted(p for p, v in m.files.items() if v is not None)
                kind = rng.choices(["put_new", "overwrite", "delete", "rebalance", "lost_ack"],
                                   [4, 3, 2, 1, 1])[0]
                if kind in ("overwrite", "delete") and not live:
                    kind = "put_new"
                when = rng.choice(["before", "after"])
                k = rng.randint(1, 260 if kind == "rebalance" else 130)
                ck = Checker("history#%d:%s/%s@%d:%s" % (step, m.name, kind, k, when))
                outcome = "error"
                try:
                    if kind == "rebalance":
                        bypath = lambda sid: lab.ids[sid]  # noqa: E731 - ids are random, paths are not
                        old = rng.choice(sorted(m.stores, key=bypath))
                        cands = sorted((s for s in lab.ids if s not in m.stores), key=bypath)
                        new = rng.choice(cands) if cands else None
                        if new is None:
                            outcome = "skipped"
                        else:
                            spare = next((s for s in cands if s != new), new)
                            r, got = lab.crash(["rebalance", m.id, old, new], k, when)
                            if r.rc == 0:
                                m.stores = r.doc["stores"]
                                m.epoch += 1
                                m.gen = r.doc["generation"]
                                outcome = "acknowledged"
                                verify_all(lab, ck, models)
                            else:
                                ck.expect(r.rc == KILLED, "unexpected_exit", r)
                                outcome = probe_rebalance(lab, ck, models, m, old, new, spare, redirect=False,
                                                          decided_known=completed_db_commits(got, len(got), when) >= 3)
                    else:
                        n += 1
                        if kind == "delete":
                            op = dict(kind="delete", path=rng.choice(live), data=None, key=None)
                        else:
                            path = rng.choice(live) if kind == "overwrite" else "f%03d/%s" % (n, rng.choice("abc"))
                            data = rng.randbytes(rng.choice([0, 1, 100, 5000, 70000]))
                            op = dict(kind="put", path=path, data=data, key="h%04d" % n)
                        args = (["put", m.id, op["path"], lab.infile(op["data"]), op["key"]] if op["kind"] == "put"
                                else ["delete", m.id, op["path"]])
                        if kind == "lost_ack":
                            r = lab.run(*args)  # the result line is "lost": the client only knows it sent it
                            ck.expect(r.rc == 0, "op_failed", r)
                            r2 = lab.run(*args[:3], lab.infile(op["data"]), op["key"])
                            ck.expect(r2.rc == 0 and r2.doc["replayed"] is True and
                                      r2.doc["generation"] == r.doc["generation"], "lost_ack_retry_not_replayed", r2)
                            m.ack(r.doc["generation"], "put", op["path"], op["data"])
                            outcome = "replayed"
                            verify_all(lab, ck, models)
                        else:
                            r, got = lab.crash(args, k, when)
                            if r.rc == 0:
                                m.ack(r.doc["generation"], op["kind"], op["path"], op["data"])
                                outcome = "acknowledged"
                                verify_all(lab, ck, models)
                            else:
                                ck.expect(r.rc == KILLED, "unexpected_exit", r)
                                outcome = probe_mutation(lab, ck, models, m, op,
                                                         decided=completed_db_commits(got, len(got), when) >= 1)
                except Exception:
                    ck.expect(False, "exception", traceback.format_exc()[-900:])
                steps.append(dict(id=ck.point, outcome=outcome, violations=ck.codes()))
                violations += ck.v
            # end: every acknowledged version survives a DB-less rebuild from all stores
            ck = Checker("history#final-rebuild")
            cand = os.path.join(lab.root, "cand-history.db")
            r = lab.run("rebuild", cand, *lab.paths, state="")
            if ck.expect(r.rc == 0 and r.doc["complete"], "final_rebuild_failed", r):
                fresh = os.path.join(lab.root, "state-fresh")
                r = lab.run("promote", cand, state=fresh)
                if ck.expect(r.rc == 0, "final_promote_failed", r):
                    verify_all(lab, ck, models, state=fresh, tag="rebuilt")
            violations += ck.v
        finally:
            lab.cleanup()
        counts = {}
        for s in steps:
            counts[s["outcome"]] = counts.get(s["outcome"], 0) + 1
        self.record("acknowledged_history", dict(seed=SEED, steps=steps, outcomes=counts, violations=len(violations),
                                                 violation_classes=sorted({v["code"] for v in violations})))
        sys.stderr.write("\n[acknowledged_history] seed %d, %d steps, outcomes %s, %d violation(s)\n"
                         % (SEED, len(steps), counts, len(violations)))
        if violations:
            self.fail(summarize(violations))


# ----------------------------------------------------------------------------------------------
# 5. daemon + child: kill the process group, the daemon only, or the child only
# ----------------------------------------------------------------------------------------------

def free_port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def pgrp_members(pgid):
    out = []
    for pid in os.listdir("/proc"):
        if not pid.isdigit():
            continue
        try:
            with open("/proc/%s/stat" % pid) as f:
                fields = f.read().rsplit(")", 1)[1].split()
            if int(fields[2]) == pgid and fields[0] != "Z":
                out.append(int(pid))
        except (OSError, IndexError, ValueError):
            pass
    return out


def pid_alive(pid):
    try:
        with open("/proc/%d/stat" % pid) as f:
            return f.read().rsplit(")", 1)[1].split()[0] != "Z"
    except OSError:
        return False


def wait_for(cond, timeout=30, what="condition"):
    deadline = time.time() + timeout
    while time.time() < deadline:
        v = cond()
        if v:
            return v
        time.sleep(0.02)
    raise AssertionError("timed out waiting for %s" % what)


class Daemon:
    def __init__(self, lab):
        self.lab = lab
        self.svc = os.path.join(lab.root, "service")
        self.ctl = os.path.join(lab.root, "shim-ctl")
        self.wrapper = os.path.join(lab.root, "okdiskctl-wrapper")
        self.admin_port = free_port()
        self.user_port = free_port()
        with open(self.wrapper, "w") as f:
            f.write("#!/bin/sh\n"
                    "# test-only: arm the crash shim for exactly one 'put' child, then exec the real CLI\n"
                    "if [ \"$3\" = put ] && mv -f '%s' '%s.taken' 2>/dev/null; then\n"
                    "  . '%s.taken'\n"
                    "  export LD_PRELOAD='%s' OKDCS_AT OKDCS_WHEN OKDCS_PAUSE_FILE OKDCS_RELEASE_FILE OKDCS_LOG\n"
                    "fi\n"
                    "exec '%s' \"$@\"\n" % (self.ctl, self.ctl, self.ctl, SHIM, CLI))
        os.chmod(self.wrapper, 0o700)
        self.proc = None
        self.listener_on = False

    def start(self):
        env = self.lab.base_env()
        log = open(os.path.join(self.lab.root, "daemon.log"), "ab")
        self.proc = subprocess.Popen([DAEMON, "--state", self.lab.state, "--cli", self.wrapper,
                                      "--service-dir", self.svc, "--admin-port", str(self.admin_port),
                                      "--disk-reserve", "0", "--log-level", "WARNING", "--cli-timeout", "60"],
                                     stdout=log, stderr=log, stdin=subprocess.DEVNULL, env=env,
                                     start_new_session=True)
        log.close()
        self.pgid = self.proc.pid
        wait_for(lambda: self._connectable(self.admin_port), what="admin port")
        if not self.listener_on:
            st, obj = self.admin("PUT", "/api/listener", {"enabled": True, "host": "127.0.0.1",
                                                          "port": self.user_port, "max_upload_bytes": 1 << 20})
            assert st == 200, obj
            self.listener_on = True
        wait_for(lambda: self._connectable(self.user_port), what="user port")

    def _connectable(self, port):
        if self.proc.poll() is not None:
            raise AssertionError("daemon exited: %s" % open(os.path.join(self.lab.root, "daemon.log")).read()[-800:])
        try:
            with socket.create_connection(("127.0.0.1", port), timeout=0.2):
                return True
        except OSError:
            return False

    def _admin_raw(self, method, path, body=None):
        conn = http.client.HTTPConnection("127.0.0.1", self.admin_port, timeout=30)
        h = {"X-OKDisk-Admin": "1"}  # no login: the non-secret header is the browser-CSRF guard
        data = None
        if body is not None:
            data = json.dumps(body).encode()
            h["Content-Type"] = "application/json"
        conn.request(method, path, body=data, headers=h)
        resp = conn.getresponse()
        payload = resp.read()
        conn.close()
        try:
            obj = json.loads(payload)
        except ValueError:
            obj = payload
        return resp.status, obj, resp

    def admin(self, method, path, body=None):
        st, obj, _ = self._admin_raw(method, path, body)
        return st, obj

    def repair(self, did):
        st, job = self.admin("POST", "/api/repair", {"dir": did})
        assert st in (200, 201, 202), job
        jid = job.get("id") or job.get("job", {}).get("id")
        return wait_for(lambda: (lambda j: j if j["state"] != "running" else None)(self.admin("GET", "/api/jobs/%s" % jid)[1]),
                        what="repair job")

    def user(self, method, path, body=None, headers=None, timeout=60):
        conn = http.client.HTTPConnection("127.0.0.1", self.user_port, timeout=timeout)
        h = dict(headers or {})  # the user API has no authentication
        conn.request(method, path, body=body, headers=h)
        resp = conn.getresponse()
        data = resp.read()
        conn.close()
        return resp.status, data

    def arm(self, k, when):
        self.pause = os.path.join(self.lab.root, "paused-%d" % self.lab.nseq())
        self.release = self.pause + ".release"
        with open(self.ctl + ".tmp", "w") as f:
            f.write("OKDCS_AT=%d\nOKDCS_WHEN=%s\nOKDCS_PAUSE_FILE='%s'\nOKDCS_RELEASE_FILE='%s'\nOKDCS_LOG='%s'\n"
                    % (k, when, self.pause, self.release, os.path.join(self.lab.root, "logs", "daemon-child")))
        os.rename(self.ctl + ".tmp", self.ctl)

    def stop(self):
        if self.proc and self.proc.poll() is None:
            try:
                os.killpg(self.pgid, signal.SIGKILL)
            except OSError:
                pass
            self.proc.wait(timeout=10)
        for pid in pgrp_members(self.pgid) if self.proc else []:
            try:
                os.kill(pid, signal.SIGKILL)
            except OSError:
                pass


class DaemonCrashTest(CrashBase):
    """The service runs okdiskctl as a child in its own process group. Crash that pair."""

    def put_labels(self):
        # calibrate the child's trace for the same put the daemon will run
        return self.calibrate(self._setup, lambda lab, ctx: ["put", ctx["model"].id, "up.bin",
                                                               lab.infile(ctx["data"]), "kup"])

    def _setup(self, lab):
        ctx = setup_basic(lab)
        ctx["data"] = bytes(range(251)) * 97
        return ctx

    @staticmethod
    def find(labels, pattern, nth=1):
        hits = [i + 1 for i, l in enumerate(labels) if re.search(pattern, l)]
        if len(hits) < nth:
            raise AssertionError("no event matching %r" % pattern)
        return hits[nth - 1]

    def _scenario(self, ck, k, mode, labels):
        lab = Lab()
        dm = None
        outcome = "error"
        try:
            ctx = self._setup(lab)
            m, data = ctx["model"], ctx["data"]
            dm = Daemon(lab)
            dm.start()
            fpath = "/v1/dirs/%s/files/up.bin" % m.id
            dm.arm(k, "hold" if mode == "daemon_only" else "pause")
            result = {}

            def client():
                try:
                    result["resp"] = dm.user("PUT", fpath, data, {"Idempotency-Key": "kup"}, timeout=60)
                except Exception as exc:  # connection reset when the daemon dies
                    result["exc"] = repr(exc)
            th = threading.Thread(target=client, daemon=True)
            th.start()
            wait_for(lambda: os.path.exists(dm.pause), what="child parked at boundary %d" % k)
            with open(dm.pause) as f:
                child, parked_at = (int(x) for x in f.read().split()[:2])
            # hard guards before any signal: the parked process is the daemon's child, in its group,
            # parked at exactly the calibrated boundary
            got = lab.read_trace(os.path.join(lab.root, "logs", "daemon-child"))
            in_group = os.getpgid(child) == dm.pgid and child != dm.proc.pid
            at_point = parked_at == k and got == labels[:k]
            ck.expect(in_group, "child_not_in_daemon_group", child)
            ck.expect(at_point, "child_trace_diverged_from_calibration",
                      "parked at %d, first difference at %s" % (parked_at, next(
                          (i + 1 for i, (a, b) in enumerate(zip(got, labels)) if a != b), min(len(got), len(labels)))))
            if not (in_group and at_point):
                return "aborted"  # finally: dm.stop() kills only the daemon's own group
            if mode == "group":
                os.killpg(dm.pgid, signal.SIGKILL)
                dm.proc.wait(timeout=10)
                wait_for(lambda: not pgrp_members(dm.pgid), what="process group gone")
            elif mode == "daemon_only":
                os.kill(dm.proc.pid, signal.SIGKILL)
                dm.proc.wait(timeout=10)
                ck.expect(dm.proc.returncode == KILLED, "daemon_not_killed", dm.proc.returncode)
                ck.expect(pid_alive(child), "child_died_with_daemon")
                with open(dm.release, "w"):
                    pass  # handshake: the daemon is confirmed dead, now let the child run on
                wait_for(lambda: not pid_alive(child), what="orphaned child exit")
            elif mode == "child_only":
                os.kill(child, signal.SIGKILL)
            th.join(timeout=60)
            resp = result.get("resp")
            if mode == "child_only":
                ck.expect(dm.proc.poll() is None, "daemon_died_with_child")
                ck.expect(resp is not None and resp[0] >= 500, "killed_child_reported_success", result)
            else:
                ck.expect(resp is None, "response_after_daemon_death", result)
            # independent store view right after the crash
            G = m.gen
            heads = {sid: len(read_chain(lab.ids[sid], m.id)[0]) for sid in m.stores}
            evidence = any(h == G + 1 for h in heads.values())
            if mode == "daemon_only":
                ck.expect(all(h == G + 1 for h in heads.values()), "orphan_child_did_not_finish", heads)
            # fresh CLI reads before anything read-write touches the catalog
            sdoc = readonly_probe(lab, ck)
            if sdoc:
                for p, v in m.files.items():
                    check_read(lab, ck, m.id, p, v, "acknowledged_read_wrong")
            if mode != "child_only":
                dm.proc = None
                dm.start()
            # reads through the (restarted) daemon
            for p, v in m.files.items():
                st, body = dm.user("GET", "/v1/dirs/%s/files/%s" % (m.id, p))
                if v is None:
                    ck.expect(st == 404, "daemon_tombstone_read", st)
                else:
                    ck.expect(st == 200 and body == v, "daemon_acknowledged_read_wrong", "%s -> %s %r" % (p, st, body[:120]))
            # client retry with the same key
            st, body = dm.user("PUT", fpath, data, {"Idempotency-Key": "kup"})
            first = st
            if st not in (200, 201, 503):
                # the client is told something other than success / retry-later; record it, then
                # let an operator repair (read-write open) to prove nothing acknowledged was lost
                ck.expect(False, "daemon_retry_refused", "%s %r" % (st, body[:200]))
                st = 503
            if st == 503:
                job = dm.repair(m.id)
                ck.expect(job.get("state") in ("done", "succeeded", "ok", "finished"), "daemon_repair_failed", job)
                st, body = dm.user("PUT", fpath, data, {"Idempotency-Key": "kup"})
            if ck.expect(st in (200, 201), "daemon_retry_failed", "%s %r" % (st, body[:300])):
                res = json.loads(body)
                ck.expect(res["generation"] == G + 1, "daemon_retry_duplicate_generation", res)
                if evidence:
                    ck.expect(res["replayed"] is True, "decision_rolled_back", res)
                outcome = "replayed" if res.get("replayed") else "applied_on_retry"
                if first == 503:
                    outcome = "in_doubt_repaired_" + outcome
                elif first not in (200, 201):
                    outcome = "operator_repaired_" + outcome
            m.ack(G + 1, "put", "up.bin", data)
            st, body = dm.user("GET", fpath)
            ck.expect(st == 200 and body == data, "daemon_read_after_retry", st)
            dm.stop()
            dm = None
            verify_all(lab, ck, [m])
            return outcome
        finally:
            if dm:
                dm.stop()
            lab.cleanup()

    def test_daemon_and_child_kills(self):
        labels = self.put_labels()
        pts = {
            "object_payload": self.find(labels, r"^write <A0>/tmp/"),
            "prepare_link": self.find(labels, r"^linkat .*/prepare/"),
            "decision_txn_journal": self.find(labels, r"^fdatasync <STATE>/okdisk\.db-journal$"),
            "commit_on_second_store": self.find(labels, r"^linkat <A1>/tmp/.* -> <A1>/dirs/.*/commits/"),
            "finalize_txn_db_write": self.find(labels, r"^pwrite <STATE>/okdisk\.db$", nth=4),
            "finalize_journal_delete": len(labels),
        }
        points = []
        for mode in ("group", "daemon_only", "child_only"):
            for name, k in pts.items():
                points.append(dict(id="%s/%s@%d" % (mode, name, k), mode=mode, k=k, label=labels[k - 1]))
        self.run_points("daemon", points, lambda spec, ck: self._scenario(ck, spec["k"], spec["mode"], labels))


if __name__ == "__main__":
    unittest.main()
