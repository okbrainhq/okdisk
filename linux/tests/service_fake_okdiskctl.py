#!/usr/bin/env python3
"""Fake okdiskctl for service tests. Implements the CLI contract shape only.

State lives in STATE/fake.json; every invocation's argv is appended to
STATE/argv.log. Faults are injected via STATE/faults.json, e.g.
  {"put": "replica_unavailable", "preflight": "replica_unavailable",
   "get_corrupt": true, "get_no_sha": true, "sleep": 2, "garbage": "status"}
"""

import hashlib
import json
import os
import secrets
import shutil
import sys
import time


def out(obj, code=0):
    sys.stdout.write(json.dumps(obj) + "\n")
    sys.exit(code)


def err(code, message="", exit_code=1):
    out({"ok": False, "error": code, "message": message}, exit_code)


def main(argv):
    if len(argv) < 3 or argv[0] != "--state":
        err("usage", "usage: okdiskctl --state STATE command ...", 2)
    state, cmd, args = argv[1], argv[2], argv[3:]
    os.makedirs(state, mode=0o700, exist_ok=True)
    with open(os.path.join(state, "argv.log"), "a") as fh:
        fh.write(json.dumps(argv) + "\n")
    faults = {}
    fpath = os.path.join(state, "faults.json")
    if os.path.exists(fpath):
        with open(fpath) as fh:
            faults = json.load(fh)
    if faults.get("sleep") and faults.get("sleep_cmd", cmd) == cmd:
        time.sleep(faults["sleep"])
    if faults.get("garbage") == cmd:
        sys.stdout.write("not json at all\n")
        sys.exit(1)
    if isinstance(faults.get(cmd), str):
        err(faults[cmd], "injected", 4)
    dbp = os.path.join(state, "fake.json")
    db = {"stores": [], "dirs": {}, "plans": {}}
    if os.path.exists(dbp):
        with open(dbp) as fh:
            db = json.load(fh)

    def save():
        with open(dbp + ".tmp", "w") as fh:
            json.dump(db, fh)
        os.replace(dbp + ".tmp", dbp)

    def need(n):
        if len(args) < n:
            err("usage", f"{cmd} needs {n} args", 2)

    def get_dir(d):
        if d not in db["dirs"]:
            err("not_found", "no such dir", 3)
        return db["dirs"][d]

    if cmd == "status":
        out({"ok": True, "initialized": bool(db["stores"]), "catalog_id": "fakecat",
             "stores": db["stores"],
             "dirs": [{"id": k, "name": v["name"], "replicas": v["replicas"], "generation": v["gen"],
                       "state": "ok", "stores": [], "latest_unknown": False} for k, v in db["dirs"].items()]})
    if cmd == "register":
        need(1)
        if any(s["path"] == args[0] for s in db["stores"]):
            err("exists", "already registered", 6)
        sid = secrets.token_hex(16)
        db["stores"].append({"id": sid, "path": args[0], "online": True})
        save()
        out({"ok": True, "id": sid, "path": args[0]})
    if cmd == "mkdir":
        need(2)
        did = secrets.token_hex(16)
        db["dirs"][did] = {"name": args[0], "replicas": int(args[1]), "gen": 0, "files": {}, "keys": {}}
        save()
        out({"ok": True, "id": did, "name": args[0], "replicas": int(args[1]), "stores": [], "warnings": []})
    if cmd == "preflight":
        need(1)
        get_dir(args[0])
        out({"ok": True})
    if cmd == "put":
        need(3)
        d = get_dir(args[0])
        with open(args[2], "rb") as fh:
            data = fh.read()
        sha = hashlib.sha256(data).hexdigest()
        key = args[3] if len(args) > 3 else None
        if key and key in d["keys"]:
            prev = d["keys"][key]
            if prev["path"] != args[1] or prev["sha256"] != sha:
                err("idempotency_conflict", "key reused", 6)
            res = dict(prev["result"])
            res["replayed"] = True
            out(res)
        blob_dir = os.path.join(state, "blobs")
        os.makedirs(blob_dir, exist_ok=True)
        with open(os.path.join(blob_dir, sha), "wb") as fh:
            fh.write(data)
        d["gen"] += 1
        d["files"][args[1]] = {"sha256": sha, "size": len(data)}
        res = {"ok": True, "size": len(data), "sha256": sha, "generation": d["gen"], "replayed": False}
        if faults.get("put_wrong_sha"):
            res["sha256"] = "0" * 64
        if key:
            d["keys"][key] = {"path": args[1], "sha256": sha, "result": res}
        save()
        out(res)
    if cmd == "get":
        need(3)
        d = get_dir(args[0])
        f = d["files"].get(args[1])
        if f is None:
            err("not_found", "no such file", 3)
        if os.path.exists(args[2]):
            err("exists", "output exists", 6)
        with open(os.path.join(state, "blobs", f["sha256"]), "rb") as fh:
            data = fh.read()
        if faults.get("get_corrupt"):
            data = b"X" + data[1:]
        with open(args[2] + ".tmp", "wb") as fh:
            fh.write(data)
        os.replace(args[2] + ".tmp", args[2])
        res = {"ok": True, "size": f["size"], "sha256": f["sha256"], "generation": d["gen"],
               "degraded": False, "latest_unknown": False, "source_store": "s1"}
        if faults.get("get_no_sha"):
            del res["sha256"]
        out(res)
    if cmd == "list":
        need(1)
        d = get_dir(args[0])
        out({"ok": True, "files": [{"path": k, "size": v["size"], "sha256": v["sha256"], "generation": d["gen"]}
                                   for k, v in sorted(d["files"].items())]})
    if cmd == "delete":
        need(2)
        d = get_dir(args[0])
        if args[1] not in d["files"]:
            err("not_found", "no such file", 3)
        del d["files"][args[1]]
        d["gen"] += 1
        save()
        out({"ok": True, "generation": d["gen"]})
    if cmd == "check":
        out({"ok": True, "healthy": True, "problems": []})
    if cmd == "repair":
        need(1)
        get_dir(args[0])
        out({"ok": True, "repaired": 0})
    if cmd == "rebalance":
        need(3)
        get_dir(args[0])
        out({"ok": True, "moved": 1})
    if cmd == "cleanup-plan":
        pid = secrets.token_hex(16)
        db["plans"][pid] = ["orphan-a"]
        save()
        out({"ok": True, "plan_id": pid, "items": [{"store": "s1", "path": "orphan-a"}]})
    if cmd == "cleanup-apply":
        need(1)
        if args[0] not in db["plans"]:
            err("plan_invalid", "unknown plan", 1)
        del db["plans"][args[0]]
        save()
        out({"ok": True, "moved": 1})
    if cmd == "rebuild":
        need(2)
        if os.path.exists(args[0]):
            err("exists", "candidate exists", 6)
        with open(args[0], "w") as fh:
            json.dump({"from": args[1:]}, fh)
        out({"ok": True, "candidate": args[0], "dirs": 0})
    if cmd == "promote":
        need(1)
        if not os.path.exists(args[0]):
            err("candidate_invalid", "missing", 1)
        out({"ok": True, "backup": os.path.join(state, "backups", "x.db")})
    err("usage", f"unknown command {cmd}", 2)


if __name__ == "__main__":
    main(sys.argv[1:])
