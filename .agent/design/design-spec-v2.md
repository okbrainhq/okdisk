# Design Specification v2 — Local DB Redesign (Implemented)

> Status: **implemented**. This document describes the system as built per
> `implementation-plan-local-db-redesign.md`. It supersedes the multi-destination log-coordination
> sections of `design-spec.md` (§9 reconcile, §12 compaction, repair). The file-mirroring,
> atomic-write, and restore principles of `design-spec.md` remain authoritative and are unchanged.

## 1. Mental model

> The DB says what should be where; `tree/` is the truth; backup converges them; markers let you
> rebuild the DB.

- A local SQLite database is the **only** state.
- Backup mirrors each source folder into `tree/` on its pinned destinations.
- Destinations hold only payload trees + tiny self-describing `folder.json` markers.
- If the local DB is lost, it is rebuilt by scanning the destinations.

Removed entirely: per-destination `okdisk.metadata.jsonl`, replay, state signatures, conflict
detection (healthy/stale/diverged/corrupted), reconciliation, compaction, metadata-log stats, and the
repair operation (re-running backup self-heals a mirror).

## 2. Storage layout

```
LOCAL (per Mac, one file):
  ~/Library/Application Support/OKDisk/okdisk.db        (prod)
  ~/Library/Application Support/OKDisk-Dev/okdisk.db    (dev)
  <config dir>/okdisk.db                                 (when a configPath/override is supplied; tests)

DESTINATION (per attached disk/folder):
  <dest>/okdisk.store.json                               ← identity guard (store_id)
  <dest>/data/hosts/<hostname>/<folder_id>/tree/         ← plain mirror
  <dest>/data/hosts/<hostname>/<folder_id>/folder.json   ← self-describing marker
```

`folder_id = sha256("okdisk.folder.v1" + hostname + sourcePath)` (unchanged). A destination's state is
just `online` / `offline`.

## 3. Local database schema

```sql
CREATE TABLE destinations (
  store_id    TEXT PRIMARY KEY,
  root_path   TEXT NOT NULL UNIQUE,
  attached_at TEXT NOT NULL
);
CREATE TABLE folders (
  folder_id         TEXT PRIMARY KEY,
  source_path       TEXT NOT NULL,
  excluded_patterns TEXT NOT NULL DEFAULT '[]',     -- JSON array
  replica_count     INTEGER NOT NULL DEFAULT 1,
  schedule          TEXT NOT NULL DEFAULT '{"kind":"disabled"}',  -- JSON
  created_at        TEXT NOT NULL,
  updated_at        TEXT NOT NULL
);
CREATE TABLE folder_replicas (                       -- the pinning
  folder_id TEXT NOT NULL REFERENCES folders(folder_id) ON DELETE CASCADE,
  store_id  TEXT NOT NULL REFERENCES destinations(store_id) ON DELETE CASCADE,
  PRIMARY KEY (folder_id, store_id)
);
CREATE TABLE runs (                                  -- informational history only
  id TEXT PRIMARY KEY, kind TEXT NOT NULL, trigger_kind TEXT, folder_id TEXT,
  started_at TEXT NOT NULL, finished_at TEXT, outcome TEXT, summary_json TEXT
);
```

All state is derivable by reading these tables directly — no replay, no compaction. `runs` is purely
diagnostic and is pruned to the last 500 rows opportunistically. The hostname is implicit (the local
DB only ever holds this host's folders), so it is not stored in `folders`.

## 4. Marker file (`folder.json`)

Written atomically (tmp + rename) **after** each successful mirror, as a sibling of `tree/` (never
inside it, so restore/verify never see it), and refreshed on `addFolder`/`updateFolder` when the
destination is online:

```json
{
  "version": 1,
  "folder_id": "d087a62a…",
  "source_path": "/Users/x/Music",
  "hostname": "Aruns-MacBook-Pro",
  "excluded_patterns": [".git", "node_modules"],
  "replica_count": 2,
  "last_synced_at": "2026-07-26T04:30:00Z"
}
```

## 5. Core flows

### Attach destination
Create/read `okdisk.store.json`, ensure `data/` + `tmp/`, register in the `destinations` table, then
refresh markers for any folders already pinned to this store (adopt pass). Orphan trees are ignored
until prune.

### Add / update / remove folder
- `addFolder`: insert the folder; pin **up to `replica_count`** online destinations deterministically
  (sorted by `store_id`, take the first N); write markers.
- `updateFolder`: update the row; on `replica_count` change, re-pin **incrementally and stably** —
  keep current pins, add the smallest unpinned online stores on increase, drop the largest pins on
  decrease. Unpinned trees become orphans (prunable).
- `removeFolder`: delete the row (pins cascade); remove markers from online stores; leave trees as
  orphans for prune.

### Backup (manual or scheduled)
For each folder, for each pinned store:
1. Store offline → count `destination_missing`; continue. **No blocking.**
2. `FileMirror.mirrorSource(...)` (fast path size+mtime, hash fallback, tmp+rename, deletes).
3. On success, rewrite the `folder.json` marker with a fresh `last_synced_at`.
4. Record a `runs` row.

If online pinned stores < `replica_count`, flag `insufficient_replicas` in the summary; do not fail
and do not re-pin automatically.

### Restore
Pick any online pinned store holding the folder, `FileMirror.copySubset` into a timestamped output
dir, never overwrite without confirmation. Full/subfolder/single-file scopes are filters on
`copySubset`.

### Verify = deep backup
`verify(folderID?)` runs backup with `useFastPath: false`. One pass detects and fixes drift; the
summary reports how many files were re-mirrored/deleted (0 ⇒ healthy). Recorded as a `runs` row with
`kind = verify`.

### Prune = orphan sweep
For each online destination, list `data/hosts/<hostname>/*/`. A folder dir is an orphan if its
`folder_id` is not pinned to that store. On confirmation, delete `tree/` + `folder.json`.

### Rebuild from destinations
`rebuildDatabaseFromDestinations()` scans `data/hosts/*/*/folder.json` on each attached destination:
this-host markers upsert folders (latest `last_synced_at` wins) and pins; other-host markers are
counted, not imported. Legacy fallback: a tree without a marker uses the latest `folder.upsert` from a
pre-redesign `okdisk.metadata.jsonl` at the destination root, if present.

### Scheduler
Interval/daily per folder, disabled by default. Last-backup time is read from the `runs` table
(`kind = backup`, `outcome = succeeded`). The time-driven loop sleeps until the earliest fire date.

## 6. Fault injection (retained, test-only)
`after-payload-writes` trips mid-mirror; `before-marker` trips after a mirror succeeds but before its
marker is written. Both are used to cover crash-recovery paths.

## 7. Scheduled-backup history lives in the runs table
There is no separate schedule log. Scheduled-backup attempts are recorded in the `runs` table with
`trigger_kind = scheduled`. A succeeded backup writes its own row (`outcome = succeeded`) inside the
engine. An attempt that fails preflight or mid-backup writes a `failed` row (with the error in
`summary_json`). If a due folder must yield because another operation is already running, the
scheduler simply retries on the next tick **without** writing a row — this avoids flooding the
history while a long operation runs; only the rare case where submission itself is rejected as busy
is recorded as a `skipped` row. The GUI's "Recent Scheduled Backups" panel reads these rows
(`kind = backup`, `trigger_kind = scheduled`, newest first). Like all `runs` rows, this is
informational history only and never influences backup state; the scheduler's due-detection still
reads only `outcome = succeeded` rows.
