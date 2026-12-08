#!/usr/bin/env python3
"""Fake okdiskctl for service tests. Implements the CLI contract shape only.

State lives in STATE/fake.json; every invocation's argv is appended to
STATE/argv.log. Faults are injected via STATE/faults.json, e.g.
  {"put": "replica_unavailable", "preflight": "replica_unavailable",
   "get_corrupt": true, "get_no_sha": true, "sleep": 2, "garbage": "status",
   "browse_extra": true}

Folders are explicit (folder-create) or implied by file paths. Deleting a file, folder or dir
moves it to the bin (``trash-list`` / ``trash-restore ID``).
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


def attrs_object(attrs):
    """Render the core's "mode:atime:mtime:ctime" nanoseconds tuple like ``attrs_emit`` does."""
    if not attrs:
        return {}
    try:
        values = [int(x) for x in attrs.split(":")]
    except ValueError:
        return {}
    values += [-1] * (4 - len(values))
    obj = {}
    if values[0] >= 0:
        obj["mode"] = values[0]
    for name, value in zip(("atime", "mtime", "ctime"), values[1:4]):
        if value >= 0:
            obj[name] = {"seconds": value // 1000000000, "nanoseconds": value % 1000000000}
    return obj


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
    db.setdefault("trash", [])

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

    def folders_of(d):
        out = set(d.get("folders", []))
        for p in d["files"]:
            parts = p.split("/")[:-1]
            for i in range(1, len(parts) + 1):
                out.add("/".join(parts[:i]))
        return out

    def under(p, prefix):
        return p == prefix or p.startswith(prefix + "/")

    def bin_item(kind, dir_id, path, payload):
        item = {"id": secrets.token_hex(8), "dir": dir_id, "path": path, "kind": kind,
                "deleted_at": "2026-12-07T00:00:00Z", "payload": payload}
        db["trash"].append(item)
        return item

    if cmd == "status":
        out({"ok": True, "initialized": bool(db["stores"]), "catalog_id": "fakecat",
             "stores": db["stores"],
             "dirs": [{"id": k, "name": v["name"], "replicas": v["replicas"], "generation": v["gen"],
                       "state": v.get("state", "ok"), "stores": [], "latest_unknown": False} for k, v in db["dirs"].items()]})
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
    if cmd == "get-range":
        err("unknown_command", "get-range not implemented by this fake core", 2)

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
        item = bin_item("file", args[0], args[1], {"files": {args[1]: d["files"].pop(args[1])}})
        d["gen"] += 1
        save()
        out({"ok": True, "generation": d["gen"], "bin_id": item["id"]})
    if cmd == "setattrs":
        need(5)
        d = get_dir(args[0])
        path, kind, attrs = args[1], args[2], args[3]
        if kind == "file" and path not in d["files"]:
            err("not_found", "no such file", 3)
        if kind != "file" and path not in folders_of(d):
            err("not_found", "no such folder", 3)
        try:
            old = [int(x) for x in d.get("attrs", {}).get(path, "-1:-1:-1:-1").split(":")]
            req = [int(x) for x in attrs.split(":")] + [-1, -1, -1]
        except ValueError:
            err("invalid_argument", "bad attrs", 2)
        old += [-1] * (4 - len(old))
        for i in range(4):
            if req[i] >= 0:
                old[i] = req[i]
        d.setdefault("attrs", {})[path] = ":".join(str(x) for x in old)
        d["gen"] += 1
        save()
        out({"ok": True, "path": path, "generation": d["gen"]})
    if cmd == "move":
        need(3)
        d = get_dir(args[0])
        old, new = args[1], args[2]
        if old in d["files"]:
            if new in d["files"] or new in folders_of(d) or any(under(new, f) for f in d["files"]):
                err("exists", "target exists", 6)
            d["files"][new] = d["files"].pop(old)
        elif old in folders_of(d):
            if new in d["files"] or new in folders_of(d) or under(new, old):
                err("exists", "target exists", 6)
            mv = lambda p: new + p[len(old):] if under(p, old) else p  # noqa: E731
            d["files"] = {mv(k): v for k, v in d["files"].items()}
            d["folders"] = [mv(f) for f in d.get("folders", [])]
        else:
            err("not_found", "no such file or folder", 3)
        d["gen"] += 1
        save()
        out({"ok": True, "path": new, "generation": d["gen"]})
    if cmd == "dir-rename":
        need(2)
        d = get_dir(args[0])
        if any(o["name"] == args[1] for k, o in db["dirs"].items() if k != args[0]):
            err("exists", "a dir with that name exists", 6)
        d["name"] = args[1]
        save()
        out({"ok": True, "id": args[0], "name": args[1]})
    if cmd == "dir-delete":
        need(1)
        d = get_dir(args[0])
        item = bin_item("dir", args[0], "", {"dir": d})
        item["name"] = d["name"]
        del db["dirs"][args[0]]
        save()
        out({"ok": True, "id": args[0], "bin_id": item["id"]})
    if cmd == "folder-create":
        need(2)
        d = get_dir(args[0])
        if args[1] in d["files"] or args[1] in folders_of(d):
            err("exists", "path exists", 6)
        if any(under(args[1], f) for f in d["files"]):
            err("conflict", "a parent is a file", 6)
        d.setdefault("folders", []).append(args[1])
        d["gen"] += 1
        save()
        out({"ok": True, "path": args[1], "generation": d["gen"]})
    if cmd == "folder-rename":
        need(3)
        d = get_dir(args[0])
        old, new = args[1], args[2]
        if old not in folders_of(d):
            err("not_found", "no such folder", 3)
        if new in d["files"] or new in folders_of(d) or under(new, old):
            err("exists", "target exists", 6)
        mv = lambda p: new + p[len(old):] if under(p, old) else p  # noqa: E731
        d["files"] = {mv(k): v for k, v in d["files"].items()}
        d["folders"] = [mv(f) for f in d.get("folders", [])]
        d["gen"] += 1
        save()
        out({"ok": True, "path": new, "generation": d["gen"]})
    if cmd == "folder-delete":
        need(2)
        d = get_dir(args[0])
        if args[1] not in folders_of(d):
            err("not_found", "no such folder", 3)
        files = {k: v for k, v in d["files"].items() if under(k, args[1])}
        folders = [f for f in d.get("folders", []) if under(f, args[1])]
        d["files"] = {k: v for k, v in d["files"].items() if k not in files}
        d["folders"] = [f for f in d.get("folders", []) if f not in folders]
        item = bin_item("folder", args[0], args[1], {"files": files, "folders": folders})
        d["gen"] += 1
        save()
        out({"ok": True, "generation": d["gen"], "bin_id": item["id"]})
    if cmd == "browse":
        need(1)
        d = get_dir(args[0])
        base = args[1] if len(args) > 1 else ""
        if base and base not in folders_of(d):
            err("not_found", "no such folder", 3)
        if base and base in d["files"]:
            err("invalid_argument", "path is a file", 2)
        pre = base + "/" if base else ""
        entries = {}
        for f in folders_of(d):
            if f.startswith(pre) and "/" not in f[len(pre):]:
                entries[f] = {"name": f[len(pre):], "path": f, "kind": "folder"}
        for p, v in d["files"].items():
            if p.startswith(pre) and "/" not in p[len(pre):]:
                entry = {"name": p[len(pre):], "path": p, "kind": "file", "size": v["size"],
                         "sha256": v["sha256"]}
                attrs = attrs_object(d.get("attrs", {}).get(p))
                if attrs:
                    entry["attrs"] = attrs
                entries[p] = entry
        res = {"ok": True, "path": base, "generation": d["gen"],
               "entries": [entries[k] for k in sorted(entries)]}
        if faults.get("browse_extra"):
            res["entries"].append({"name": "old", "path": "old", "kind": "binned", "bin_id": "x"})
            res["entries"][0]["store_path"] = "/secret/store"
            res["bin"] = [{"id": "x"}]
        out(res)
    if cmd == "trash-list":
        out({"ok": True, "items": [{k: v for k, v in i.items() if k != "payload"} for i in db["trash"]]})
    if cmd == "trash-restore":
        need(1)
        item = next((i for i in db["trash"] if i["id"] == args[0]), None)
        if item is None:
            err("not_found", "no such bin item", 3)
        pl = item["payload"]
        if item["kind"] == "dir":
            if item["dir"] in db["dirs"]:
                err("exists", "dir exists", 6)
            db["dirs"][item["dir"]] = pl["dir"]
        else:
            d = get_dir(item["dir"])
            if any(p in d["files"] for p in pl["files"]):
                err("exists", "path exists", 6)
            d["files"].update(pl["files"])
            d.setdefault("folders", []).extend(pl.get("folders", []))
            d["gen"] += 1
        db["trash"].remove(item)
        save()
        out({"ok": True, "id": args[0], "kind": item["kind"], "dir": item["dir"], "path": item["path"]})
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
