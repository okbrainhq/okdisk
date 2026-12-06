#!/usr/bin/env python3
"""okdisk-migrate: explicit, side-by-side migration of Swift OKDisk destination trees into v2.

Design rules (see linux/MIGRATION.md):

* Legacy (Swift) destinations are only ever *read*. Every file and directory under a legacy root is
  opened relative to an already-open directory fd with O_NOFOLLOW, so symlinks are never followed
  and nothing is created, renamed, locked or deleted there.
* `inventory` and `migrate` (without --apply) are read-only and make no v2 calls.
* Replicas of the same folder found on different destinations are compared by SHA-256. Missing
  files, disagreeing hashes, missing replicas, skipped non-regular entries and marker-less folders
  are reported and block --apply until the operator resolves them explicitly in the mapping file.
  Operator choices are bound to the reviewed hashes (`plan_digest`, `replica_digest`, per-path
  `sha256`), so content that changes after review is refused rather than migrated.
* --apply creates one fresh v2 directory per mapped folder (`okdiskctl mkdir`), records its id in
  a journal *before* any upload, uploads regular files only (staged + re-hashed outside every
  legacy root), reads every upload back with `get` and compares hashes. Retries resume from the
  journal; uploads reuse a deterministic idempotency key.

Only the Python standard library is used.
"""

from __future__ import annotations

import argparse
import errno
import fcntl
import hashlib
import json
import os
import re
import shutil
import stat
import subprocess
import sys
import tempfile
from typing import Any

TOOL = "okdisk-migrate"
REPORT_VERSION = 1
JOURNAL_VERSION = 1
CHUNK = 1024 * 1024
MAX_METADATA_BYTES = 16 * 1024 * 1024
MAX_DEPTH = 4096

FOLDER_ID_RE = re.compile(r"^[0-9a-f]{64}$")
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")
V2_NAME_RE = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")

O_FILE = os.O_RDONLY | os.O_NOFOLLOW | os.O_CLOEXEC | os.O_NONBLOCK | getattr(os, "O_NOCTTY", 0)
O_DIR = os.O_RDONLY | os.O_DIRECTORY | os.O_NOFOLLOW | os.O_CLOEXEC

EXIT_OK = 0
EXIT_FATAL = 1
EXIT_ACTION_REQUIRED = 2


class MigrationError(Exception):
    """A fatal problem: usage error, unsafe configuration or a failed v2 call."""


class CliNotStarted(MigrationError):
    """okdiskctl could not be executed at all, so it cannot have had side effects."""


class NotRegularFile(Exception):
    pass


class UnstableFile(Exception):
    pass


# ---------------------------------------------------------------------------------------------
# Safe, read-only filesystem access
# ---------------------------------------------------------------------------------------------


def display_name(name: str) -> str:
    """A printable form of a (possibly non-UTF-8, surrogate-escaped) file name."""
    return os.fsencode(name).decode("utf-8", "backslashreplace")


def name_problem(name: str) -> str | None:
    """Why a legacy path component cannot be carried into v2 verbatim, or None."""
    try:
        name.encode("utf-8")
    except UnicodeEncodeError:
        return "non_utf8_name"
    if any(ord(c) < 0x20 or ord(c) == 0x7F for c in name):
        return "control_character_in_name"
    if "\\" in name:
        return "backslash_in_name"
    return None


def open_dir_at(dir_fd: int, name: str) -> int:
    return os.open(name, O_DIR, dir_fd=dir_fd)


def lstat_at(dir_fd: int, name: str) -> os.stat_result:
    return os.stat(name, dir_fd=dir_fd, follow_symlinks=False)


def kind_of(st: os.stat_result) -> str:
    mode = st.st_mode
    if stat.S_ISREG(mode):
        return "file"
    if stat.S_ISDIR(mode):
        return "dir"
    if stat.S_ISLNK(mode):
        return "symlink"
    if stat.S_ISFIFO(mode):
        return "fifo"
    if stat.S_ISSOCK(mode):
        return "socket"
    if stat.S_ISCHR(mode) or stat.S_ISBLK(mode):
        return "device"
    return "other"


def open_regular_at(dir_fd: int, name: str) -> tuple[int, os.stat_result]:
    """Opens `name` (relative to `dir_fd`) read-only without following symlinks and without
    blocking on FIFOs, and proves it is a regular file via fstat on the opened descriptor."""
    try:
        fd = os.open(name, O_FILE, dir_fd=dir_fd)
    except OSError as exc:
        if exc.errno in (errno.ELOOP, errno.EMLINK):
            raise NotRegularFile("symlink") from exc
        if exc.errno == errno.ENXIO:  # e.g. a socket
            raise NotRegularFile("special") from exc
        raise
    st = os.fstat(fd)
    if not stat.S_ISREG(st.st_mode):
        os.close(fd)
        raise NotRegularFile(kind_of(st))
    return fd, st


def read_small_regular_at(dir_fd: int, name: str, limit: int = MAX_METADATA_BYTES) -> bytes:
    fd, st = open_regular_at(dir_fd, name)
    try:
        if st.st_size > limit:
            raise MigrationError(f"{display_name(name)} is larger than {limit} bytes")
        chunks = []
        total = 0
        while True:
            chunk = os.read(fd, CHUNK)
            if not chunk:
                break
            total += len(chunk)
            if total > limit:
                raise MigrationError(f"{display_name(name)} is larger than {limit} bytes")
            chunks.append(chunk)
        return b"".join(chunks)
    finally:
        os.close(fd)


def hash_regular_at(dir_fd: int, name: str, copy_to_fd: int | None = None) -> tuple[str, int, int]:
    """SHA-256 of a regular file opened safely relative to `dir_fd`. Optionally copies the exact
    bytes that were hashed into `copy_to_fd`. Raises UnstableFile if the file changed while read."""
    fd, before = open_regular_at(dir_fd, name)
    try:
        digest = hashlib.sha256()
        total = 0
        while True:
            chunk = os.read(fd, CHUNK)
            if not chunk:
                break
            digest.update(chunk)
            total += len(chunk)
            if copy_to_fd is not None:
                view = memoryview(chunk)
                while view:
                    written = os.write(copy_to_fd, view)
                    view = view[written:]
        after = os.fstat(fd)
    finally:
        os.close(fd)
    if (
        total != before.st_size
        or after.st_size != before.st_size
        or after.st_mtime_ns != before.st_mtime_ns
        or after.st_ctime_ns != before.st_ctime_ns
    ):
        raise UnstableFile("file changed while it was being read")
    return digest.hexdigest(), total, before.st_mtime_ns


def path_is_within(child: str, parent: str) -> bool:
    child = os.path.normpath(child)
    parent = os.path.normpath(parent)
    return child == parent or child.startswith(parent.rstrip(os.sep) + os.sep)


def resolve_maybe_missing(path: str) -> str:
    """The physical path `path` refers to, for paths that may not exist yet. Symlinks are resolved
    component by component *before* any `..` is applied (os.path.realpath semantics, unlike
    abspath/normpath, which would collapse `link/..` lexically and point somewhere else). Callers
    must then use the returned path for the actual write, never the original string."""
    return os.path.realpath(path)


def refuse_multiply_linked(path: str, label: str) -> None:
    """Replacing a name that shares its inode with another file (e.g. a hard link to a legacy
    file) would still change that inode's link count and ctime, so such targets are refused."""
    try:
        st = os.lstat(path)
    except FileNotFoundError:
        return
    if not stat.S_ISREG(st.st_mode):
        raise MigrationError(f"{label} {path} exists and is not a regular file")
    if st.st_nlink > 1:
        raise MigrationError(f"{label} {path} has {st.st_nlink} hard links; refusing to replace it")


def is_read_only_mount(fd: int) -> bool | None:
    try:
        return bool(os.fstatvfs(fd).f_flag & os.ST_RDONLY)
    except OSError:
        return None


# ---------------------------------------------------------------------------------------------
# Inventory
# ---------------------------------------------------------------------------------------------


def walk_tree(tree_fd: int) -> tuple[dict[str, dict[str, Any]], list[dict[str, Any]]]:
    """Walks a replica `tree/` without following symlinks. Returns (entries, errors) where entries
    maps a '/'-joined relative path to an entry dict. Directories are only recorded when empty
    (they carry no data but would otherwise vanish silently)."""
    entries: dict[str, dict[str, Any]] = {}
    errors: list[dict[str, Any]] = []
    # Stack of (dir fd, relative prefix, remaining names). Only the current chain is kept open.
    stack: list[tuple[int, str, list[str]]] = []

    def push(fd: int, prefix: str) -> None:
        if len(stack) >= MAX_DEPTH:
            os.close(fd)
            errors.append({"path": prefix, "error": "maximum directory depth exceeded"})
            return
        names = sorted(os.listdir(fd), reverse=True)  # popped from the end -> ascending order
        if not names and prefix:
            entries[prefix] = {"kind": "empty_dir"}
        stack.append((fd, prefix, names))

    push(os.dup(tree_fd), "")
    try:
        while stack:
            fd, prefix, names = stack[-1]
            if not names:
                os.close(fd)
                stack.pop()
                continue
            name = names.pop()
            rel = f"{prefix}/{name}" if prefix else name
            shown = "/".join(display_name(p) for p in rel.split("/"))
            try:
                st = lstat_at(fd, name)
            except OSError as exc:
                errors.append({"path": shown, "error": f"lstat failed: {exc.strerror}"})
                continue
            kind = kind_of(st)
            problem = name_problem(name)
            if kind == "dir":
                if problem:
                    entries[shown] = {"kind": "unsupported_name", "problem": problem, "entry_kind": "dir"}
                    continue
                try:
                    child = open_dir_at(fd, name)
                except OSError as exc:
                    errors.append({"path": shown, "error": f"open directory failed: {exc.strerror}"})
                    continue
                push(child, rel)
                continue
            if problem:
                entries[shown] = {"kind": "unsupported_name", "problem": problem, "entry_kind": kind}
                continue
            if kind == "file":
                try:
                    sha, size, mtime_ns = hash_regular_at(fd, name)
                except NotRegularFile as exc:  # swapped for something else between lstat and open
                    errors.append({"path": rel, "error": f"changed type while scanning ({exc})"})
                    continue
                except UnstableFile as exc:
                    errors.append({"path": rel, "error": str(exc)})
                    continue
                except OSError as exc:
                    errors.append({"path": rel, "error": f"read failed: {exc.strerror}"})
                    continue
                entries[rel] = {"kind": "file", "sha256": sha, "size": size, "mtime_ns": mtime_ns}
            elif kind == "symlink":
                try:
                    target = display_name(os.readlink(name, dir_fd=fd))
                except OSError:
                    target = None
                entries[rel] = {"kind": "symlink", "target": target}
            else:
                entries[rel] = {"kind": kind}
    finally:
        for fd, _, _ in stack:
            os.close(fd)
    return entries, errors


def parse_json_object(raw: bytes) -> dict[str, Any]:
    value = json.loads(raw.decode("utf-8"))
    if not isinstance(value, dict):
        raise ValueError("not a JSON object")
    return value


def validate_store_identity(doc: dict[str, Any]) -> str:
    if doc.get("schema_version") != 1 or doc.get("app") != "OKDisk":
        raise ValueError("unsupported store identity (expected schema_version 1, app OKDisk)")
    store_id = doc.get("store_id")
    if not isinstance(store_id, str) or not store_id.strip():
        raise ValueError("missing store_id")
    return store_id


def validate_marker(doc: dict[str, Any], hostname: str, folder_id: str) -> list[str]:
    problems = []
    if doc.get("version") != 1:
        problems.append(f"unsupported marker version {doc.get('version')!r}")
    if doc.get("folder_id") != folder_id:
        problems.append("marker folder_id does not match its directory name")
    if not isinstance(doc.get("hostname"), str) or doc["hostname"].lower() != hostname.lower():
        problems.append("marker hostname does not match its host directory")
    if not isinstance(doc.get("source_path"), str):
        problems.append("marker source_path missing")
    rc = doc.get("replica_count")
    if not isinstance(rc, int) or isinstance(rc, bool) or rc < 1:
        problems.append("marker replica_count missing or invalid")
    return problems


def parse_legacy_log(raw: bytes) -> tuple[dict[str, dict[str, Any]], int]:
    """Latest folder.upsert / folder.remove per folder_id from a pre-redesign
    okdisk.metadata.jsonl, plus the number of unparseable lines."""
    folders: dict[str, dict[str, Any]] = {}
    bad = 0
    for line in raw.splitlines():
        if not line.strip():
            continue
        try:
            event = parse_json_object(line)
        except (ValueError, UnicodeDecodeError):
            bad += 1
            continue
        etype = event.get("event_type")
        fid = event.get("folder_id")
        if etype not in ("folder.upsert", "folder.remove") or not isinstance(fid, str):
            continue
        folders[fid] = {
            "event_type": etype,
            "hostname": event.get("hostname"),
            "source_path": event.get("source_path"),
            "replica_count": event.get("replica_count"),
            "excluded_patterns": event.get("excluded_patterns"),
            "emitted_at_utc": event.get("emitted_at_utc"),
        }
    return folders, bad


def inventory_destination(root: str) -> dict[str, Any]:
    report: dict[str, Any] = {
        "root": root,
        "canonical_root": os.path.realpath(root),
        "store_id": None,
        "read_only_mount": None,
        "errors": [],
        "warnings": [],
        "replicas": [],
    }
    try:
        root_fd = os.open(report["canonical_root"], O_DIR)
    except OSError as exc:
        report["errors"].append(f"cannot open destination root: {exc.strerror}")
        return report
    try:
        report["read_only_mount"] = is_read_only_mount(root_fd)
        try:
            identity = parse_json_object(read_small_regular_at(root_fd, "okdisk.store.json"))
            report["store_id"] = validate_store_identity(identity)
            report["store_created_by_hostname"] = identity.get("created_by_hostname")
        except FileNotFoundError:
            report["errors"].append("okdisk.store.json missing: not an OKDisk destination")
            return report
        except NotRegularFile as exc:
            report["errors"].append(f"okdisk.store.json is not a regular file ({exc})")
            return report
        except (ValueError, UnicodeDecodeError, MigrationError, OSError) as exc:
            report["errors"].append(f"okdisk.store.json invalid: {exc}")
            return report

        legacy: dict[str, dict[str, Any]] = {}
        try:
            legacy, bad = parse_legacy_log(read_small_regular_at(root_fd, "okdisk.metadata.jsonl", 256 * 1024 * 1024))
            report["legacy_metadata_log"] = {"folders": len(legacy), "unparseable_lines": bad}
        except FileNotFoundError:
            pass
        except (NotRegularFile, MigrationError, OSError) as exc:
            report["warnings"].append(f"okdisk.metadata.jsonl ignored: {exc}")

        try:
            tmp_fd = open_dir_at(root_fd, "tmp")
            try:
                leftovers = os.listdir(tmp_fd)
            finally:
                os.close(tmp_fd)
            if leftovers:
                report["warnings"].append(
                    f"tmp/ holds {len(leftovers)} leftover entr(ies) from an interrupted Swift backup; not migrated"
                )
        except OSError:
            pass

        try:
            data_fd = open_dir_at(root_fd, "data")
        except FileNotFoundError:
            report["warnings"].append("no data/ directory")
            return report
        except OSError as exc:
            report["errors"].append(f"data/ is not a plain directory: {exc.strerror}")
            return report
        try:
            try:
                hosts_fd = open_dir_at(data_fd, "hosts")
            except FileNotFoundError:
                report["warnings"].append("no data/hosts directory")
                return report
            except OSError as exc:
                report["errors"].append(f"data/hosts is not a plain directory: {exc.strerror}")
                return report
            try:
                for host in sorted(os.listdir(hosts_fd)):
                    inventory_host(report, hosts_fd, host, legacy)
            finally:
                os.close(hosts_fd)
        finally:
            os.close(data_fd)
    finally:
        os.close(root_fd)
    return report


def inventory_host(report: dict[str, Any], hosts_fd: int, host: str, legacy: dict[str, dict[str, Any]]) -> None:
    shown_host = display_name(host)
    if name_problem(host):
        report["warnings"].append(f"data/hosts/{shown_host}: unsupported host directory name; skipped")
        return
    try:
        host_fd = open_dir_at(hosts_fd, host)
    except OSError as exc:
        report["warnings"].append(f"data/hosts/{shown_host}: not a plain directory ({exc.strerror}); skipped")
        return
    try:
        for folder_id in sorted(os.listdir(host_fd)):
            where = f"data/hosts/{shown_host}/{display_name(folder_id)}"
            if not FOLDER_ID_RE.match(folder_id):
                report["warnings"].append(f"{where}: not an OKDisk folder id; skipped")
                continue
            try:
                folder_fd = open_dir_at(host_fd, folder_id)
            except OSError as exc:
                report["warnings"].append(f"{where}: not a plain directory ({exc.strerror}); skipped")
                continue
            try:
                report["replicas"].append(inventory_replica(report["store_id"], folder_fd, host, folder_id, legacy))
            finally:
                os.close(folder_fd)
    finally:
        os.close(host_fd)


def inventory_replica(store_id: str, folder_fd: int, host: str, folder_id: str, legacy: dict[str, dict[str, Any]]) -> dict[str, Any]:
    replica: dict[str, Any] = {
        "store_id": store_id,
        "hostname": host,
        "folder_id": folder_id,
        "marker": None,
        "marker_problems": [],
        "legacy_log_entry": legacy.get(folder_id),
        "tree": "missing",
        "entries": {},
        "errors": [],
        "extra_entries": [],
    }
    try:
        marker = parse_json_object(read_small_regular_at(folder_fd, "folder.json"))
        replica["marker"] = marker
        replica["marker_problems"] = validate_marker(marker, host, folder_id)
    except FileNotFoundError:
        pass
    except NotRegularFile as exc:
        replica["marker_problems"].append(f"folder.json is not a regular file ({exc}); ignored")
    except (ValueError, UnicodeDecodeError, MigrationError, OSError) as exc:
        replica["marker_problems"].append(f"folder.json unreadable: {exc}")

    for name in sorted(os.listdir(folder_fd)):
        if name in ("tree", "folder.json"):
            continue
        replica["extra_entries"].append(display_name(name))

    try:
        tree_fd = open_dir_at(folder_fd, "tree")
    except FileNotFoundError:
        return replica
    except OSError as exc:
        replica["tree"] = "not_a_plain_directory"
        replica["errors"].append(f"tree is not a plain directory ({exc.strerror}); not followed")
        return replica
    try:
        replica["tree"] = "present"
        entries, errors = walk_tree(tree_fd)
        replica["entries"] = entries
        replica["errors"].extend(errors)
    finally:
        os.close(tree_fd)
    return replica


def replica_digest(entries: dict[str, dict[str, Any]]) -> str:
    """Stable digest of a replica's content listing (path, kind, hash/target)."""
    h = hashlib.sha256()
    for path in sorted(entries):
        e = entries[path]
        h.update(json.dumps([path, e["kind"], e.get("sha256"), e.get("target")], ensure_ascii=False).encode("utf-8"))
        h.update(b"\n")
    return h.hexdigest()


def analyze_folder(key: str, replicas: list[dict[str, Any]]) -> dict[str, Any]:
    """Compares all replicas of one folder. Returns the folder report with `issues` (each naming
    the explicit operator action that resolves it) and the agreed file set."""
    hostname, folder_id = key.split("/", 1)
    issues: list[dict[str, Any]] = []
    markers = [r["marker"] for r in replicas if r["marker"] is not None and not r["marker_problems"]]
    legacy_entries = [r["legacy_log_entry"] for r in replicas if r["legacy_log_entry"]]

    def distinct(field: str, docs: list[dict[str, Any]]) -> list[Any]:
        seen: list[Any] = []
        for d in docs:
            v = d.get(field)
            if v not in seen:
                seen.append(v)
        return seen

    source_paths = distinct("source_path", markers) or distinct("source_path", legacy_entries)
    replica_counts = [v for v in (distinct("replica_count", markers) or distinct("replica_count", legacy_entries)) if isinstance(v, int)]
    expected = max(replica_counts) if replica_counts else None

    for r in replicas:
        for p in r["marker_problems"]:
            issues.append({"code": "marker_problem", "store_id": r["store_id"], "detail": p, "resolve": "accept_no_marker"})
        for e in r["errors"]:
            issues.append({"code": "read_error", "store_id": r["store_id"], **e, "resolve": "fix the legacy tree and re-run"} if isinstance(e, dict)
                          else {"code": "read_error", "store_id": r["store_id"], "error": e, "resolve": "fix the legacy tree and re-run"})
        if r["extra_entries"]:
            issues.append({"code": "unexpected_entries", "store_id": r["store_id"], "names": r["extra_entries"], "resolve": None})
    if not markers:
        if legacy_entries:
            issues.append({"code": "legacy_log_only", "detail": "identified only by okdisk.metadata.jsonl", "resolve": "accept_no_marker"})
        else:
            issues.append({"code": "no_marker", "detail": "no valid folder.json and no legacy log entry", "resolve": "accept_no_marker"})
    if any(le.get("event_type") == "folder.remove" for le in legacy_entries):
        issues.append({"code": "legacy_removed", "detail": "legacy log says this folder was removed", "resolve": "accept_no_marker"})
    if len(source_paths) > 1:
        issues.append({"code": "marker_disagreement", "field": "source_path", "values": source_paths, "resolve": None})
    if len(replica_counts) > 1:
        issues.append({"code": "marker_disagreement", "field": "replica_count", "values": replica_counts, "resolve": None})

    with_tree = [r for r in replicas if r["tree"] == "present"]
    for r in replicas:
        if r["tree"] != "present":
            issues.append({"code": "replica_without_tree", "store_id": r["store_id"], "tree": r["tree"], "resolve": "accept_missing_replicas"})
    if expected is not None and len(with_tree) < expected:
        issues.append({"code": "replica_shortfall", "expected": expected, "found": len(with_tree), "resolve": "accept_missing_replicas"})

    store_ids = [r["store_id"] for r in with_tree]
    all_paths = sorted({p for r in with_tree for p in r["entries"]})
    agreed: dict[str, dict[str, Any]] = {}
    for path in all_paths:
        seen = {r["store_id"]: r["entries"].get(path) for r in with_tree}
        present = {s: e for s, e in seen.items() if e is not None}
        absent = [s for s, e in seen.items() if e is None]
        variants = {}
        for s, e in present.items():
            sig = (e["kind"], e.get("sha256"), e.get("target"))
            variants.setdefault(sig, []).append(s)
        observed = [
            {"kind": k, "sha256": sha, "size": present[ss[0]].get("size"), "target": tgt, "store_ids": sorted(ss)}
            for (k, sha, tgt), ss in sorted(variants.items(), key=lambda kv: kv[1])
        ]
        if all(sig[0] != "file" for sig in variants):
            # Nothing migratable on any replica (symlink, FIFO, empty dir, unsupported name...).
            kind = sorted(variants)[0][0] if len(variants) == 1 else "mixed_non_regular"
            issues.append({"code": "skipped_" + kind, "path": path, "absent_from": sorted(absent), "observed": observed, "resolve": "accept_skipped"})
        elif len(variants) == 1:
            kind = next(iter(variants))[0]
            if absent:
                issues.append({"code": "missing", "path": path, "absent_from": sorted(absent), "observed": observed, "resolve": "paths/authoritative"})
            else:
                e = next(iter(present.values()))
                agreed[path] = {"sha256": e["sha256"], "size": e["size"]}
        else:
            issues.append({"code": "disagreement", "path": path, "absent_from": sorted(absent), "observed": observed, "resolve": "paths/authoritative"})

    return {
        "key": key,
        "hostname": hostname,
        "folder_id": folder_id,
        "source_paths": source_paths,
        "replica_count": expected,
        "replica_counts": replica_counts,
        "replicas": [
            {
                "store_id": r["store_id"],
                "tree": r["tree"],
                "files": sum(1 for e in r["entries"].values() if e["kind"] == "file"),
                "bytes": sum(e.get("size", 0) for e in r["entries"].values() if e["kind"] == "file"),
                "last_synced_at": (r["marker"] or {}).get("last_synced_at"),
                "replica_digest": replica_digest(r["entries"]) if r["tree"] == "present" else None,
            }
            for r in replicas
        ],
        "agreed_files": len(agreed),
        "agreed_bytes": sum(a["size"] for a in agreed.values()),
        "issues": issues,
        "_agreed": agreed,
        "_replicas": {r["store_id"]: r for r in replicas},
        "_store_ids": store_ids,
    }


def build_inventory(roots: list[str]) -> dict[str, Any]:
    if not roots:
        raise MigrationError("at least one --dest is required")
    destinations = [inventory_destination(r) for r in roots]
    errors: list[str] = []
    warnings: list[str] = []
    seen_store: dict[str, str] = {}
    seen_canonical: set[str] = set()
    for d in destinations:
        for e in d["errors"]:
            errors.append(f"{d['root']}: {e}")
        for w in d["warnings"]:
            warnings.append(f"{d['root']}: {w}")
        if d["canonical_root"] in seen_canonical:
            errors.append(f"{d['root']}: the same destination was given twice")
        seen_canonical.add(d["canonical_root"])
        if d["store_id"]:
            if d["store_id"] in seen_store:
                errors.append(
                    f"{d['root']}: store_id {d['store_id']} also found at {seen_store[d['store_id']]} "
                    "(cloned disk or duplicate path); replicas cannot be told apart"
                )
            else:
                seen_store[d["store_id"]] = d["root"]
        if d["read_only_mount"] is False:
            warnings.append(f"{d['root']}: not mounted read-only (recommended: mount -o ro)")

    for a in destinations:
        if any(a is not b and a["canonical_root"] != b["canonical_root"] and path_is_within(a["canonical_root"], b["canonical_root"]) for b in destinations):
            errors.append(f"{a['root']}: nested inside another --dest")

    grouped: dict[str, list[dict[str, Any]]] = {}
    for d in destinations:
        for r in d["replicas"]:
            grouped.setdefault(f"{r['hostname']}/{r['folder_id']}", []).append(r)
    folders = {key: analyze_folder(key, reps) for key, reps in sorted(grouped.items())}
    return {
        "tool": TOOL,
        "report_version": REPORT_VERSION,
        "destinations": [
            {k: d[k] for k in ("root", "canonical_root", "store_id", "read_only_mount", "errors", "warnings")}
            | ({"legacy_metadata_log": d["legacy_metadata_log"]} if "legacy_metadata_log" in d else {})
            for d in destinations
        ],
        "errors": errors,
        "warnings": warnings,
        "folders": folders,
    }


def public_folder(folder: dict[str, Any], list_files: bool) -> dict[str, Any]:
    out = {k: v for k, v in folder.items() if not k.startswith("_")}
    if list_files:
        out["files"] = folder["_agreed"]
    return out


# ---------------------------------------------------------------------------------------------
# Mapping, resolutions and plans
# ---------------------------------------------------------------------------------------------

FOLDER_KEYS = {
    "v2_name", "v2_replicas", "plan_digest", "authoritative", "paths",
    "accept_missing_replicas", "accept_skipped", "accept_no_marker", "comment",
}


def load_mapping(path: str) -> dict[str, Any]:
    try:
        with open(path, "rb") as fh:
            mapping = parse_json_object(fh.read())
    except (OSError, ValueError, UnicodeDecodeError) as exc:
        raise MigrationError(f"cannot read mapping {path}: {exc}") from exc
    mid = mapping.get("migration_id")
    if not isinstance(mid, str) or not re.match(r"^[A-Za-z0-9._-]{1,128}$", mid):
        raise MigrationError("mapping.migration_id must be 1-128 chars of [A-Za-z0-9._-]")
    folders = mapping.get("folders")
    if not isinstance(folders, dict) or not folders:
        raise MigrationError("mapping.folders must be a non-empty object keyed by '<hostname>/<folder_id>'")
    names: dict[str, str] = {}
    for key, spec in folders.items():
        if not isinstance(spec, dict):
            raise MigrationError(f"mapping.folders[{key}] must be an object")
        unknown = set(spec) - FOLDER_KEYS
        if unknown:
            raise MigrationError(f"mapping.folders[{key}]: unknown keys {sorted(unknown)}")
        name = spec.get("v2_name")
        if not isinstance(name, str) or not V2_NAME_RE.match(name):
            raise MigrationError(f"mapping.folders[{key}].v2_name must match {V2_NAME_RE.pattern}")
        if name in names:
            raise MigrationError(f"v2_name {name!r} is used by both {names[name]} and {key}; each folder needs its own fresh v2 directory")
        names[name] = key
        for flag in ("accept_missing_replicas", "accept_skipped", "accept_no_marker"):
            if flag in spec and not isinstance(spec[flag], bool):
                raise MigrationError(f"mapping.folders[{key}].{flag} must be true or false (JSON boolean)")
        rc = spec.get("v2_replicas")
        if rc is not None and (not isinstance(rc, int) or isinstance(rc, bool) or rc < 1):
            raise MigrationError(f"mapping.folders[{key}].v2_replicas must be a positive integer")
        paths = spec.get("paths", {})
        if not isinstance(paths, dict):
            raise MigrationError(f"mapping.folders[{key}].paths must be an object")
        for p, choice in paths.items():
            if not isinstance(choice, dict) or not (
                (set(choice) == {"skip"} and choice["skip"] is True)
                or (set(choice) == {"sha256"} and isinstance(choice["sha256"], str) and SHA256_RE.match(choice["sha256"]))
            ):
                raise MigrationError(f"mapping.folders[{key}].paths[{p!r}] must be {{\"sha256\": <hex>}} or {{\"skip\": true}}")
        auth = spec.get("authoritative")
        if auth is not None and not (
            isinstance(auth, dict) and set(auth) == {"store_id", "replica_digest"}
            and isinstance(auth["store_id"], str) and isinstance(auth["replica_digest"], str)
        ):
            raise MigrationError(f"mapping.folders[{key}].authoritative must be {{\"store_id\", \"replica_digest\"}}")
    return mapping


def plan_folder(folder: dict[str, Any], spec: dict[str, Any]) -> dict[str, Any]:
    """Applies the operator's explicit resolutions to a folder report. Never guesses: anything
    not covered by a resolution stays `blocking`."""
    blocking: list[dict[str, Any]] = []
    notes: list[str] = []
    files: dict[str, dict[str, Any]] = dict(folder["_agreed"])
    path_choices: dict[str, dict[str, Any]] = spec.get("paths", {})
    used_choices: set[str] = set()
    auth = spec.get("authoritative")
    auth_entries: dict[str, dict[str, Any]] | None = None

    if auth is not None:
        replica = folder["_replicas"].get(auth["store_id"])
        if replica is None or replica["tree"] != "present":
            blocking.append({"code": "authoritative_unavailable", "store_id": auth["store_id"]})
        else:
            actual = replica_digest(replica["entries"])
            if actual != auth["replica_digest"]:
                blocking.append({"code": "authoritative_changed", "store_id": auth["store_id"], "expected": auth["replica_digest"], "actual": actual})
            else:
                auth_entries = replica["entries"]
                files = {p: {"sha256": e["sha256"], "size": e["size"]} for p, e in auth_entries.items() if e["kind"] == "file"}
                notes.append(f"replica {auth['store_id']} is authoritative")

    def observed_file(issue: dict[str, Any], sha: str) -> dict[str, Any] | None:
        for o in issue.get("observed", []):
            if o["kind"] == "file" and o["sha256"] == sha:
                return o
        return None

    for issue in folder["issues"]:
        code = issue["code"]
        path = issue.get("path")
        if path is not None and path in path_choices:
            used_choices.add(path)
            choice = path_choices[path]
            if choice.get("skip"):
                files.pop(path, None)
                continue
            o = observed_file(issue, choice["sha256"])
            if o is None:
                blocking.append({**issue, "code": "resolution_hash_not_observed", "wanted_sha256": choice["sha256"]})
            else:
                files[path] = {"sha256": o["sha256"], "size": o["size"]}
            continue
        if code in ("missing", "disagreement"):
            if auth_entries is not None:
                continue  # covered by the authoritative replica (present -> migrated, absent -> not)
            blocking.append(issue)
        elif code.startswith("skipped_"):
            if auth_entries is not None:
                continue  # judged against the authoritative replica below
            if not spec.get("accept_skipped"):
                blocking.append(issue)
        elif code in ("replica_without_tree", "replica_shortfall"):
            if not spec.get("accept_missing_replicas"):
                blocking.append(issue)
        elif code in ("no_marker", "legacy_log_only", "legacy_removed", "marker_problem"):
            if not spec.get("accept_no_marker"):
                blocking.append(issue)
        elif code == "read_error":
            blocking.append(issue)
        else:
            notes.append(f"{code}: {json.dumps({k: v for k, v in issue.items() if k != 'code'}, ensure_ascii=False)}")

    # Non-file entries of the authoritative replica must be acknowledged too.
    if auth_entries is not None and not spec.get("accept_skipped"):
        for p, e in sorted(auth_entries.items()):
            if e["kind"] != "file" and p not in path_choices:
                blocking.append({"code": "skipped_" + e["kind"], "path": p, "store_id": auth["store_id"], "resolve": "accept_skipped"})

    for p in sorted(set(path_choices) - used_choices):
        if p in folder["_agreed"] and path_choices[p].get("skip"):
            files.pop(p, None)  # operator explicitly drops an agreed file
        elif p in folder["_agreed"] and path_choices[p].get("sha256") == folder["_agreed"][p]["sha256"]:
            pass
        else:
            blocking.append({"code": "resolution_for_unknown_path", "path": p})

    # A path cannot be both a file and a directory in v2.
    paths = sorted(files)
    ancestors: dict[str, str] = {}
    for p in paths:
        parts = p.split("/")
        for i in range(1, len(parts)):
            ancestors.setdefault("/".join(parts[:i]), p)
    for p in paths:
        if p in ancestors:
            blocking.append({"code": "file_directory_collision", "path": p, "other": ancestors[p]})

    if not files:
        notes.append("no regular files would be migrated (an empty v2 directory would be created)")

    replicas = spec.get("v2_replicas")
    if replicas is None:
        if len(folder["replica_counts"]) == 1:
            replicas = folder["replica_counts"][0]
        else:
            blocking.append({
                "code": "v2_replicas_required",
                "detail": "markers disagree on or do not state replica_count; set v2_replicas explicitly",
                "observed": folder["replica_counts"],
            })
            replicas = 0
    items = [{"path": p, "sha256": files[p]["sha256"], "size": files[p]["size"]} for p in paths]
    digest = hashlib.sha256(
        json.dumps({"key": folder["key"], "v2_name": spec["v2_name"], "v2_replicas": replicas, "items": items},
                   sort_keys=True, ensure_ascii=False).encode("utf-8")
    ).hexdigest()
    return {
        "key": folder["key"],
        "v2_name": spec["v2_name"],
        "v2_replicas": replicas,
        "files": len(items),
        "bytes": sum(i["size"] for i in items),
        "plan_digest": digest,
        "blocking": blocking,
        "notes": notes,
        "_items": items,
    }


def sources_for(folder: dict[str, Any], path: str, sha: str, preferred: str | None) -> list[tuple[str, dict[str, Any]]]:
    out = []
    for store_id, r in folder["_replicas"].items():
        e = r["entries"].get(path)
        if e and e["kind"] == "file" and e["sha256"] == sha:
            out.append((store_id, r))
    out.sort(key=lambda sr: (sr[0] != preferred, sr[0]))
    return out


# ---------------------------------------------------------------------------------------------
# v2 CLI and journal
# ---------------------------------------------------------------------------------------------


class V2Cli:
    def __init__(self, exe: str, state: str, timeout: float | None):
        self.exe = exe
        self.state = state
        self.timeout = timeout

    def run(self, *args: str) -> subprocess.CompletedProcess[bytes]:
        cmd = [self.exe, "--state", self.state, *args]
        try:
            return subprocess.run(cmd, stdin=subprocess.DEVNULL, capture_output=True, timeout=self.timeout, check=False)
        except OSError as exc:
            raise CliNotStarted(f"okdiskctl {args[0]} could not be started: {exc}") from exc
        except subprocess.TimeoutExpired as exc:
            raise MigrationError(f"okdiskctl {args[0]} timed out (outcome unknown)") from exc

    @staticmethod
    def describe(proc: subprocess.CompletedProcess[bytes]) -> str:
        err = proc.stderr.decode("utf-8", "replace").strip() or proc.stdout.decode("utf-8", "replace").strip()
        return f"exit {proc.returncode}: {err[:500]}"

    def mkdir(self, name: str, replicas: int) -> str:
        proc = self.run("mkdir", name, str(replicas))
        if proc.returncode != 0:
            raise MigrationError(f"okdiskctl mkdir {name} failed ({self.describe(proc)})")
        try:
            doc = json.loads(proc.stdout.decode("utf-8"))
            dir_id = doc["id"]
        except (ValueError, KeyError, TypeError, UnicodeDecodeError) as exc:
            raise MigrationError(f"okdiskctl mkdir {name}: unparseable output {proc.stdout[:200]!r}") from exc
        if not isinstance(dir_id, (str, int)) or str(dir_id) == "" or isinstance(dir_id, bool):
            raise MigrationError(f"okdiskctl mkdir {name}: invalid id {dir_id!r}")
        return str(dir_id)

    def put(self, dir_id: str, path: str, input_file: str, key: str) -> None:
        proc = self.run("put", dir_id, path, input_file, key)
        if proc.returncode != 0:
            raise MigrationError(f"okdiskctl put {path} failed ({self.describe(proc)})")

    def get(self, dir_id: str, path: str, output_file: str) -> None:
        proc = self.run("get", dir_id, path, output_file)
        if proc.returncode != 0:
            raise MigrationError(f"okdiskctl get {path} failed ({self.describe(proc)})")


def fsync_dir(path: str) -> None:
    fd = os.open(path, os.O_RDONLY | os.O_DIRECTORY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


class Journal:
    """Crash-safe JSON progress record (atomic tmp + fsync + rename). Lives outside legacy roots."""

    def __init__(self, path: str, migration_id: str, state: str):
        self.path = path
        if os.path.exists(path):
            with open(path, "rb") as fh:
                self.doc = parse_json_object(fh.read())
            if self.doc.get("journal_version") != JOURNAL_VERSION:
                raise MigrationError(f"{path}: unsupported journal version")
            if self.doc.get("migration_id") != migration_id:
                raise MigrationError(f"{path} belongs to migration {self.doc.get('migration_id')!r}, not {migration_id!r}")
            if self.doc.get("v2_state") != state:
                raise MigrationError(f"{path} was written for v2 state {self.doc.get('v2_state')!r}, not {state!r}")
        else:
            self.doc = {"journal_version": JOURNAL_VERSION, "tool": TOOL, "migration_id": migration_id, "v2_state": state, "folders": {}}

    def folder(self, key: str) -> dict[str, Any] | None:
        return self.doc["folders"].get(key)

    def save(self) -> None:
        parent = os.path.dirname(self.path)  # self.path is already resolved and isolation-checked
        fd, tmp = tempfile.mkstemp(prefix=".okdisk-migrate-journal-", dir=parent)
        try:
            with os.fdopen(fd, "w", encoding="utf-8") as fh:
                json.dump(self.doc, fh, indent=2, sort_keys=True, ensure_ascii=False)
                fh.write("\n")
                fh.flush()
                os.fsync(fh.fileno())
            os.replace(tmp, self.path)
        except BaseException:
            try:
                os.unlink(tmp)
            except OSError:
                pass
            raise
        fsync_dir(parent)


def idempotency_key(migration_id: str, dir_id: str, path: str, sha: str) -> str:
    material = "\0".join(["okdisk-migrate-v1", migration_id, dir_id, path, sha]).encode("utf-8")
    return "okmig1-" + hashlib.sha256(material).hexdigest()[:48]


def sha256_path(path: str) -> str:
    h = hashlib.sha256()
    with open(path, "rb") as fh:
        while True:
            chunk = fh.read(CHUNK)
            if not chunk:
                break
            h.update(chunk)
    return h.hexdigest()


def stage_file(folder: dict[str, Any], item: dict[str, Any], preferred: str | None, staging: str) -> str:
    """Copies the legacy file into a private staging file while hashing the same bytes; succeeds
    only if they match the planned hash. Tries each replica that reported that hash."""
    failures = []
    for store_id, replica in sources_for(folder, item["path"], item["sha256"], preferred):
        fd_out, staged = tempfile.mkstemp(prefix="stage-", dir=staging)
        try:
            sha = copy_from_replica(replica, item["path"], fd_out)
        except (OSError, NotRegularFile, UnstableFile, MigrationError) as exc:
            os.close(fd_out)
            os.unlink(staged)
            failures.append(f"{store_id}: {exc}")
            continue
        os.close(fd_out)
        if sha == item["sha256"]:
            return staged
        os.unlink(staged)
        failures.append(f"{store_id}: content changed since inventory (now {sha})")
    raise MigrationError(f"cannot stage {item['path']}: " + ("; ".join(failures) or "no replica holds the planned hash"))


def copy_from_replica(replica: dict[str, Any], rel: str, fd_out: int) -> str:
    root = replica["_root"]
    parts = ["data", "hosts", replica["hostname"], replica["folder_id"], "tree", *rel.split("/")]
    fd = os.open(root, O_DIR)
    try:
        for part in parts[:-1]:
            nxt = open_dir_at(fd, part)
            os.close(fd)
            fd = nxt
        sha, _, _ = hash_regular_at(fd, parts[-1], copy_to_fd=fd_out)
        os.fsync(fd_out)
        return sha
    finally:
        os.close(fd)


# ---------------------------------------------------------------------------------------------
# Commands
# ---------------------------------------------------------------------------------------------


def emit(report: dict[str, Any], output: str | None) -> None:
    """Writes the report to stdout, or atomically to `output` (validated by check_output first).
    A new file is created in the output's resolved parent and renamed over the target, so an
    existing inode (e.g. a hard link to a legacy file) is never truncated or rewritten."""
    text = json.dumps(report, indent=2, sort_keys=True, ensure_ascii=False) + "\n"
    if not output or output == "-":
        sys.stdout.write(text)
        return
    target = output  # already resolved and validated by check_output
    refuse_multiply_linked(target, "--output")
    parent = os.path.dirname(target)
    fd, tmp = tempfile.mkstemp(prefix=".okdisk-migrate-report-", dir=parent)
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as fh:
            fh.write(text)
            fh.flush()
            os.fsync(fh.fileno())
        os.replace(tmp, target)
    except BaseException:
        try:
            os.unlink(tmp)
        except OSError:
            pass
        raise


def check_output(inv: dict[str, Any], output: str | None, others: dict[str, str | None]) -> None:
    if not output or output == "-":
        return
    check_isolation(inv, {"--output": output}, both_ways=set())
    target = resolve_maybe_missing(output)
    if not os.path.isdir(os.path.dirname(target)):
        raise MigrationError(f"--output parent directory does not exist: {os.path.dirname(target)}")
    refuse_multiply_linked(target, "--output")
    for label, p in others.items():
        if p and resolve_maybe_missing(p) == target:
            raise MigrationError(f"--output must not be the same file as {label}")


def log(msg: str) -> None:
    print(f"{TOOL}: {msg}", file=sys.stderr)


def check_isolation(inv: dict[str, Any], label_paths: dict[str, str | None], both_ways: set[str]) -> None:
    """Nothing this tool writes may live inside a legacy root; the v2 state must also not
    contain a legacy root (no v2 directory may ever "enroll" legacy data in place)."""
    roots = [d["canonical_root"] for d in inv["destinations"]]
    for label, p in label_paths.items():
        if not p:
            continue
        rp = resolve_maybe_missing(p)
        for root in roots:
            if path_is_within(rp, root):
                raise MigrationError(f"{label} {p} is inside legacy destination {root}; legacy trees must stay untouched")
            if label in both_ways and path_is_within(root, rp):
                raise MigrationError(f"legacy destination {root} is inside {label} {p}; v2 data must be isolated from legacy trees")


def attach_roots(inv: dict[str, Any]) -> None:
    roots = {d["store_id"]: d["canonical_root"] for d in inv["destinations"] if d["store_id"]}
    for folder in inv["folders"].values():
        for store_id, r in folder["_replicas"].items():
            r["_root"] = roots[store_id]


def canonicalize_paths(args: argparse.Namespace, names: tuple[str, ...]) -> None:
    """Resolve every operator-supplied write path once; all later checks *and* writes use the
    resolved form, so a symlink + `..` trick cannot make the checked and written paths differ."""
    for name in names:
        value = getattr(args, name, None)
        if value and value != "-":
            setattr(args, name, resolve_maybe_missing(value))


def cmd_inventory(args: argparse.Namespace) -> int:
    canonicalize_paths(args, ("output",))
    inv = build_inventory(args.dest)
    check_output(inv, args.output, {})
    report = dict(inv)
    report["mode"] = "inventory"
    report["folders"] = {k: public_folder(f, args.list_files) for k, f in inv["folders"].items()}
    emit(report, args.output)
    blocked = sum(1 for f in inv["folders"].values() if f["issues"])
    log(f"{len(inv['folders'])} folder(s) on {len(args.dest)} destination(s); {blocked} with issues; {len(inv['errors'])} error(s)")
    if inv["errors"]:
        return EXIT_FATAL
    return EXIT_ACTION_REQUIRED if blocked else EXIT_OK


def cmd_migrate(args: argparse.Namespace) -> int:
    canonicalize_paths(args, ("mapping", "state", "journal", "work_dir", "output"))
    mapping = load_mapping(args.mapping)
    if args.apply and not (args.okdiskctl and args.state and args.journal):
        raise MigrationError("--apply requires --okdiskctl, --state and --journal")
    inv = build_inventory(args.dest)
    state_abs = args.state
    staging_parent = None
    if args.apply:
        staging_parent = args.work_dir or os.path.dirname(args.journal)
    check_output(inv, args.output, {"--mapping": args.mapping, "--journal": args.journal,
                                    "journal lock": (args.journal + ".lock") if args.journal else None})
    args.staging_parent = staging_parent
    check_isolation(
        inv,
        {
            "--state": state_abs,
            "--journal": args.journal,
            "journal lock": (args.journal + ".lock") if args.journal else None,
            "staging directory": staging_parent,
        },
        both_ways={"--state"},
    )
    if inv["errors"] and args.apply:
        for e in inv["errors"]:
            log(f"error: {e}")
        raise MigrationError("refusing --apply while the inventory has errors")
    if args.apply and args.require_read_only_mount:
        rw = [d["root"] for d in inv["destinations"] if d["read_only_mount"] is not True]
        if rw:
            raise MigrationError(f"--require-read-only-mount: not mounted read-only: {', '.join(rw)}")
    attach_roots(inv)

    plans: dict[str, dict[str, Any]] = {}
    for key, spec in mapping["folders"].items():
        folder = inv["folders"].get(key)
        if folder is None:
            plans[key] = {"key": key, "v2_name": spec["v2_name"], "blocking": [{"code": "folder_not_found", "detail": "not present on any --dest"}], "_items": []}
            continue
        plan = plan_folder(folder, spec)
        if args.apply and spec.get("plan_digest") != plan["plan_digest"]:
            plan["blocking"].append({
                "code": "plan_digest_mismatch",
                "detail": "run without --apply, review, and copy the reported plan_digest into the mapping",
                "expected": spec.get("plan_digest"),
                "actual": plan["plan_digest"],
            })
        if not args.apply and spec.get("plan_digest") not in (None, plan["plan_digest"]):
            plan["notes"].append("mapping plan_digest is stale; --apply would refuse this folder until it is updated")
        plans[key] = plan

    journal_view = None
    if args.journal and os.path.exists(args.journal) and not args.apply:
        try:
            with open(args.journal, "rb") as fh:
                journal_view = parse_json_object(fh.read())
        except (OSError, ValueError) as exc:
            log(f"warning: cannot read journal: {exc}")

    results: dict[str, Any] = {}
    exit_code = EXIT_OK
    if args.apply:
        exit_code = apply_plans(args, mapping, inv, plans, results, state_abs)
    else:
        if inv["errors"]:
            exit_code = EXIT_FATAL
        elif any(p["blocking"] for p in plans.values()):
            exit_code = EXIT_ACTION_REQUIRED

    report = {
        "tool": TOOL,
        "report_version": REPORT_VERSION,
        "mode": "apply" if args.apply else "dry-run",
        "migration_id": mapping["migration_id"],
        "destinations": inv["destinations"],
        "errors": inv["errors"],
        "warnings": inv["warnings"],
        "unmapped_folders": sorted(set(inv["folders"]) - set(mapping["folders"])),
        "folders": {k: public_folder(f, args.list_files) for k, f in inv["folders"].items() if k in mapping["folders"]},
        "plans": {
            k: {kk: vv for kk, vv in p.items() if not kk.startswith("_")} | ({"items": p["_items"]} if args.list_files else {})
            for k, p in plans.items()
        },
    }
    if journal_view is not None:
        report["journal"] = {
            k: {"status": f.get("status"), "dir_id": f.get("dir_id"), "verified": sum(1 for s in f.get("files", {}).values() if s == "verified")}
            for k, f in journal_view.get("folders", {}).items()
        }
    if results:
        report["results"] = results
    emit(report, args.output)
    for k, p in plans.items():
        state = "BLOCKED" if p["blocking"] else "ready"
        if k in results:
            state = results[k]["status"]
        log(f"{k} -> {p['v2_name']}: {state} ({p.get('files', 0)} file(s), {len(p['blocking'])} blocking)")
    return exit_code


def apply_plans(args, mapping, inv, plans, results, state_abs) -> int:
    lock_path = args.journal + ".lock"
    refuse_multiply_linked(args.journal, "--journal")
    refuse_multiply_linked(lock_path, "journal lock")
    lock_fd = os.open(lock_path, os.O_RDWR | os.O_CREAT | os.O_CLOEXEC | os.O_NOFOLLOW, 0o600)
    try:
        try:
            fcntl.flock(lock_fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError as exc:
            raise MigrationError(f"another {TOOL} --apply holds {lock_path}") from exc
        journal = Journal(args.journal, mapping["migration_id"], state_abs)
        # The same v2 name must never be claimed for two different folders across runs.
        cli = V2Cli(args.okdiskctl, state_abs, args.timeout)
        recover = dict(args.recover_dir or [])
        for key in args.forget_pending or []:
            jf = journal.folder(key)
            if jf is None or jf.get("status") != "mkdir_pending":
                raise MigrationError(f"--forget-pending {key}: no mkdir_pending entry in the journal")
            journal.doc.setdefault("forgotten", []).append({"key": key, **jf})
            del journal.doc["folders"][key]
            journal.save()
            log(f"{key}: forgot pending mkdir of {jf['v2_name']} (operator confirmed); use a new v2_name")
        claimed = {f.get("v2_name"): k for k, f in journal.doc["folders"].items()}
        claimed.update({f.get("v2_name"): f["key"] for f in journal.doc.get("forgotten", [])})
        os.makedirs(args.staging_parent, exist_ok=True)
        staging = tempfile.mkdtemp(prefix="okdisk-migrate-staging-", dir=args.staging_parent)
        exit_code = EXIT_OK
        try:
            for key, plan in plans.items():
                if plan["blocking"]:
                    results[key] = {"status": "blocked"}
                    exit_code = max(exit_code, EXIT_ACTION_REQUIRED)
                    continue
                owner = claimed.get(plan["v2_name"])
                if owner is not None and (owner != key or journal.folder(key) is None):
                    results[key] = {"status": "blocked", "error": f"v2_name already used for {owner} in this journal"}
                    exit_code = max(exit_code, EXIT_ACTION_REQUIRED)
                    continue
                try:
                    results[key] = apply_folder(key, plan, inv["folders"][key], mapping["folders"][key], journal, cli, staging, recover.get(key), mapping["migration_id"])
                except MigrationError as exc:
                    jf = journal.folder(key) or {}
                    results[key] = {"status": "failed", "error": str(exc), "dir_id": jf.get("dir_id")}
                    exit_code = max(exit_code, EXIT_FATAL if jf.get("status") != "action_required" else EXIT_ACTION_REQUIRED)
                    log(f"{key}: {exc}")
                    if jf.get("status") == "action_required":
                        results[key]["status"] = "action_required"
        finally:
            shutil.rmtree(staging, ignore_errors=True)
        return exit_code
    finally:
        os.close(lock_fd)


def apply_folder(key, plan, folder, spec, journal: Journal, cli: V2Cli, staging: str, recover_id: str | None, migration_id: str) -> dict[str, Any]:
    jf = journal.folder(key)
    if jf is None:
        jf = {
            "v2_name": plan["v2_name"],
            "v2_replicas": plan["v2_replicas"],
            "plan_digest": plan["plan_digest"],
            "status": "mkdir_pending",
            "dir_id": None,
            "files": {},
        }
        journal.doc["folders"][key] = jf
        journal.save()  # record intent before the v2 side effect
        try:
            dir_id = cli.mkdir(plan["v2_name"], plan["v2_replicas"])
        except CliNotStarted:
            del journal.doc["folders"][key]  # nothing can have been created
            journal.save()
            raise
        jf["dir_id"] = dir_id
        jf["status"] = "created"
        journal.save()
        log(f"{key}: created fresh v2 directory {plan['v2_name']} id={dir_id}")
    elif jf["status"] == "mkdir_pending":
        if recover_id is None:
            jf_err = (
                f"mkdir {jf['v2_name']} was started but its id was never recorded; check v2 for that "
                f"directory and re-run with --recover-dir '{key}=<id>' only if it is the directory this tool created and is otherwise empty"
            )
            raise MigrationError(jf_err)
        jf["dir_id"] = recover_id
        jf["status"] = "created"
        jf["recovered_by_operator"] = True
        journal.save()
    if jf["v2_name"] != plan["v2_name"] or jf["v2_replicas"] != plan["v2_replicas"]:
        raise MigrationError("mapping v2_name/v2_replicas changed after the v2 directory was created")
    if jf["plan_digest"] != plan["plan_digest"]:
        jf["status"] = "action_required"
        jf["last_error"] = "legacy content or resolutions changed after migration into this v2 directory started"
        journal.save()
        raise MigrationError(jf["last_error"] + f" (journal {jf['plan_digest']}, now {plan['plan_digest']})")
    if jf["status"] == "action_required":
        raise MigrationError(f"needs operator action: {jf.get('last_error')}")

    preferred = (spec.get("authoritative") or {}).get("store_id")
    dir_id = jf["dir_id"]
    files = jf["files"]
    uploaded = 0
    for item in plan["_items"]:
        path = item["path"]
        status = files.get(path)
        if status == "verified":
            continue
        if status == "verify_failed":
            jf["status"] = "action_required"
            journal.save()
            raise MigrationError(f"{path}: an earlier read-back did not match; operator action required")
        staged = stage_file(folder, item, preferred, staging)
        try:
            files[path] = "putting"  # outcome unknown until put returns; retry re-puts with the same key
            journal.save()
            cli.put(dir_id, path, staged, idempotency_key(migration_id, dir_id, path, item["sha256"]))
            files[path] = "put"
            journal.save()
            readback = os.path.join(staging, "readback")
            try:
                cli.get(dir_id, path, readback)
                got = sha256_path(readback)
            finally:
                try:
                    os.unlink(readback)
                except FileNotFoundError:
                    pass
            if got != item["sha256"]:
                files[path] = "verify_failed"
                jf["status"] = "action_required"
                jf["last_error"] = f"{path}: read-back sha256 {got} != {item['sha256']}"
                journal.save()
                raise MigrationError(jf["last_error"])
            files[path] = "verified"
            journal.save()
            uploaded += 1
        finally:
            os.unlink(staged)
    jf["status"] = "complete"
    jf.pop("last_error", None)
    journal.save()
    return {"status": "complete", "dir_id": dir_id, "uploaded_this_run": uploaded, "files": len(plan["_items"])}


def parse_recover(value: str) -> tuple[str, str]:
    if "=" not in value:
        raise argparse.ArgumentTypeError("expected '<hostname>/<folder_id>=<dir id>'")
    key, dir_id = value.rsplit("=", 1)
    if not key or not dir_id:
        raise argparse.ArgumentTypeError("expected '<hostname>/<folder_id>=<dir id>'")
    return key, dir_id


def build_parser() -> argparse.ArgumentParser:
    p = argparse.ArgumentParser(prog=TOOL, description="Explicit, read-only-source migration of Swift OKDisk destinations into v2.")
    sub = p.add_subparsers(dest="command", required=True)

    inv = sub.add_parser("inventory", help="read-only scan + replica comparison (no v2 calls)")
    inv.add_argument("--dest", action="append", required=True, help="legacy destination root (repeat for each replica disk)")
    inv.add_argument("--output", "-o", help="write the JSON report here instead of stdout")
    inv.add_argument("--list-files", action="store_true", help="include the agreed file list per folder")
    inv.set_defaults(func=cmd_inventory)

    mig = sub.add_parser("migrate", help="dry-run by default; --apply uploads into fresh v2 directories")
    mig.add_argument("--dest", action="append", required=True)
    mig.add_argument("--mapping", required=True, help="operator mapping/resolution JSON (see MIGRATION.md)")
    mig.add_argument("--apply", action="store_true", help="actually create v2 directories and upload")
    mig.add_argument("--okdiskctl", help="path to the v2 CLI (e.g. build/okdiskctl)")
    mig.add_argument("--state", help="v2 STATE passed to okdiskctl --state")
    mig.add_argument("--journal", help="progress journal (required for --apply; outside legacy roots)")
    mig.add_argument("--work-dir", help="staging parent directory (default: system temp)")
    mig.add_argument("--timeout", type=float, default=None, help="seconds per okdiskctl call")
    mig.add_argument("--require-read-only-mount", action="store_true", help="refuse --apply unless every --dest is mounted read-only")
    mig.add_argument("--recover-dir", action="append", type=parse_recover, metavar="KEY=DIRID",
                     help="operator-confirmed id for a directory whose mkdir outcome was not journaled")
    mig.add_argument("--forget-pending", action="append", metavar="KEY",
                     help="drop a journaled mkdir whose outcome is unknown (operator confirmed); the folder then needs a new v2_name")
    mig.add_argument("--output", "-o")
    mig.add_argument("--list-files", action="store_true")
    mig.set_defaults(func=cmd_migrate)
    return p


def main(argv: list[str] | None = None) -> int:
    args = build_parser().parse_args(argv)
    try:
        return args.func(args)
    except MigrationError as exc:
        log(f"error: {exc}")
        return EXIT_FATAL


if __name__ == "__main__":
    sys.exit(main())
