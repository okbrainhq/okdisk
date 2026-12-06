#!/usr/bin/env python3
"""Test double for the v2 CLI contract used by linux/migration:

    okdiskctl --state STATE mkdir NAME R                 -> JSON {"id": ...} on stdout
    okdiskctl --state STATE put DIRID PATH INPUT [KEY]   -> exit 0 on success
    okdiskctl --state STATE get DIRID PATH OUTPUT        -> exit 0 on success, non-zero if absent

State is a directory holding dirs.json, objects/ and calls.jsonl (every invocation is logged so
tests can assert, e.g., that a dry-run made no calls). Fault injection via environment:

    FAKE_PUT_CRASH_AT=N        the N-th put (1-based, counted in state) stores the data but exits 75
                               (simulates a crash after the write, before the caller hears back)
    FAKE_PUT_FAIL_AT=N         the N-th put stores nothing and exits 1
    FAKE_GET_CORRUPT=PATH      get of PATH returns altered bytes
    FAKE_MKDIR_CRASH=1         mkdir creates the directory but prints nothing and exits 75
"""
import hashlib
import json
import os
import shutil
import sys
import uuid


def load(path, default):
    try:
        with open(path) as fh:
            return json.load(fh)
    except FileNotFoundError:
        return default


def save(path, value):
    tmp = path + ".tmp"
    with open(tmp, "w") as fh:
        json.dump(value, fh, indent=1, sort_keys=True)
    os.replace(tmp, path)


def main(argv):
    if len(argv) < 3 or argv[0] != "--state":
        print("usage: okdiskctl --state STATE <mkdir|put|get> ...", file=sys.stderr)
        return 64
    state, cmd, args = argv[1], argv[2], argv[3:]
    os.makedirs(os.path.join(state, "objects"), exist_ok=True)
    with open(os.path.join(state, "calls.jsonl"), "a") as fh:
        fh.write(json.dumps([cmd, *args]) + "\n")
    dirs_path = os.path.join(state, "dirs.json")
    dirs = load(dirs_path, {})
    counters_path = os.path.join(state, "counters.json")
    counters = load(counters_path, {"put": 0})

    if cmd == "mkdir" and len(args) == 2:
        name, replicas = args
        if any(d["name"] == name for d in dirs.values()):
            print(f"directory name {name!r} already exists", file=sys.stderr)
            return 17
        dir_id = "d-" + uuid.uuid4().hex[:12]
        dirs[dir_id] = {"name": name, "replicas": int(replicas), "files": {}, "keys": {}}
        save(dirs_path, dirs)
        if os.environ.get("FAKE_MKDIR_CRASH") == "1":
            return 75
        print(json.dumps({"id": dir_id, "name": name, "replicas": int(replicas)}))
        return 0

    if cmd == "put" and len(args) in (3, 4):
        dir_id, path, input_file = args[:3]
        key = args[3] if len(args) == 4 else None
        if dir_id not in dirs:
            print("no such directory", file=sys.stderr)
            return 2
        counters["put"] += 1
        save(counters_path, counters)
        n = counters["put"]
        if os.environ.get("FAKE_PUT_FAIL_AT") == str(n):
            print("injected put failure", file=sys.stderr)
            return 1
        with open(input_file, "rb") as fh:
            data = fh.read()
        sha = hashlib.sha256(data).hexdigest()
        d = dirs[dir_id]
        if key is not None and key in d["keys"]:
            prev = d["keys"][key]
            if prev != [path, sha]:
                print("idempotency key reused with different request", file=sys.stderr)
                return 9
            d.setdefault("dedup_hits", 0)
            d["dedup_hits"] += 1
        obj = os.path.join(state, "objects", sha)
        if not os.path.exists(obj):
            with open(obj, "wb") as fh:
                fh.write(data)
        d["files"][path] = sha
        if key is not None:
            d["keys"][key] = [path, sha]
        save(dirs_path, dirs)
        if os.environ.get("FAKE_PUT_CRASH_AT") == str(n):
            print("injected crash after write", file=sys.stderr)
            return 75
        return 0

    if cmd == "get" and len(args) == 3:
        dir_id, path, output_file = args
        sha = dirs.get(dir_id, {}).get("files", {}).get(path)
        if sha is None:
            print("not found", file=sys.stderr)
            return 4
        shutil.copyfile(os.path.join(state, "objects", sha), output_file)
        if os.environ.get("FAKE_GET_CORRUPT") == path:
            with open(output_file, "ab") as fh:
                fh.write(b"corruption")
        return 0

    print(f"bad command {cmd} {args}", file=sys.stderr)
    return 64


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
